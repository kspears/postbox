//go:build !citest

package mailmcp

import "net/http"

// testRoute adds nothing to a release build. See testroutes_citest.go.
func testRoute(*Handler, http.ResponseWriter, *http.Request) bool { return false }
