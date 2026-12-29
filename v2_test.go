package nordigen

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// Keep the real Transport in the request path, replacing only its network hop.
type v2Transport struct {
	t     *testing.T
	steps []v2Step
}

type v2Step struct {
	method, path string
	bearer       string
	fields       map[string]interface{}
	status       int
	response     string
}

func newV2Client(t *testing.T, steps ...v2Step) *Client {
	rt := &v2Transport{t, steps}
	t.Cleanup(func() {
		if len(rt.steps) != 0 {
			t.Errorf("missing request to %s", rt.steps[0].path)
		}
	})
	c := &Client{secretId: "test-id", secretKey: "test-key", m: &sync.RWMutex{}}
	c.c = &http.Client{Transport: Transport{rt: rt, cli: c}}
	return c
}

func (rt *v2Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	t := rt.t
	if req.Body != nil {
		defer req.Body.Close()
	}
	if len(rt.steps) == 0 {
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
	}
	step := rt.steps[0]
	rt.steps = rt.steps[1:]
	wantURL := "https://bankaccountdata.gocardless.com/api/v2/" + step.path
	if req.Method != step.method || req.URL.String() != wantURL {
		t.Fatalf("got %s %s, want %s %s", req.Method, req.URL, step.method, wantURL)
	}
	for _, header := range []string{"Accept", "Content-Type"} {
		if got := req.Header.Get(header); got != "application/json" {
			t.Errorf("%s: %s = %q, want application/json", step.path, header, got)
		}
	}
	if step.bearer != "" && req.Header.Get("Authorization") != "Bearer "+step.bearer {
		t.Errorf("%s: unexpected Authorization header", step.path)
	}
	if step.fields != nil {
		if req.Body == nil {
			t.Fatalf("%s: missing request body", step.path)
		}
		var body map[string]interface{}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Fatalf("%s: decoding request: %v", step.path, err)
		}
		for key, want := range step.fields {
			if !reflect.DeepEqual(body[key], want) {
				t.Errorf("%s: %s = %v, want %v", step.path, key, body[key], want)
			}
		}
	}
	return &http.Response{
		StatusCode: step.status,
		Body:       io.NopCloser(strings.NewReader(step.response)),
	}, nil
}

func TestV2TokenRefreshAndInstitutions(t *testing.T) {
	c := newV2Client(t, v2Step{
		method: http.MethodPost, path: "token/new/", status: http.StatusOK,
		fields:   map[string]interface{}{"secret_id": "test-id", "secret_key": "test-key"},
		response: `{"access":"first","access_expires":60,"refresh":"keep","refresh_expires":600}`,
	}, v2Step{
		method: http.MethodGet, path: "institutions/?country=GB", status: http.StatusOK,
		bearer:   "first",
		response: `[{"id":"bank","name":"Test Bank","countries":["GB"]}]`,
	}, v2Step{
		method: http.MethodPost, path: "token/refresh/", status: http.StatusOK,
		fields:   map[string]interface{}{"refresh": "keep"},
		response: `{"access":"second","access_expires":120}`,
	}, v2Step{
		method: http.MethodGet, path: "institutions/bank/", status: http.StatusOK,
		bearer:   "second",
		response: `{"id":"bank","transaction_total_days":"90"}`,
	})
	ctx := context.Background()
	if err := c.newToken(ctx); err != nil {
		t.Fatal(err)
	}
	banks, err := c.ListInstitutions("GB")
	if err != nil || len(banks) != 1 || banks[0].Name != "Test Bank" {
		t.Fatalf("ListInstitutions = %+v, %v", banks, err)
	}
	if err := c.refreshToken(ctx); err != nil {
		t.Fatal(err)
	}
	// A refresh response may omit the original refresh token and its lifetime.
	if c.token.Refresh != "keep" || c.token.RefreshExpires != 600 || c.token.AccessExpires != 120 {
		t.Fatalf("unexpected token after refresh: %+v", c.token)
	}
	bank, err := c.GetInstitution(banks[0].Id)
	if err != nil || bank.TransactionTotalDays != "90" {
		t.Fatalf("GetInstitution = %+v, %v", bank, err)
	}
}

func TestV2AgreementAndRequisitions(t *testing.T) {
	c := newV2Client(t, v2Step{
		method: http.MethodPost, path: "agreements/enduser/", status: http.StatusCreated,
		fields:   map[string]interface{}{"institution_id": "bank", "access_scope": []interface{}{"balances"}},
		response: `{"id":"agreement","access_valid_for_days":90}`,
	}, v2Step{
		method: http.MethodPost, path: "requisitions/", status: http.StatusCreated,
		fields:   map[string]interface{}{"agreement": "agreement", "institution_id": "bank", "reference": "ref"},
		response: `{"id":"req","status":"CR","link":"https://example.org/authorize"}`,
	}, v2Step{
		method: http.MethodGet, path: "requisitions/req/", status: http.StatusOK,
		response: `{"id":"req","status":"LN","accounts":["account"]}`,
	})
	agreement, err := c.CreateEndUserAgreement(EndUserAgreement{
		InstitutionId: "bank", AccessScope: []string{"balances"},
	})
	if err != nil || agreement.Id != "agreement" || agreement.AccessValidForDays != 90 {
		t.Fatalf("CreateEndUserAgreement = %+v, %v", agreement, err)
	}
	req, err := c.CreateRequisition(Requisition{
		InstitutionId: "bank", Agreement: agreement.Id, Reference: "ref",
	})
	if err != nil || req.Status != "CR" || req.Link != "https://example.org/authorize" {
		t.Fatalf("CreateRequisition = %+v, %v", req, err)
	}
	linked, err := c.GetRequisition(req.Id)
	if err != nil || linked.Status != "LN" || len(linked.Accounts) != 1 || linked.Accounts[0] != "account" {
		t.Fatalf("GetRequisition = %+v, %v", linked, err)
	}
}

func TestV2ListRequisitions(t *testing.T) {
	c := newV2Client(t, v2Step{
		method: http.MethodGet, path: "requisitions/", status: http.StatusOK,
		response: `{"next":"https://example.org/api/v2/requisitions/?limit=1&offset=1","results":[{"id":"first"}]}`,
	}, v2Step{
		method: http.MethodGet, path: "requisitions/?limit=1&offset=1", status: http.StatusOK,
		response: `{"next":null,"results":[{"id":"second"}]}`,
	})
	got, err := c.ListRequisitions()
	if err != nil || len(got) != 2 || got[0].Id != "first" || got[1].Id != "second" {
		t.Fatalf("ListRequisitions = %+v, %v", got, err)
	}
}

func TestV2Accounts(t *testing.T) {
	c := newV2Client(t, v2Step{
		method: http.MethodGet, path: "accounts/acc/", status: http.StatusOK,
		response: `{"id":"acc","institution_id":"bank","status":"READY"}`,
	}, v2Step{
		method: http.MethodGet, path: "accounts/acc/details/", status: http.StatusOK,
		response: `{"account":{"resourceId":"resource","ownerName":"Test User"}}`,
	}, v2Step{
		method: http.MethodGet, path: "accounts/acc/balances/", status: http.StatusOK,
		response: `{"balances":[{"balanceAmount":{"amount":"10.50","currency":"EUR"}}]}`,
	}, v2Step{
		method: http.MethodGet, path: "accounts/acc/transactions/", status: http.StatusOK,
		response: `{"transactions":{
			"booked":[{"transactionId":"tx1","remittanceInformationStructuredArray":["invoice"]}],
			"pending":[{"transactionId":"tx2","transactionAmount":{"amount":"-2.50","currency":"EUR"}}]
		}}`,
	})
	meta, err := c.GetAccountMetadata("acc")
	if err != nil || meta.InstitutionId != "bank" || meta.Status != "READY" {
		t.Fatalf("GetAccountMetadata = %+v, %v", meta, err)
	}
	details, err := c.GetAccountDetails(meta.Id)
	if err != nil || details.Account.ResourceId != "resource" || details.Account.OwnerName != "Test User" {
		t.Fatalf("GetAccountDetails = %+v, %v", details, err)
	}
	balances, err := c.GetAccountBalances(meta.Id)
	want := AccountBalanceAmount{Amount: "10.50", Currency: "EUR"}
	if err != nil || len(balances.Balances) != 1 || balances.Balances[0].BalanceAmount != want {
		t.Fatalf("GetAccountBalances = %+v, %v", balances, err)
	}
	tx, err := c.GetAccountTransactions(meta.Id)
	booked, pending := tx.Transactions.Booked, tx.Transactions.Pending
	if err != nil || len(booked) != 1 || len(pending) != 1 {
		t.Fatalf("GetAccountTransactions = %+v, %v", tx, err)
	}
	if booked[0].TransactionId != "tx1" || !reflect.DeepEqual(booked[0].RemittanceInformationStructuredArray, []string{"invoice"}) {
		t.Errorf("unexpected booked transaction: %+v", booked[0])
	}
	if pending[0].TransactionId != "tx2" || pending[0].TransactionAmount.Amount != "-2.50" {
		t.Errorf("unexpected pending transaction: %+v", pending[0])
	}
}

func TestV2AccountAPIError(t *testing.T) {
	const body = `{"detail":"account not found"}`
	c := newV2Client(t, v2Step{
		method: http.MethodGet, path: "accounts/missing/", status: http.StatusNotFound, response: body,
	})
	_, err := c.GetAccountMetadata("missing")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || apiErr.Body != body {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestV2AgreementMarshalError(t *testing.T) {
	c := newV2Client(t)
	_, err := c.CreateEndUserAgreement(EndUserAgreement{Accepted: make(chan int)})
	var unsupported *json.UnsupportedTypeError
	if !errors.As(err, &unsupported) {
		t.Fatalf("expected unsupported type error, got %v", err)
	}
}

func TestV2InvalidNextURL(t *testing.T) {
	const body = `{"next":"https://example.org/%zz","results":[{"id":"first"}]}`
	c := newV2Client(t, v2Step{
		method: http.MethodGet, path: "requisitions/", status: http.StatusOK, response: body,
	})
	got, err := c.ListRequisitions()
	var apiErr *APIError
	var urlErr *url.Error
	if !errors.As(err, &apiErr) || apiErr.Body != body || !errors.As(err, &urlErr) || len(got) != 0 {
		t.Fatalf("ListRequisitions = %+v, %v, want a wrapped URL error and no results", got, err)
	}
}
