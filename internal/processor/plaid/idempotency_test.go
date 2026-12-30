package plaid

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	plaid "github.com/plaid/plaid-go/v31/plaid"

	"github.com/yahya-elkady/ledger/internal/processor"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Plaid deduplicates on the authorization, so that call must carry the key.
func TestCreateChargeSendsIdempotencyKey(t *testing.T) {
	var got string
	cfg := plaid.NewConfiguration()
	cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"transfer":{"id":"tr_1","status":"pending"},"request_id":"r"}`
		if r.URL.Path == "/transfer/authorization/create" {
			var req struct {
				IdempotencyKey string `json:"idempotency_key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decoding request: %v", err)
			}
			got = req.IdempotencyKey
			body = `{"authorization":{"id":"auth_1"},"request_id":"r"}`
		}
		return &http.Response{StatusCode: http.StatusOK, Request: r,
			Header: http.Header{"Content-Type": {"application/json"}},
			Body:   io.NopCloser(strings.NewReader(body))}, nil
	})}
	c := &Client{sandbox: plaid.NewAPIClient(cfg), policy: processor.DefaultRetryPolicy}

	res, err := c.CreateCharge(context.Background(), processor.ChargeRequest{
		Mode: "test", Amount: 100, ProcessorMethodID: "access|acct", IdempotencyKey: "charge-key",
	})
	if err != nil || res.ProcessorChargeID != "tr_1" {
		t.Fatalf("CreateCharge = %+v, %v", res, err)
	}
	if got != "charge-key" {
		t.Errorf("idempotency_key = %q, want charge-key", got)
	}
}
