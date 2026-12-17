package netsuite

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/invopop/gobl.netsuite/client"
	"github.com/invopop/gobl/l10n"
	"github.com/invopop/gobl/org"
	"golang.org/x/sync/errgroup"
)

// Record types of the transactions supported by the conversion.
const (
	RecordTypeInvoice    = "invoice"
	RecordTypeCreditMemo = "creditmemo"
)

// Transaction types, as found in the type field of transaction records and
// the type column of SuiteQL's transaction table.
const (
	transactionTypeInvoice    = "custinvc"
	transactionTypeCreditMemo = "custcred"
)

// Bundle holds the raw NetSuite records needed to convert a transaction into
// a GOBL document. Records are kept exactly as returned by the REST API so
// that nothing is lost, including custom fields, and the bundle can be
// stored or handed to mappings as the conversion source.
type Bundle struct {
	// Transaction is the invoice or credit memo to convert.
	Transaction json.RawMessage `json:"transaction"`
	Customer    json.RawMessage `json:"customer,omitempty"`
	Subsidiary  json.RawMessage `json:"subsidiary,omitempty"`
	// Currencies are indexed by internal ID.
	Currencies map[string]json.RawMessage `json:"currencies,omitempty"`
	// TaxCodes are indexed by internal ID.
	TaxCodes map[string]json.RawMessage `json:"taxCodes,omitempty"`
	// Related are other transactions referred to, indexed by internal ID,
	// such as the invoices a credit memo was created from or applied to.
	Related map[string]json.RawMessage `json:"related,omitempty"`
}

// FetchInvoice loads an invoice and the related records needed for its
// conversion from NetSuite.
func FetchInvoice(ctx context.Context, nc *client.Client, id string) (*Bundle, error) {
	return fetchTransaction(ctx, nc, RecordTypeInvoice, id)
}

// FetchCreditMemo loads a credit memo and the related records needed for
// its conversion from NetSuite, including the invoices it was created from
// or applied to.
func FetchCreditMemo(ctx context.Context, nc *client.Client, id string) (*Bundle, error) {
	return fetchTransaction(ctx, nc, RecordTypeCreditMemo, id)
}

// fetchConcurrency is how many requests a transaction's related records are
// fetched with at once. NetSuite limits concurrent requests per account,
// shared with the account's other integrations, so it's kept low.
const fetchConcurrency = 3

func fetchTransaction(ctx context.Context, nc *client.Client, recordType, id string) (*Bundle, error) {
	b := &Bundle{
		Currencies: make(map[string]json.RawMessage),
		TaxCodes:   make(map[string]json.RawMessage),
	}
	if err := nc.GetRecord(ctx, recordType, id, true, &b.Transaction); err != nil {
		return nil, fmt.Errorf("fetching %s %s: %w", recordType, id, err)
	}
	tx := new(Transaction)
	if err := json.Unmarshal(b.Transaction, tx); err != nil {
		return nil, fmt.Errorf("parsing %s %s: %w", recordType, id, err)
	}

	// The other records only depend on the transaction, so they're fetched
	// at the same time, with at most fetchConcurrency requests at once
	// across all tasks. Each task writes its own field of the bundle, and
	// the shared indexes are guarded by f.
	f := newFetcher(nc)
	g, gctx := errgroup.WithContext(ctx)

	if tx.Entity != nil {
		g.Go(func() error {
			if err := f.get(gctx, "customer", tx.Entity.ID, true, &b.Customer); err != nil {
				return fmt.Errorf("fetching customer %s: %w", tx.Entity.ID, err)
			}
			return nil
		})
	}

	// Both the transaction currency and the subsidiary's base currency are
	// needed to describe exchange rates. The base currency is only known
	// once the subsidiary is loaded, so it's fetched in the same task.
	g.Go(func() error {
		return f.fetchInto(gctx, "currency", tx.Currency, b.Currencies)
	})
	if tx.Subsidiary != nil {
		g.Go(func() error {
			if err := f.get(gctx, "subsidiary", tx.Subsidiary.ID, true, &b.Subsidiary); err != nil {
				return fmt.Errorf("fetching subsidiary %s: %w", tx.Subsidiary.ID, err)
			}
			if err := f.expandMainAddress(gctx, tx.Subsidiary.ID, b); err != nil {
				return fmt.Errorf("fetching subsidiary %s address: %w", tx.Subsidiary.ID, err)
			}
			sub := new(Subsidiary)
			if err := json.Unmarshal(b.Subsidiary, sub); err != nil {
				return fmt.Errorf("parsing subsidiary %s: %w", tx.Subsidiary.ID, err)
			}
			return f.fetchInto(gctx, "currency", sub.Currency, b.Currencies)
		})
	}

	// TODO: accounts may also use tax groups (record type "taxgroup") that
	// combine several tax codes, which are not supported yet.
	for _, ref := range taxCodeRefs(tx) {
		g.Go(func() error {
			return f.fetchInto(gctx, "salestaxitem", ref, b.TaxCodes)
		})
	}

	g.Go(func() error {
		return fetchPrecedingInvoices(gctx, f, tx, b)
	})

	if err := g.Wait(); err != nil {
		return nil, err
	}
	return b, nil
}

// taxCodeRefs lists the tax codes of a transaction's lines once each, from
// the lines with legacy tax, and from the tax details with SuiteTax.
func taxCodeRefs(tx *Transaction) []*Ref {
	var refs []*Ref
	add := func(ref *Ref) {
		if ref == nil || ref.ID == "" {
			return
		}
		for _, r := range refs {
			if r.ID == ref.ID {
				return
			}
		}
		refs = append(refs, ref)
	}
	if tx.Item != nil {
		for _, it := range tx.Item.Items {
			add(it.TaxCode)
		}
	}
	if tx.TaxDetails != nil {
		for _, d := range tx.TaxDetails.Items {
			add(d.TaxCode)
		}
	}
	return refs
}

// fetchPrecedingInvoices loads the invoices a transaction was created from
// or applied to. As the created from reference does not say what type of
// transaction it refers to, the types are looked up first so that only
// invoices are loaded, and not for example a return authorization.
func fetchPrecedingInvoices(ctx context.Context, f *fetcher, tx *Transaction, b *Bundle) error {
	ids := precedingIDs(tx)
	if len(ids) == 0 {
		return nil
	}
	// IDs are numeric, but are checked before building the query regardless.
	for _, id := range ids {
		if strings.Trim(id, "0123456789") != "" {
			return fmt.Errorf("invalid transaction ID %q", id)
		}
	}
	var res *client.QueryResult
	err := f.limit(ctx, func() error {
		var err error
		res, err = f.nc.Query(ctx, fmt.Sprintf(
			"SELECT id, type FROM transaction WHERE id IN (%s)", strings.Join(ids, ", ")), 0, 0)
		return err
	})
	if err != nil {
		return fmt.Errorf("finding preceding transaction types: %w", err)
	}
	b.Related = make(map[string]json.RawMessage)
	g, gctx := errgroup.WithContext(ctx)
	for _, item := range res.Items {
		row := struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}{}
		if err := json.Unmarshal(item, &row); err != nil {
			return fmt.Errorf("parsing transaction types: %w", err)
		}
		if !strings.EqualFold(row.Type, transactionTypeInvoice) {
			continue
		}
		g.Go(func() error {
			return f.fetchInto(gctx, RecordTypeInvoice, &Ref{ID: row.ID}, b.Related)
		})
	}
	return g.Wait()
}

// precedingIDs lists the IDs of the transactions a transaction was created
// from or applied to, in that order and without duplicates.
func precedingIDs(tx *Transaction) []string {
	var ids []string
	add := func(id string) {
		if id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if tx.CreatedFrom != nil {
		add(tx.CreatedFrom.ID)
	}
	if tx.Apply != nil {
		for _, a := range tx.Apply.Items {
			if a.Apply && a.Doc != nil {
				add(a.Doc.ID)
			}
		}
	}
	return ids
}

// fetcher loads records into a bundle's indexes, from several goroutines.
type fetcher struct {
	nc *client.Client
	// sem holds a place for each request running, up to fetchConcurrency.
	sem chan struct{}
	mu  sync.Mutex
	// calls are the fetches started, by record type and ID, so a record two
	// tasks ask for at once, such as a currency that's both the
	// transaction's and the subsidiary's, is requested only once.
	calls map[string]*fetchCall
}

func newFetcher(nc *client.Client) *fetcher {
	return &fetcher{nc: nc, sem: make(chan struct{}, fetchConcurrency)}
}

// limit runs a request once fewer than fetchConcurrency are running.
func (f *fetcher) limit(ctx context.Context, req func() error) error {
	select {
	case f.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-f.sem }()
	return req()
}

// get loads a record, within the limit of requests at once.
func (f *fetcher) get(ctx context.Context, recordType, id string, expand bool, out any) error {
	return f.limit(ctx, func() error {
		return f.nc.GetRecord(ctx, recordType, id, expand, out)
	})
}

// subsidiaryAddressQuery reads a subsidiary's main address. NetSuite's REST
// API gives it only as a link, and its subrecord comes back empty, so it's
// read with SuiteQL, as the address's own fields.
const subsidiaryAddressQuery = `SELECT a.addressee, a.addr1, a.addr2, a.addr3, a.city, a.state, a.zip, a.country
FROM subsidiary s JOIN subsidiarymainaddress a ON a.nkey = s.mainaddress WHERE s.id = %s`

// expandMainAddress replaces the subsidiary's mainAddress, which NetSuite
// gives only as a link, with the address itself, so the supplier has one
// and rules see it in $src.
func (f *fetcher) expandMainAddress(ctx context.Context, id string, b *Bundle) error {
	var rec map[string]json.RawMessage
	if err := json.Unmarshal(b.Subsidiary, &rec); err != nil {
		return err
	}
	raw, ok := rec["mainAddress"]
	if !ok || !linkOnly(raw) || strings.Trim(id, "0123456789") != "" {
		return nil
	}
	var res *client.QueryResult
	if err := f.limit(ctx, func() error {
		var err error
		res, err = f.nc.Query(ctx, fmt.Sprintf(subsidiaryAddressQuery, id), 1, 0)
		return err
	}); err != nil {
		return err
	}
	if len(res.Items) == 0 {
		return nil
	}
	var row struct {
		Addressee string `json:"addressee"`
		Addr1     string `json:"addr1"`
		Addr2     string `json:"addr2"`
		Addr3     string `json:"addr3"`
		City      string `json:"city"`
		State     string `json:"state"`
		Zip       string `json:"zip"`
		Country   string `json:"country"`
	}
	if err := json.Unmarshal(res.Items[0], &row); err != nil {
		return err
	}
	addr := &Address{
		Addressee: row.Addressee, Addr1: row.Addr1, Addr2: row.Addr2, Addr3: row.Addr3,
		City: row.City, State: row.State, Zip: row.Zip,
	}
	if row.Country != "" {
		addr.Country = &Ref{ID: row.Country}
	}
	data, err := json.Marshal(addr)
	if err != nil {
		return err
	}
	rec["mainAddress"] = data
	if data, err = json.Marshal(rec); err != nil {
		return err
	}
	b.Subsidiary = data
	return nil
}

// linkOnly reports whether a subrecord holds its links and nothing else.
// A null or empty one has no address to fetch.
func linkOnly(raw json.RawMessage) bool {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return false
	}
	if _, ok := fields["links"]; !ok {
		return false
	}
	return len(fields) == 1
}

// fetchCall is one record fetch, shared by the tasks that ask for it.
type fetchCall struct {
	done chan struct{}
	err  error
}

// fetchInto loads the referenced record into the index, unless the reference
// is empty or the record was already loaded or is being loaded, in which
// case it waits for that fetch and returns its error.
func (f *fetcher) fetchInto(ctx context.Context, recordType string, ref *Ref, index map[string]json.RawMessage) error {
	if ref == nil || ref.ID == "" {
		return nil
	}
	key := recordType + "/" + ref.ID
	f.mu.Lock()
	if c, ok := f.calls[key]; ok {
		f.mu.Unlock()
		select {
		case <-c.done:
			return c.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if f.calls == nil {
		f.calls = make(map[string]*fetchCall)
	}
	c := &fetchCall{done: make(chan struct{})}
	f.calls[key] = c
	f.mu.Unlock()

	var data json.RawMessage
	err := f.get(ctx, recordType, ref.ID, false, &data)
	f.mu.Lock()
	if err != nil {
		c.err = fmt.Errorf("fetching %s %s: %w", recordType, ref.ID, err)
	} else {
		index[ref.ID] = data
	}
	f.mu.Unlock()
	close(c.done)
	return c.err
}

// records holds the typed versions of the records in a bundle.
type records struct {
	transaction *Transaction
	customer    *Customer
	subsidiary  *Subsidiary
	currencies  map[string]*Currency
	taxCodes    map[string]*SalesTaxItem
	related     map[string]*Transaction
	// taxCodeFields are the tax code records as plain JSON values, for
	// matching them with mappings.
	taxCodeFields map[string]map[string]any
}

func (b *Bundle) parse() (*records, error) {
	r := &records{
		transaction: new(Transaction),
		currencies:  make(map[string]*Currency, len(b.Currencies)),
		taxCodes:    make(map[string]*SalesTaxItem, len(b.TaxCodes)),
		related:     make(map[string]*Transaction, len(b.Related)),

		taxCodeFields: make(map[string]map[string]any, len(b.TaxCodes)),
	}
	if len(b.Transaction) == 0 {
		return nil, fmt.Errorf("bundle has no transaction")
	}
	if err := json.Unmarshal(b.Transaction, r.transaction); err != nil {
		return nil, fmt.Errorf("parsing transaction: %w", err)
	}
	if len(b.Customer) > 0 {
		r.customer = new(Customer)
		if err := json.Unmarshal(b.Customer, r.customer); err != nil {
			return nil, fmt.Errorf("parsing customer: %w", err)
		}
	}
	if len(b.Subsidiary) > 0 {
		r.subsidiary = new(Subsidiary)
		if err := json.Unmarshal(b.Subsidiary, r.subsidiary); err != nil {
			return nil, fmt.Errorf("parsing subsidiary: %w", err)
		}
	}
	for id, data := range b.Currencies {
		c := new(Currency)
		if err := json.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("parsing currency %s: %w", id, err)
		}
		r.currencies[id] = c
	}
	for id, data := range b.TaxCodes {
		tc := new(SalesTaxItem)
		if err := json.Unmarshal(data, tc); err != nil {
			return nil, fmt.Errorf("parsing tax code %s: %w", id, err)
		}
		r.taxCodes[id] = tc
		fields := make(map[string]any)
		if err := json.Unmarshal(data, &fields); err != nil {
			return nil, fmt.Errorf("parsing tax code %s: %w", id, err)
		}
		r.taxCodeFields[id] = fields
	}
	for id, data := range b.Related {
		tx := new(Transaction)
		if err := json.Unmarshal(data, tx); err != nil {
			return nil, fmt.Errorf("parsing related transaction %s: %w", id, err)
		}
		r.related[id] = tx
	}
	return r, nil
}

// supplierCountry provides the country where the supplier accounts for tax:
// the subsidiary's or, in accounts without OneWorld, the supplier party's.
func (r *records) supplierCountry(supplier *org.Party) (l10n.TaxCountryCode, error) {
	if r.subsidiary != nil {
		if r.subsidiary.Country == nil || r.subsidiary.Country.ID == "" {
			return "", fmt.Errorf("subsidiary %s: country is required", r.subsidiary.ID)
		}
		return l10n.TaxCountryCode(r.subsidiary.Country.ID), nil
	}
	if supplier == nil {
		return "", fmt.Errorf("a subsidiary, or a supplier party in accounts without OneWorld, is required to determine the supplier")
	}
	if supplier.TaxID != nil && supplier.TaxID.Country != "" {
		return supplier.TaxID.Country, nil
	}
	for _, a := range supplier.Addresses {
		if a != nil && a.Country != "" {
			return l10n.TaxCountryCode(a.Country), nil
		}
	}
	return "", fmt.Errorf("supplier: a tax ID or address with a country is required")
}

// transactionType returns the transaction's type ID in lowercase, e.g.
// "custinvc".
func (r *records) transactionType() string {
	if r.transaction.Type == nil {
		return ""
	}
	return strings.ToLower(r.transaction.Type.ID)
}
