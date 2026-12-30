package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// statusHandler counts its calls and answers with the given status.
func statusHandler(calls *int32, status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(calls, 1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"id":"charge_1"}`))
	})
}

func serve(h http.Handler, key string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, authedPOST(key))
	return rr
}

// Simultaneous requests with one key must run the handler once. The others get
// a 409 that is never cached, so a later retry sees the original response.
func TestIdempotencyConcurrentSameKeyRunsOnce(t *testing.T) {
	const copies = 20
	var calls int32
	handler := NewIdempotency(newRedis(t)).Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		time.Sleep(200 * time.Millisecond) // a processor call in flight
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"charge_1"}`))
	}))

	start := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, copies)
	var wg sync.WaitGroup
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i] = serve(handler, "same-key")
		}()
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("handler ran %d times, want 1", got)
	}
	created := 0
	for _, rr := range results {
		switch rr.Code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			if rr.Header().Get("Retry-After") == "" {
				t.Error("in-progress 409 should carry Retry-After")
			}
		default:
			t.Errorf("unexpected status %d", rr.Code)
		}
	}
	if created != 1 {
		t.Errorf("%d requests got 201, want 1", created)
	}

	retry := serve(handler, "same-key")
	if retry.Code != http.StatusCreated || retry.Body.String() != `{"id":"charge_1"}` {
		t.Errorf("later retry = %d %s, want the original 201", retry.Code, retry.Body.String())
	}
}

// A 5xx or a 409 is not a final answer, so the key must be usable again.
func TestIdempotencyReleasesKeyOnRetryableStatus(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls int32
			handler := NewIdempotency(newRedis(t)).Handler(statusHandler(&calls, status))
			for range 2 {
				if rr := serve(handler, "key"); rr.Code != status {
					t.Errorf("status = %d, want %d", rr.Code, status)
				}
			}
			if calls != 2 {
				t.Errorf("handler ran %d times, want 2", calls)
			}
		})
	}
}

func TestIdempotencyReleasesKeyOnPanic(t *testing.T) {
	idem := NewIdempotency(newRedis(t))
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic should propagate to the recoverer")
			}
		}()
		serve(idem.Handler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") })), "key")
	}()

	var calls int32
	if rr := serve(idem.Handler(statusHandler(&calls, http.StatusCreated)), "key"); rr.Code != http.StatusCreated {
		t.Errorf("status after panic = %d, want 201", rr.Code)
	}
}

// If the client hangs up mid-request, the outcome must still be saved for its retry.
func TestIdempotencySavesResponseAfterClientDisconnect(t *testing.T) {
	idem := NewIdempotency(newRedis(t))
	var calls int32
	ctx, cancel := context.WithCancel(authedPOST("key").Context())
	first := idem.Handler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
		cancel()
		w.WriteHeader(http.StatusCreated)
	}))
	first.ServeHTTP(httptest.NewRecorder(), authedPOST("key").WithContext(ctx))

	rr := serve(idem.Handler(statusHandler(&calls, http.StatusCreated)), "key")
	if rr.Header().Get("Idempotency-Replayed") != "true" || calls != 1 {
		t.Errorf("retry not replayed: status %d, handler ran %d times", rr.Code, calls)
	}
}

// A request that outlives its reservation must not remove its successor's.
func TestIdempotencyStaleOwnerKeepsNewReservation(t *testing.T) {
	rdb := newRedis(t)
	key := idempotencyCacheKey("merchant-1", "key")
	handler := NewIdempotency(rdb).Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rdb.Set(r.Context(), key, pendingPrefix+"someone-else", time.Minute)
		w.WriteHeader(http.StatusBadGateway)
	}))
	serve(handler, "key")
	if got := rdb.Get(context.Background(), key).Val(); got != pendingPrefix+"someone-else" {
		t.Errorf("reservation = %q, want the new owner's", got)
	}
}

// Redis being down must not take writes down; the processor's own idempotency
// key and the database constraint still apply.
func TestIdempotencyFailsOpenWithoutRedis(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 50 * time.Millisecond})
	t.Cleanup(func() { _ = rdb.Close() })
	var calls int32
	if rr := serve(NewIdempotency(rdb).Handler(statusHandler(&calls, http.StatusCreated)), "key"); rr.Code != http.StatusCreated {
		t.Errorf("status = %d, want 201", rr.Code)
	}
}
