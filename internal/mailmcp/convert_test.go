package mailmcp

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary is the server's binary here: started with ConvertArg, it is the helper.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ConvertArg {
		os.Exit(RunConverter())
	}
	os.Exit(m.Run())
}

// A body is turned into text in a child process, as in the server, redacted and with its
// quote taken out when asked.
func TestConvertInHelper(t *testing.T) {
	res, err := convert(t.Context(), "a@example.test", job{
		Source: "<p>Hi, code 123456 for sign-in</p><blockquote>old</blockquote>", HTML: true, Strip: true, Redact: true,
	})
	if err != nil || res.Failed || res.Text != "Hi, code [code] for sign-in\n> [quoted text omitted]" || !res.Quote {
		t.Errorf("got %+v, %v", res, err)
	}
	res, err = convert(t.Context(), "a@example.test", job{Source: "  plain\r\ntext  "})
	if err != nil || res.Failed || res.Text != "plain\r\ntext" {
		t.Errorf("plain: %+v, %v", res, err)
	}
}

// A conversion that takes too long, uses too much memory or writes too much is stopped and
// reported as failed, never passed off as text; one whose caller has gone is not started.
func TestConvertFailures(t *testing.T) {
	body := strings.Repeat("<div>x</div>", 40_000)
	for name, set := range map[string]func(){
		"time":   func() { convertTimeout = time.Millisecond },
		"memory": func() { childMaxHeap = 1 << 20 },
		"output": func() { maxHelperOutput = 100 },
	} {
		t.Run(name, func(t *testing.T) {
			timeout, heap, output := convertTimeout, childMaxHeap, maxHelperOutput
			t.Cleanup(func() { convertTimeout, childMaxHeap, maxHelperOutput = timeout, heap, output })
			set()
			start := time.Now()
			res, err := convert(t.Context(), "a@example.test", job{Source: body, HTML: true})
			if err != nil || !res.Failed || res.Text != "" {
				t.Errorf("got %d bytes, failed %v, %v", len(res.Text), res.Failed, err)
			}
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := convert(ctx, "a@example.test", job{Source: body, HTML: true}); err == nil {
		t.Error("a conversion ran for a caller that had gone")
	}
}

// At most maxConversions run at once, at most one of them for any mailbox, and a call
// waiting for its turn gives up when its context ends.
func TestConversionSlots(t *testing.T) {
	var s slots
	var mu sync.Mutex
	running, most := map[string]int{}, 0
	total := 0
	release := make(chan struct{})
	var wg sync.WaitGroup
	for _, mailbox := range []string{"a", "a", "a", "b", "b", "c"} {
		wg.Go(func() {
			done, err := s.acquire(t.Context(), mailbox)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			running[mailbox]++
			total++
			most = max(most, total)
			if running[mailbox] > 1 {
				t.Errorf("%s holds two slots", mailbox)
			}
			mu.Unlock()
			<-release
			mu.Lock()
			running[mailbox]--
			total--
			mu.Unlock()
			done()
		})
	}
	time.Sleep(50 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if _, err := s.acquire(ctx, "d"); err == nil {
		t.Error("a waiting call did not give up with its context")
	}
	close(release)
	wg.Wait()
	if most != maxConversions {
		t.Errorf("%d ran at once, want %d", most, maxConversions)
	}
	if len(s.mailboxes) != 0 {
		t.Errorf("%d mailboxes left behind", len(s.mailboxes))
	}
}

// A body the helper cannot convert is a line saying so, marked cut, in the result.
func TestConvertFailureBody(t *testing.T) {
	timeout := convertTimeout
	t.Cleanup(func() { convertTimeout = timeout })
	convertTimeout = time.Millisecond
	if o := readOne(t, bodyHandler(t, "<p>Hello</p>"), 0); !o.BodyCut || o.Body != msgConvertFailed {
		t.Errorf("cut %v, body %q", o.BodyCut, o.Body)
	}
}
