//go:build citest

package mailmcp

import (
	"encoding/json"
	"net/http"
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
