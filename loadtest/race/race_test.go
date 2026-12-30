//go:build loadtest

// Package race_test sends concurrent duplicates through the real router,
// idempotency middleware and Stripe/Plaid adapters. Redis and the charge store
// are in-memory, so its timings are not load-test results. See ../README.md.
package race_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	stripesdk "github.com/stripe/stripe-go/v76"

	"github.com/yahya-elkady/ledger/internal/api"
	"github.com/yahya-elkady/ledger/internal/api/handlers"
	"github.com/yahya-elkady/ledger/internal/api/middleware"
	"github.com/yahya-elkady/ledger/internal/auth"
	"github.com/yahya-elkady/ledger/internal/models"
	"github.com/yahya-elkady/ledger/internal/processor"
	"github.com/yahya-elkady/ledger/internal/processor/plaid"
	"github.com/yahya-elkady/ledger/internal/processor/stripe"
	"github.com/yahya-elkady/ledger/internal/ratelimit"
	"github.com/yahya-elkady/ledger/internal/store"
)

type memCharges struct {
	handlers.ChargeStore
	mu   sync.Mutex
	keys map[string]bool
}

// Same rule as the DB: idempotency_key is UNIQUE.
func (m *memCharges) CreateCharge(_ context.Context, c store.NewCharge) (*models.Charge, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.keys[c.IdempotencyKey] {
		return nil, store.ErrIdempotencyConflict
	}
	m.keys[c.IdempotencyKey] = true
	return &models.Charge{ID: fmt.Sprint(len(m.keys)), Status: c.Status, Processor: c.Processor, Currency: c.Currency, Amount: c.Amount, Mode: c.Mode}, nil
}

type memAudit struct{}

func (memAudit) WriteAuditLog(context.Context, store.AuditEntry) error { return nil }

type oneKey struct{}

func (oneKey) GetAPIKeyByHash(context.Context, string) (*store.APIKeyRecord, error) {
	return &store.APIKeyRecord{ID: "k1", MerchantID: "m1", Mode: "test", Scope: []string{"write"}}, nil
}

func TestLoadtestRace(t *testing.T) {
	ca, err := os.ReadFile(os.Getenv("MOCK_CA"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(ca)
	tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}, MaxIdleConnsPerHost: 100,
		DialContext: func(ctx context.Context, n, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			if port == "443" { // every vendor call goes to the mock, whatever the host
				addr = "127.0.0.1:18443"
			}
			return (&net.Dialer{}).DialContext(ctx, n, addr)
		}}
	http.DefaultTransport = tr
	stripesdk.SetHTTPClient(&http.Client{Transport: tr})

	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	jwtMgr, _ := auth.NewJWTManager("access-secret-thirty-two-chars-min!!", "refresh-secret-thirty-two-chars-min", time.Minute, time.Hour)
	hasher := auth.NewAPIKeyHasher("api-key-hmac-secret-thirty-two-chars")
	gen, err := hasher.Generate(auth.KeyTypeSecret, "test")
	if err != nil {
		t.Fatal(err)
	}
	mem := &memCharges{keys: map[string]bool{}}
	proc := processor.NewMux(stripe.New(stripe.Config{TestKey: "sk_test_mock"}), map[string]processor.ChargePayoutProcessor{
		processor.Plaid: plaid.New(plaid.Config{ClientID: "mock", SandboxSecret: "mock"})})
	srv := httptest.NewServer(api.NewRouter(api.RouterDeps{
		Handlers:    handlers.New(handlers.Deps{JWT: jwtMgr, Hasher: hasher, Charges: mem, Audit: memAudit{}, Processor: proc}),
		Auth:        middleware.NewAuthenticator(oneKey{}, jwtMgr, hasher, rdb),
		RateLimit:   middleware.NewRateLimitMiddleware(ratelimit.NewRateLimiter(rdb), 1e8, 1e8, 1e8),
		Idempotency: middleware.NewIdempotency(rdb),
		Health:      func(http.ResponseWriter, *http.Request) {}, AuthRatePerMin: 10}))
	defer srv.Close()

	post := func(key, processorName, method string) (int, string) {
		b, _ := json.Marshal(map[string]any{"amount": 1099, "currency": "USD", "processor": processorName, "payment_method_id": method, "description": key})
		req, _ := http.NewRequest("POST", srv.URL+"/v1/charges", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+gen.Plaintext)
		req.Header.Set("Idempotency-Key", key)
		resp, err := srv.Client().Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}

	if c, b := post("plaid-1", "plaid", "access_mock_0|acct"); c != 201 {
		t.Fatalf("plaid: %d %s", c, b)
	}
	if c, b := post("seq-1", "stripe", "pm_mock_0"); c != 201 {
		t.Fatalf("stripe: %d %s", c, b)
	}
	c, _ := post("seq-1", "stripe", "pm_mock_0")
	t.Logf("sequential replay status: %d", c)

	const keys, copies = 100, 10
	burst, later := map[int]int{}, map[int]int{}
	for k := 0; k < keys; k++ {
		key := fmt.Sprintf("burst-%d", k)
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < copies; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, _ := post(key, "stripe", "pm_mock_100")
				mu.Lock()
				burst[c]++
				mu.Unlock()
			}()
		}
		wg.Wait()
		c, _ := post(key, "stripe", "pm_mock_100")
		later[c]++
	}
	t.Logf("%d keys x %d simultaneous copies", keys, copies)
	t.Logf("burst statuses: %v", burst)
	t.Logf("later single retry statuses: %v", later)
	t.Logf("rows stored: %d (expected %d)", len(mem.keys), keys+2)
	if burst[201] != keys || later[201] != keys {
		t.Errorf("want one 201 per key in the burst and for every later retry")
	}
}
