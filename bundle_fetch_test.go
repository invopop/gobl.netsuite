package netsuite_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	netsuite "github.com/invopop/gobl.netsuite"
	"github.com/invopop/gobl.netsuite/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeNetSuite serves records by path, counting requests and how many run
// at once.
type fakeNetSuite struct {
	records map[string]string
	// query is the response to any SuiteQL query.
	query string
	// queries are the SuiteQL queries received, with their URL query.
	queries []string
	delay   time.Duration

	mu      sync.Mutex
	calls   map[string]int
	active  int
	maxSeen int
	// invoices counts the invoice requests running, and the most at once.
	invoices, maxInvoices int
}

func (f *fakeNetSuite) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.calls[r.URL.Path]++
	f.active++
	f.maxSeen = max(f.maxSeen, f.active)
	invoice := strings.Contains(r.URL.Path, "/record/v1/invoice/")
	if invoice {
		f.invoices++
		f.maxInvoices = max(f.maxInvoices, f.invoices)
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.active--
		if invoice {
			f.invoices--
		}
		f.mu.Unlock()
	}()
	time.Sleep(f.delay)
	if r.URL.Path == "/services/rest/query/v1/suiteql" {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.RawQuery+" "+string(body))
		f.mu.Unlock()
		_, _ = w.Write([]byte(f.query))
		return
	}
	body, ok := f.records[strings.TrimPrefix(r.URL.Path, "/services/rest/record/v1/")]
	if !ok {
		http.Error(w, `{"title":"Not Found"}`, http.StatusNotFound)
		return
	}
	_, _ = w.Write([]byte(body))
}

func newFakeNetSuite(t *testing.T, records map[string]string) (*fakeNetSuite, *client.Client) {
	t.Helper()
	f := &fakeNetSuite{records: records, delay: 20 * time.Millisecond, calls: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	auth := &client.TBA{ConsumerKey: "ck", ConsumerSecret: "cs", TokenID: "tk", TokenSecret: "ts"}
	nc, err := client.New("1234567", auth, client.WithBaseURL(srv.URL))
	require.NoError(t, err)
	return f, nc
}

func fetchRecords() map[string]string {
	return map[string]string{
		"invoice/1": `{"id":"1","entity":{"id":"10"},"subsidiary":{"id":"20"},"currency":{"id":"1"},
			"item":{"items":[{"line":1,"taxCode":{"id":"5"}},{"line":2,"taxCode":{"id":"6"}},{"line":3,"taxCode":{"id":"5"}}]}}`,
		"customer/10":    `{"id":"10","companyName":"Acme"}`,
		"subsidiary/20":  `{"id":"20","currency":{"id":"2"}}`,
		"currency/1":     `{"id":"1","symbol":"EUR"}`,
		"currency/2":     `{"id":"2","symbol":"USD"}`,
		"salestaxitem/5": `{"id":"5","itemId":"S-DE"}`,
		"salestaxitem/6": `{"id":"6","itemId":"Z-DE"}`,
	}
}

func TestFetchInvoiceRelatedRecords(t *testing.T) {
	f, nc := newFakeNetSuite(t, fetchRecords())

	b, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	require.NoError(t, err)

	assert.JSONEq(t, `{"id":"10","companyName":"Acme"}`, string(b.Customer))
	assert.JSONEq(t, `{"id":"20","currency":{"id":"2"}}`, string(b.Subsidiary))
	assert.Len(t, b.Currencies, 2, "the transaction's and the subsidiary's currency")
	assert.Contains(t, b.Currencies, "1")
	assert.Contains(t, b.Currencies, "2")
	assert.Len(t, b.TaxCodes, 2)
	assert.Contains(t, b.TaxCodes, "5")
	assert.Contains(t, b.TaxCodes, "6")

	assert.Equal(t, 1, f.calls["/services/rest/record/v1/salestaxitem/5"], "a tax code used on two lines is fetched once")
	assert.Greater(t, f.maxSeen, 1, "related records are fetched at the same time")
	assert.LessOrEqual(t, f.maxSeen, 3, "at most three requests at once")
}

func TestFetchInvoiceRelatedRecordError(t *testing.T) {
	records := fetchRecords()
	delete(records, "salestaxitem/6")
	_, nc := newFakeNetSuite(t, records)

	_, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	assert.ErrorContains(t, err, "fetching salestaxitem 6")
}

func TestFetchInvoiceSharedCurrencyOnce(t *testing.T) {
	records := fetchRecords()
	records["subsidiary/20"] = `{"id":"20","currency":{"id":"1"}}`
	f, nc := newFakeNetSuite(t, records)

	b, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	require.NoError(t, err)

	assert.Len(t, b.Currencies, 1)
	assert.Equal(t, 1, f.calls["/services/rest/record/v1/currency/1"], "a currency that's both the transaction's and the subsidiary's is fetched once")
}

func TestFetchCreditMemoPrecedingInvoices(t *testing.T) {
	records := fetchRecords()
	records["creditmemo/7"] = `{"id":"7","entity":{"id":"10"},"subsidiary":{"id":"20"},"currency":{"id":"1"},
		"apply":{"items":[{"apply":true,"doc":{"id":"1"}},{"apply":true,"doc":{"id":"2"}},{"apply":true,"doc":{"id":"3"}},{"apply":true,"doc":{"id":"4"}}]}}`
	for _, id := range []string{"2", "3", "4"} {
		records["invoice/"+id] = `{"id":"` + id + `"}`
	}
	f, nc := newFakeNetSuite(t, records)
	f.query = `{"items":[{"id":"1","type":"CustInvc"},{"id":"2","type":"CustInvc"},{"id":"3","type":"CustInvc"},{"id":"4","type":"CustInvc"}],"hasMore":false}`

	b, err := netsuite.FetchCreditMemo(t.Context(), nc, "7")
	require.NoError(t, err)

	assert.Len(t, b.Related, 4)
	assert.Greater(t, f.maxInvoices, 1, "the preceding invoices are fetched at the same time")
	assert.LessOrEqual(t, f.maxSeen, 3, "at most three requests at once, across all tasks")
}

func TestFetchInvoiceSubsidiaryMainAddress(t *testing.T) {
	records := fetchRecords()
	records["subsidiary/20"] = `{"id":"20","currency":{"id":"2"},"federalIdNumber":"B42962936","legalName":"Syngoi",
		"mainAddress":{"links":[{"href":"https://x/services/rest/record/v1/subsidiary/20/mainAddress","rel":"self"}]}}`
	f, nc := newFakeNetSuite(t, records)
	f.query = `{"items":[{"links":[],"addr1":"Ibaizabal Bidea","city":"Zamudio","state":"Bizkaia","zip":"48170","country":"ES"}],"hasMore":false}`

	b, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	require.NoError(t, err)

	assert.Contains(t, string(b.Subsidiary), `"mainAddress":{"addr1":"Ibaizabal Bidea","city":"Zamudio","state":"Bizkaia","zip":"48170","country":{"id":"ES"}}`, "the address replaces the link")
	require.Len(t, f.queries, 1)
	q := f.queries[0]
	assert.Contains(t, q, "limit=1")
	assert.Contains(t, q, "SELECT a.addressee, a.addr1, a.addr2, a.addr3, a.city, a.state, a.zip, a.country")
	assert.Contains(t, q, "JOIN subsidiarymainaddress a ON a.nkey = s.mainaddress")
	assert.Contains(t, q, "WHERE s.id = 20")
}

func TestFetchInvoiceSubsidiaryMainAddressNone(t *testing.T) {
	records := fetchRecords()
	records["subsidiary/20"] = `{"id":"20","currency":{"id":"2"},"mainAddress":{"links":[]}}`
	f, nc := newFakeNetSuite(t, records)
	f.query = `{"items":[],"hasMore":false}`

	b, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	require.NoError(t, err)
	assert.Contains(t, string(b.Subsidiary), `"mainAddress":{"links":[]}`, "left as it was")
}

func TestFetchInvoiceSubsidiaryAddressAlreadyExpanded(t *testing.T) {
	records := fetchRecords()
	records["subsidiary/20"] = `{"id":"20","currency":{"id":"2"},"mainAddress":{"city":"Zamudio","country":{"id":"ES"}}}`
	f, nc := newFakeNetSuite(t, records)

	_, err := netsuite.FetchInvoice(t.Context(), nc, "1")
	require.NoError(t, err)
	assert.Zero(t, f.calls["/services/rest/query/v1/suiteql"], "not fetched again")
}

func TestFetchInvoiceSubsidiaryWithoutAddress(t *testing.T) {
	for name, addr := range map[string]string{"null": `null`, "empty": `{}`} {
		t.Run(name, func(t *testing.T) {
			records := fetchRecords()
			records["subsidiary/20"] = `{"id":"20","currency":{"id":"2"},"mainAddress":` + addr + `}`
			f, nc := newFakeNetSuite(t, records)

			_, err := netsuite.FetchInvoice(t.Context(), nc, "1")
			require.NoError(t, err)
			assert.Zero(t, f.calls["/services/rest/query/v1/suiteql"], "no link, nothing to fetch")
		})
	}
}
