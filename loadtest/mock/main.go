// Command mock impersonates the few Stripe and Plaid endpoints the API calls,
// for local load tests only. It creates a throwaway CA at startup and shares
// only the CA certificate, so the unmodified API image can trust it.
//
// Latency comes from the payment method: "pm_mock_100" waits 100 ms.
// Charges are counted per description; k6 sends the idempotency key there, so
// /__mock/stats shows how often each key was really charged at the processor.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"flag"
	"fmt"
	"log"
	"math/big"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	seq    atomic.Int64
	mu     sync.Mutex
	perKey = map[string]int{}
	byPath = map[string]int{}

	latencyRE = regexp.MustCompile(`mock_(\d+)`)
)

func hit(r *http.Request) {
	mu.Lock()
	byPath[r.Host+r.URL.Path]++
	mu.Unlock()
}

func charged(key string) {
	mu.Lock()
	perKey[key]++
	mu.Unlock()
}

func wait(token string) {
	if m := latencyRE.FindStringSubmatch(token); m != nil {
		ms, _ := strconv.Atoi(m[1])
		time.Sleep(time.Duration(ms) * time.Millisecond)
	}
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func id(prefix string) string { return fmt.Sprintf("%s_mock_%d", prefix, seq.Add(1)) }

func routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /v1/payment_intents", func(w http.ResponseWriter, r *http.Request) {
		hit(r)
		wait(r.FormValue("payment_method"))
		charged(r.FormValue("description"))
		amount, _ := strconv.ParseInt(r.FormValue("amount"), 10, 64)
		send(w, 200, map[string]any{"id": id("pi"), "object": "payment_intent",
			"status": "succeeded", "amount": amount, "currency": r.FormValue("currency")})
	})

	mux.HandleFunc("POST /transfer/authorization/create", func(w http.ResponseWriter, r *http.Request) {
		hit(r)
		var b struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		wait(b.AccessToken)
		send(w, 200, map[string]any{"request_id": id("req"), "authorization": map[string]any{
			"id": id("auth"), "created": time.Now().UTC().Format(time.RFC3339), "decision": "approved"}})
	})

	mux.HandleFunc("POST /transfer/create", func(w http.ResponseWriter, r *http.Request) {
		hit(r)
		var b struct {
			AccessToken string `json:"access_token"`
			Description string `json:"description"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		wait(b.AccessToken)
		charged(b.Description)
		send(w, 200, map[string]any{"request_id": id("req"), "transfer": map[string]any{
			"id": id("tr"), "created": time.Now().UTC().Format(time.RFC3339), "status": "pending"}})
	})

	mux.HandleFunc("GET /__mock/stats", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		total, dupKeys, extra, most := 0, 0, 0, 0
		for _, n := range perKey {
			total += n
			most = max(most, n)
			if n > 1 {
				dupKeys++
				extra += n - 1
			}
		}
		send(w, 200, map[string]any{"processor_charges": total, "unique_keys": len(perKey),
			"keys_charged_more_than_once": dupKeys, "extra_charges": extra,
			"max_charges_for_one_key": most, "requests_by_host_path": byPath})
	})

	// Anything unmocked is counted and fails loudly.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		hit(r)
		log.Printf("UNMOCKED %s %s%s", r.Method, r.Host, r.URL.Path)
		send(w, 404, map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": "not mocked"}})
	})
	return mux
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

func serverCert(caPath string) tls.Certificate {
	now := time.Now()
	caKey := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ledger loadtest mock CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER := must(x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey))
	if err := os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		log.Fatal(err)
	}
	key := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "ledger loadtest mock"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		DNSNames:    []string{"api.stripe.com", "sandbox.plaid.com", "production.plaid.com"},
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der := must(x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey))
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func main() {
	caPath := flag.String("ca", "/mock-ca/ca.pem", "where to write the CA certificate")
	httpsAddr := flag.String("https", ":443", "TLS address (Stripe/Plaid)")
	httpAddr := flag.String("http", ":8081", "plain address (stats)")
	check := flag.Bool("healthcheck", false, "probe a running mock and exit")
	flag.Parse()

	if *check {
		resp, err := http.Get("http://localhost:8081/__mock/stats")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		return
	}

	h := routes()
	srv := &http.Server{Addr: *httpsAddr, Handler: h,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{serverCert(*caPath)}}}
	go func() { log.Fatal(srv.ListenAndServeTLS("", "")) }()
	log.Fatal(http.ListenAndServe(*httpAddr, h))
}
