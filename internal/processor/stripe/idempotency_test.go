package stripe

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	stripe "github.com/stripe/stripe-go/v76"
	"github.com/stripe/stripe-go/v76/client"

	"github.com/yahya-elkady/ledger/internal/processor"
)

// Every attempt of one charge must carry the caller's key; otherwise a retry
// after a lost response would charge the card again.
func TestCreateChargeSendsSameIdempotencyKeyOnRetry(t *testing.T) {
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		if len(keys) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"type":"api_error","message":"boom"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"pi_1","object":"payment_intent","status":"succeeded"}`))
	}))
	defer srv.Close()

	// SDK retries are off so that this exercises our own retry loop.
	backend := stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL: stripe.String(srv.URL), MaxNetworkRetries: stripe.Int64(0),
	})
	c := &Client{
		test:   client.New("sk_test_x", &stripe.Backends{API: backend, Connect: backend, Uploads: backend}),
		policy: processor.RetryPolicy{MaxAttempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
	}

	res, err := c.CreateCharge(context.Background(), processor.ChargeRequest{
		Mode: "test", Amount: 100, Currency: "USD", ProcessorMethodID: "pm_x", IdempotencyKey: "charge-key",
	})
	if err != nil || res.ProcessorChargeID != "pi_1" {
		t.Fatalf("CreateCharge = %+v, %v", res, err)
	}
	if len(keys) != 2 || keys[0] != "charge-key" || keys[1] != "charge-key" {
		t.Errorf("Idempotency-Key per attempt = %q, want charge-key twice", keys)
	}
}
