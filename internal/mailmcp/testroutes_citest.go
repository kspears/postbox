//go:build citest

package mailmcp

import (
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/netip"
	"os"
	"time"
)

// testRoute serves the endpoint the stack tests need and a release must never have. Only a
// binary built with `-tags citest` contains this file. POST /test/clock {"seconds": n} moves
// the server's clock forward, for the daily limit's reset at 00:00 UTC.
func testRoute(h *Handler, w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != "/test/clock" || r.Method != http.MethodPost {
		return false
	}
	var req struct {
		Seconds int64 `json:"seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Seconds <= 0 {
		http.Error(w, "give seconds above 0", http.StatusBadRequest)
		return true
	}
	h.clock.Advance(time.Duration(req.Seconds) * time.Second)
	w.WriteHeader(http.StatusNoContent)
	return true
}

// testUnsubscriber lets unsubscribe requests reach the test listener: it trusts the test
// stack's authority and allows private addresses, though never loopback or unspecified ones.
func testUnsubscriber(u *unsubscriber, cfg Config) {
	if pem, err := os.ReadFile(cfg.CAFile); err == nil {
		roots := x509.NewCertPool()
		roots.AppendCertsFromPEM(pem)
		u.tls.RootCAs = roots
	}
	u.allow = func(a netip.Addr) bool { return !a.IsLoopback() && !a.IsUnspecified() && !a.IsMulticast() }
}
