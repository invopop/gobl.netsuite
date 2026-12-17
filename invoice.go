package netsuite

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/invopop/gobl/bill"
	"github.com/invopop/gobl/cal"
	"github.com/invopop/gobl/cbc"
	"github.com/invopop/gobl/currency"
	"github.com/invopop/gobl/num"
	"github.com/invopop/gobl/org"
	"github.com/invopop/gobl/pay"
	"github.com/invopop/gobl/tax"
)

// Meta keys added to GOBL documents converted from NetSuite.
const (
	MetaKeyNetSuiteID   cbc.Key = "netsuite-id"
	MetaKeyNetSuiteType cbc.Key = "netsuite-type"
)

// Result is the outcome of converting a NetSuite transaction.
type Result struct {
	// Invoice is the GOBL invoice, with the mapping applied, but not yet
	// calculated.
	Invoice *bill.Invoice `json:"invoice"`

	// Source is the bundle the invoice was converted from.
	Source *Bundle `json:"source"`

	// Mapping is the effective mapping used, after merging presets and any
	// provided mappings.
	Mapping *Mapping `json:"mapping,omitempty"`

	// Unmapped lists source data the conversion did not use and may need a
	// mapping, such as custom fields or unsupported line types.
	Unmapped []*Notice `json:"unmapped,omitempty"`

	// Warnings lists accepted differences with NetSuite, such as tax
	// rounding, found by CheckTotals.
	Warnings []*Notice `json:"warnings,omitempty"`

	records *records

	// headerDiscountRates is the number of tax codes a header discount was
	// shared between.
	headerDiscountRates int

	// elements are the parts of the document with the source data they were
	// converted from, for rules.
	elements []*element
}

// Notice describes a piece of source data that was not converted.
type Notice struct {
	// Path locates the data in the source bundle, e.g. "transaction.custbody_ref".
	Path    string `json:"path"`
	Message string `json:"message"`
}

func (r *Result) notice(path, format string, args ...any) {
	r.Unmapped = append(r.Unmapped, &Notice{Path: path, Message: fmt.Sprintf(format, args...)})
}

// ImportInvoice imports a bundle containing a NetSuite invoice into a GOBL
// invoice.
//
// The conversion supports accounts using legacy tax, with a tax code per
// line, or SuiteTax, with a single tax per line in the tax details. The
// supplier is built from the subsidiary, or given with WithSupplier in
// accounts without OneWorld, and WithInboxes adds registered inboxes to it.
// The mapping from the presets and options is applied, but the resulting
// invoice is not calculated: calculate and validate it, then call
// CheckTotals to compare with the amounts calculated by NetSuite.
func ImportInvoice(b *Bundle, opts ...Option) (*Result, error) {
	return importTransaction(b, transactionTypeInvoice, opts)
}

// ImportCreditMemo imports a bundle containing a NetSuite credit memo into a
// GOBL credit note, referring to the invoices it was created from or applied
// to when they are included in the bundle. See ImportInvoice for details.
func ImportCreditMemo(b *Bundle, opts ...Option) (*Result, error) {
	return importTransaction(b, transactionTypeCreditMemo, opts)
}

// Import imports a bundle into a GOBL invoice or credit note according to
// the type of its transaction.
func Import(b *Bundle, opts ...Option) (*Result, error) {
	recs, err := b.parse()
	if err != nil {
		return nil, err
	}
	switch t := recs.transactionType(); t {
	case transactionTypeInvoice:
		return ImportInvoice(b, opts...)
	case transactionTypeCreditMemo:
		return ImportCreditMemo(b, opts...)
	default:
		return nil, fmt.Errorf("unsupported transaction type %q", t)
	}
}

func importTransaction(b *Bundle, txType string, opts []Option) (*Result, error) {
	recs, err := b.parse()
	if err != nil {
		return nil, err
	}
	src := recs.transaction
	if t := recs.transactionType(); t != txType {
		return nil, fmt.Errorf("transaction %s: expected type %q, got %q", src.ID, txType, t)
	}
	res := &Result{Source: b, records: recs}

	o := newOptions(opts)
	country, err := recs.supplierCountry(o.supplier)
	if err != nil {
		return nil, fmt.Errorf("transaction %s: %w", src.ID, err)
	}

	if res.Mapping, err = o.mapping(country); err != nil {
		return nil, err
	}

	inv := &bill.Invoice{
		Regime: tax.WithRegime(country),
		Type:   bill.InvoiceTypeStandard,
		Code:   cbc.Code(src.TranID),
		// NetSuite rounds line amounts, and the tax of each rate, to the
		// currency's precision before adding them up.
		Tax: &bill.Tax{Rounding: tax.RoundingRuleCurrency},
		Meta: cbc.Meta{
			MetaKeyNetSuiteID:   src.ID,
			MetaKeyNetSuiteType: RecordTypeInvoice,
		},
	}
	res.Invoice = inv
	if txType == transactionTypeCreditMemo {
		inv.Type = bill.InvoiceTypeCreditNote
		inv.Meta[MetaKeyNetSuiteType] = RecordTypeCreditMemo
	}

	if inv.IssueDate, err = parseDate(src.TranDate); err != nil {
		return nil, fmt.Errorf("transaction tranDate: %w", err)
	}

	if err := res.setCurrency(o.base); err != nil {
		return nil, err
	}

	if recs.subsidiary != nil {
		inv.Supplier = newSupplier(recs.subsidiary)
	} else if inv.Supplier, err = copyParty(o.supplier); err != nil {
		return nil, fmt.Errorf("supplier: %w", err)
	}
	if err := addInboxes(inv.Supplier, o.inboxes); err != nil {
		return nil, fmt.Errorf("supplier inboxes: %w", err)
	}
	res.track(ScopeSupplier, inv.Supplier, b.Subsidiary)
	inv.Customer = newCustomer(src, recs.customer)
	res.track(ScopeCustomer, inv.Customer, b.Customer)

	suiteTax, err := res.useTaxDetails(o.taxEngine)
	if err != nil {
		return nil, err
	}
	if suiteTax {
		if err := res.applyTaxDetails(); err != nil {
			return nil, err
		}
	}

	if err := res.setLines(country); err != nil {
		return nil, err
	}

	if err := res.setPreceding(); err != nil {
		return nil, err
	}

	if err := res.setPayment(); err != nil {
		return nil, err
	}

	if src.OtherRefNum != "" {
		inv.Ordering = &bill.Ordering{Code: cbc.Code(src.OtherRefNum)}
	}

	if err := res.applyRules(o.timeout); err != nil {
		return nil, err
	}

	res.checkHeaderAmounts()
	res.findCustomFields()

	return res, nil
}

// setPreceding refers to the invoices a credit memo was created from or
// applied to. Invoices missing from the bundle's related transactions are
// reported, as some regimes require the preceding document.
func (r *Result) setPreceding() error {
	src := r.records.transaction
	for _, id := range precedingIDs(src) {
		pre, ok := r.records.related[id]
		if !ok {
			continue
		}
		d, err := parseDate(pre.TranDate)
		if err != nil {
			return fmt.Errorf("related transaction %s tranDate: %w", id, err)
		}
		ref := &org.DocumentRef{
			Type:      bill.InvoiceTypeStandard,
			Code:      cbc.Code(pre.TranID),
			IssueDate: &d,
			Meta:      cbc.Meta{MetaKeyNetSuiteID: pre.ID},
		}
		r.Invoice.Preceding = append(r.Invoice.Preceding, ref)
		r.track(ScopePreceding, ref, r.Source.Related[id])
	}
	if r.Invoice.Type == bill.InvoiceTypeCreditNote && len(r.Invoice.Preceding) == 0 {
		r.notice("transaction", "credit memo not created from or applied to an invoice")
	}
	return nil
}

// setCurrency sets the invoice currency using the ISO code from the currency
// record, adding an exchange rate when it differs from the subsidiary's base
// currency.
func (r *Result) setCurrency(given currency.Code) error {
	src := r.records.transaction
	cur, err := r.currency(src.Currency)
	if err != nil {
		return fmt.Errorf("invoice currency: %w", err)
	}
	r.Invoice.Currency = cur

	base, err := r.baseCurrency(given)
	if err != nil {
		return err
	}
	if base == cur {
		return nil
	}
	// NetSuite's exchange rate converts the transaction currency into the
	// subsidiary's base currency.
	rate, err := parseAmount(src.ExchangeRate)
	if err != nil {
		return fmt.Errorf("invoice exchangeRate: %w", err)
	}
	r.Invoice.ExchangeRates = []*currency.ExchangeRate{
		{From: cur, To: base, Amount: rate},
	}
	return nil
}

// baseCurrency provides the currency the supplier keeps its books in: the
// subsidiary's, or the one given for transactions without a subsidiary.
func (r *Result) baseCurrency(given currency.Code) (currency.Code, error) {
	if r.records.subsidiary != nil {
		base, err := r.currency(r.records.subsidiary.Currency)
		if err != nil {
			return currency.CodeEmpty, fmt.Errorf("subsidiary currency: %w", err)
		}
		return base, nil
	}
	if given.Def() == nil {
		return currency.CodeEmpty, fmt.Errorf("the base currency is required for transactions without a subsidiary")
	}
	return given, nil
}

func (r *Result) currency(ref *Ref) (currency.Code, error) {
	if ref == nil || ref.ID == "" {
		return currency.CodeEmpty, fmt.Errorf("missing")
	}
	c, ok := r.records.currencies[ref.ID]
	if !ok {
		return currency.CodeEmpty, fmt.Errorf("currency %s not in bundle", ref.ID)
	}
	code := currency.Code(strings.ToUpper(c.Symbol))
	if code.Def() == nil {
		return currency.CodeEmpty, fmt.Errorf("currency %s: unknown ISO code %q", ref.ID, c.Symbol)
	}
	return code, nil
}

// setPayment adds the payment terms and due date.
func (r *Result) setPayment() error {
	src := r.records.transaction
	if src.DueDate == "" && src.Terms == nil {
		return nil
	}
	terms := new(pay.Terms)
	if src.Terms != nil {
		terms.Notes = src.Terms.RefName
	}
	if src.DueDate != "" {
		d, err := parseDate(src.DueDate)
		if err != nil {
			return fmt.Errorf("invoice dueDate: %w", err)
		}
		terms.DueDates = []*pay.DueDate{
			{Date: &d, Percent: num.NewPercentage(100, 2)},
		}
	}
	r.Invoice.Payment = &bill.PaymentDetails{Terms: terms}
	return nil
}

// checkHeaderAmounts flags header level amounts not yet supported, which
// would otherwise only be noticed as a difference in totals.
func (r *Result) checkHeaderAmounts() {
	if a, err := parseAmount(r.records.transaction.ShippingCost); err == nil && !a.IsZero() {
		r.notice("transaction.shippingCost", "not supported yet")
	}
}

// findCustomFields lists custom body and line fields with values, as these
// are specific to each account and can only be converted with a mapping.
// Fields that a rule refers to are considered mapped.
func (r *Result) findCustomFields() {
	var raw struct {
		Item struct {
			Items []map[string]json.RawMessage `json:"items"`
		} `json:"item"`
	}
	body := make(map[string]json.RawMessage)
	if err := json.Unmarshal(r.Source.Transaction, &body); err != nil {
		return
	}
	_ = json.Unmarshal(r.Source.Transaction, &raw) // lines are optional
	for _, k := range slices.Sorted(maps.Keys(body)) {
		if strings.HasPrefix(k, "custbody") && hasValue(body[k]) && !r.Mapping.refersTo(k) {
			r.notice("transaction."+k, "custom field")
		}
	}
	for i, fields := range raw.Item.Items {
		for _, k := range slices.Sorted(maps.Keys(fields)) {
			if strings.HasPrefix(k, "custcol") && hasValue(fields[k]) && !r.Mapping.refersTo(k) {
				r.notice(fmt.Sprintf("transaction.item.items[%d].%s", i, k), "custom field")
			}
		}
	}
}

// CheckTotals compares the totals of the calculated invoice with those
// calculated by NetSuite, returning an error describing any differences.
// Differences usually mean the conversion, or a mapping, is missing data.
func (r *Result) CheckTotals() error {
	t := r.Invoice.Totals
	if t == nil {
		return fmt.Errorf("invoice has not been calculated")
	}
	src := r.records.transaction
	subtotal, err := r.money(src.Subtotal)
	if err != nil {
		return fmt.Errorf("invoice subtotal: %w", err)
	}
	discount, err := r.money(src.DiscountTotal)
	if err != nil {
		return fmt.Errorf("invoice discountTotal: %w", err)
	}
	// NetSuite's legacy tax rounds the tax of each line, and of a header
	// discount for each rate, before adding them up, while GOBL calculates
	// each rate's tax on its net base. The tax can so differ by up to half a
	// subunit per line or discount, and one per rate a header discount was
	// shared between. The difference becomes the invoice's payable rounding,
	// so the amount due is NetSuite's.
	exp := r.Invoice.Currency.Def().Subunits
	rounded := len(r.Invoice.Lines) + len(r.Invoice.Discounts) + len(r.Invoice.Charges)
	tolerance := num.MakeAmount(int64(r.headerDiscountRates+(rounded+1)/2), exp)

	var diffs []string
	for _, c := range []struct {
		name      string
		want      json.Number
		actual    num.Amount
		tolerance num.Amount
	}{
		// Discount lines may become invoice discounts in GOBL, so the sum of
		// lines is not comparable, only the net total after all discounts.
		{"subtotal+discountTotal", json.Number(subtotal.Add(discount).String()), t.Total, num.AmountZero},
		{"taxTotal", src.TaxTotal, t.Tax, tolerance},
		{"total", src.Total, t.TotalWithTax, tolerance},
	} {
		want, err := r.money(c.want)
		if err != nil {
			return fmt.Errorf("invoice %s: %w", c.name, err)
		}
		if want.Equals(c.actual) {
			continue
		}
		diff := want.Subtract(c.actual).Abs()
		if diff.Compare(c.tolerance) <= 0 {
			r.Warnings = append(r.Warnings, &Notice{
				Path: "transaction." + c.name,
				Message: fmt.Sprintf("netsuite %s, gobl %s: tax rounded per line by netsuite",
					want, c.actual),
			})
			continue
		}
		diffs = append(diffs, fmt.Sprintf("%s: netsuite %s, gobl %s", c.name, want, c.actual))
	}
	if len(diffs) > 0 {
		return fmt.Errorf("totals differ from netsuite: %s", strings.Join(diffs, "; "))
	}
	return r.roundPayable()
}

// roundPayable sets the invoice's rounding to the difference between
// NetSuite's total and GOBL's, accepted by CheckTotals, so the payable amount
// is the one NetSuite bills, and calculates the invoice again. An envelope
// holding the invoice needs calculating again too.
func (r *Result) roundPayable() error {
	t := r.Invoice.Totals
	want, err := r.money(r.records.transaction.Total)
	if err != nil {
		return fmt.Errorf("invoice total: %w", err)
	}
	diff := want.Subtract(t.TotalWithTax)
	if diff.IsZero() {
		if t.Rounding != nil {
			t.Rounding = nil
			return r.Invoice.Calculate()
		}
		return nil
	}
	if t.Rounding != nil && t.Rounding.Equals(diff) {
		return nil
	}
	t.Rounding = &diff
	if err := r.Invoice.Calculate(); err != nil {
		return fmt.Errorf("calculating with the rounding: %w", err)
	}
	return nil
}

func parseDate(s string) (cal.Date, error) {
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return cal.Date{}, err
	}
	return cal.DateOf(t), nil
}

// money parses a NetSuite currency amount, with at least the precision of
// the invoice currency. NetSuite numbers have varying precision, e.g. "100.0"
// or "3166.67", and amount arithmetic keeps the precision of the left hand
// operand, so amounts must be scaled before they are added or subtracted.
func (r *Result) money(n json.Number) (num.Amount, error) {
	a, err := parseAmount(n)
	if err != nil {
		return a, err
	}
	return a.RescaleUp(r.Invoice.Currency.Def().Subunits), nil
}

// parseAmount converts a NetSuite number into an amount, where an empty value
// is zero.
func parseAmount(n json.Number) (num.Amount, error) {
	if n == "" {
		return num.AmountZero, nil
	}
	return num.AmountFromString(n.String())
}

func hasValue(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	return s != "" && s != "null" && s != `""` && s != "{}" && s != "[]"
}
