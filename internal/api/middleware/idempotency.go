package middleware

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog/log"

	"github.com/yahya-elkady/ledger/internal/api/respond"
)

// idempotencyTTL is how long a captured response is replayable. 24h matches the
// window a client might safely retry a create within.
const idempotencyTTL = 24 * time.Hour

// reservationTTL bounds how long a key stays reserved if the process dies before
// finishing the request. It is longer than any normal processor call.
const reservationTTL = 5 * time.Minute

// pendingPrefix marks a reserved key whose request is still running. The rest of
// the value is a token identifying the request that owns the reservation.
const pendingPrefix = "pending:"

// redisFinishTimeout bounds the write that ends a reservation. That write must
// happen even if the client has disconnected, so it can't use the request's own
// cancellation.
const redisFinishTimeout = 3 * time.Second

// saveScript stores the final response, unless another request now owns the key.
var saveScript = redis.NewScript(`
local current = redis.call('GET', KEYS[1])
if not current or current == ARGV[1] then
  redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
end
return 0
`)

// releaseScript drops the reservation, only if the caller still owns it.
var releaseScript = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then
  redis.call('DEL', KEYS[1])
end
return 0
`)

// Idempotency provides replay-safe POST handling. A request atomically reserves
// its key before the handler runs, so simultaneous requests with the same key
// can't both reach the payment processor. When it finishes, its response is
// cached and later requests replay it. Requests that arrive while it is still
// running get a 409 with Retry-After.
type Idempotency struct {
	redis *redis.Client
}

// NewIdempotency wires the middleware to Redis.
func NewIdempotency(rdb *redis.Client) *Idempotency {
	return &Idempotency{redis: rdb}
}

// cachedResponse is the stored representation of a completed response. Body is
// JSON-encoded as base64 automatically for []byte.
type cachedResponse struct {
	Status      int    `json:"status"`
	Body        []byte `json:"body"`
	ContentType string `json:"content_type"`
}

// Handler enforces idempotency on POST requests. It must run after auth (it keys
// on the merchant) and is mounted only on authenticated write routes.
func (m *Idempotency) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only POST writes are idempotency-protected; everything else passes.
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}

		idemKey := r.Header.Get("Idempotency-Key")
		if idemKey == "" {
			respond.Error(w, r, http.StatusBadRequest, respond.CodeIdempotencyKeyRequired,
				"the Idempotency-Key header is required for this request")
			return
		}

		merchantID := MerchantID(r.Context())
		if merchantID == "" {
			// Idempotency is only mounted behind auth; a missing merchant means
			// a wiring bug, not a client error.
			log.Ctx(r.Context()).Error().Msg("idempotency middleware ran without an authenticated merchant")
			respond.Error(w, r, http.StatusInternalServerError, respond.CodeInternalError, "internal error")
			return
		}

		cacheKey := idempotencyCacheKey(merchantID, idemKey)

		// Reserve the key before doing any work: only one request can win.
		reservation := pendingPrefix + rand.Text()
		cached, state := m.reserve(r.Context(), cacheKey, reservation)
		switch state {
		case keyCompleted:
			// Idempotency keys are client-chosen request identifiers, not secrets.
			log.Ctx(r.Context()).Info().Str("merchant_id", merchantID).
				Str("idempotency_key", idemKey).Int("status", cached.Status).
				Msg("idempotent replay")
			if cached.ContentType != "" {
				w.Header().Set("Content-Type", cached.ContentType)
			}
			w.Header().Set("Idempotency-Replayed", "true")
			w.WriteHeader(cached.Status)
			_, _ = w.Write(cached.Body)
			return
		case keyInProgress:
			w.Header().Set("Retry-After", "1")
			respond.Error(w, r, http.StatusConflict, respond.CodeIdempotencyConflict,
				"a request with this idempotency key is still in progress; retry shortly")
			return
		}

		// This request owns the key. Unless a final response is saved below, give
		// the key back so the client can retry (this also covers a panic).
		saved := false
		defer func() {
			if !saved {
				m.release(r.Context(), cacheKey, reservation)
			}
		}()

		rec := &responseRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		if isFinal(rec.status) {
			m.save(r.Context(), cacheKey, reservation, cachedResponse{
				Status:      rec.status,
				Body:        rec.body.Bytes(),
				ContentType: w.Header().Get("Content-Type"),
			})
			saved = true
		}

		w.WriteHeader(rec.status)
		_, _ = w.Write(rec.body.Bytes())
	})
}

// isFinal reports whether a response should be replayed to later requests.
// Server errors are typically transient, and a 409 describes a clash with
// another request rather than the outcome of this one.
func isFinal(status int) bool {
	return status < http.StatusInternalServerError && status != http.StatusConflict
}

// keyState is what reserve found for an idempotency key.
type keyState int

const (
	keyReserved   keyState = iota // the caller should run the request
	keyInProgress                 // another request holds the key
	keyCompleted                  // a cached response is available
)

// reserve claims the key atomically (SET NX), or reports why it can't be claimed.
//
// If Redis is unavailable it lets the request run, as the rate limiter does.
// Charges stay protected then by the idempotency key sent to the processor and
// by the UNIQUE constraint on charges.idempotency_key.
func (m *Idempotency) reserve(ctx context.Context, key, reservation string) (cachedResponse, keyState) {
	// The key can be released between the SET and the GET, so try a few times.
	for range 3 {
		won, err := m.redis.SetNX(ctx, key, reservation, reservationTTL).Result()
		if err != nil {
			log.Ctx(ctx).Error().Err(err).Msg("idempotency store unavailable, failing open")
			return cachedResponse{}, keyReserved
		}
		if won {
			return cachedResponse{}, keyReserved
		}

		raw, err := m.redis.Get(ctx, key).Result()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil || strings.HasPrefix(raw, pendingPrefix) {
			return cachedResponse{}, keyInProgress
		}
		var cr cachedResponse
		if err := json.Unmarshal([]byte(raw), &cr); err != nil {
			log.Ctx(ctx).Error().Err(err).Msg("unreadable cached idempotent response")
			return cachedResponse{}, keyInProgress
		}
		return cr, keyCompleted
	}
	return cachedResponse{}, keyInProgress
}

// save replaces the reservation with the final response for idempotencyTTL.
func (m *Idempotency) save(ctx context.Context, key, reservation string, cr cachedResponse) {
	raw, err := json.Marshal(cr)
	if err != nil {
		return
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisFinishTimeout)
	defer cancel()
	if err := saveScript.Run(finishCtx, m.redis, []string{key}, reservation, raw, idempotencyTTL.Milliseconds()).Err(); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msg("failed to cache idempotent response")
	}
}

// release gives the key back after a request that produced no final response.
func (m *Idempotency) release(ctx context.Context, key, reservation string) {
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redisFinishTimeout)
	defer cancel()
	if err := releaseScript.Run(finishCtx, m.redis, []string{key}, reservation).Err(); err != nil {
		log.Ctx(ctx).Warn().Err(err).Msg("failed to release idempotency key")
	}
}

func idempotencyCacheKey(merchantID, idemKey string) string {
	return "idempotency:" + merchantID + ":" + idemKey
}

// responseRecorder buffers a handler's response so it can be both cached and
// then written to the real client. It captures status and body; headers are set
// directly on the embedded ResponseWriter by the handler, so they are already in
// place when we flush.
type responseRecorder struct {
	http.ResponseWriter
	status      int
	body        bytes.Buffer
	wroteHeader bool
}

// WriteHeader records the status without writing it through (the flush does that).
func (rec *responseRecorder) WriteHeader(code int) {
	if !rec.wroteHeader {
		rec.status = code
		rec.wroteHeader = true
	}
}

// Write buffers the body instead of writing through, so we can capture it.
func (rec *responseRecorder) Write(b []byte) (int, error) {
	if !rec.wroteHeader {
		rec.WriteHeader(http.StatusOK)
	}
	return rec.body.Write(b)
}
