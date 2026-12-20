package mailmcp

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
)

// joinQuotedBefore is joinQuoted as it was, joining by concatenation and recounting the quotes
// of the whole joined field each time: the same output in time that grew with its square.
func joinQuotedBefore(fields []string) []string {
	var out []string
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		for strings.Count(f, `"`)%2 == 1 && i+1 < len(fields) {
			i++
			f += " " + fields[i]
		}
		out = append(out, f)
	}
	return out
}

func TestJoinQuotedSameOutput(t *testing.T) {
	pieces := []string{`"`, `a`, `b="c d"`, `""`, `x"`, `"y`, `\"`, `=`, `;`}
	r := rand.New(rand.NewPCG(31, 37))
	for range 50_000 {
		fields := make([]string, r.IntN(8))
		for i := range fields {
			var b strings.Builder
			for range 1 + r.IntN(3) {
				b.WriteString(pieces[r.IntN(len(pieces))])
			}
			fields[i] = b.String()
		}
		if got, want := joinQuoted(fields), joinQuotedBefore(fields); !slices.Equal(got, want) {
			t.Fatalf("%q: %q, want %q", fields, got, want)
		}
	}
}

// An Authentication-Results header whose quoted string opens and never closes, over many
// fields, is read in time linear in its length: four times the header takes at most about four
// times as long. The joining took 24.6 s for a 100-message read of such headers.
func TestAuthResultsLinear(t *testing.T) {
	header := func(n int) string {
		return `mx.example; dkim=pass header.d="example.test ` + strings.Repeat("w ", n/2)
	}
	took := func(v string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			parseAuthResults(v)
			best = min(best, time.Since(start))
		}
		return best
	}
	small, large := took(header(64<<10)), took(header(256<<10))
	t.Logf("64 KiB %v, 256 KiB %v", small, large)
	if large > 8*small+20*time.Millisecond {
		t.Errorf("256 KiB took %v against %v for 64 KiB", large, small)
	}
}
