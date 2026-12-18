package mailmcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	pbmail "github.com/kspears/postbox/internal/mail"
)

// The test binary is the server's binary here: started with ConvertArg, it is the helper.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == ConvertArg {
		os.Exit(RunConverter())
	}
	// A helper that hangs: it notes its process id in the directory named and waits.
	if len(os.Args) == 4 && os.Args[1] == ConvertArg && os.Args[2] == "hang" {
		os.WriteFile(filepath.Join(os.Args[3], strconv.Itoa(os.Getpid())), nil, 0o600)
		time.Sleep(time.Hour)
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

// hangHelpers makes every helper the test starts hang, and returns the process ids of those
// started so far.
func hangHelpers(t *testing.T) func() []int {
	t.Helper()
	dir := t.TempDir()
	old := helperArgs
	helperArgs = []string{ConvertArg, "hang", dir}
	t.Cleanup(func() { helperArgs = old })
	return func() []int {
		entries, _ := os.ReadDir(dir)
		var pids []int
		for _, e := range entries {
			if pid, err := strconv.Atoi(e.Name()); err == nil {
				pids = append(pids, pid)
			}
		}
		return pids
	}
}

// eventually reports whether ok becomes true within d.
func eventually(d time.Duration, ok func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// A caller that goes away ends its read: the helper converting its body is stopped, and its
// place among the requests in flight and the conversions is free again, within a second.
func TestRequestEndStopsConversion(t *testing.T) {
	started := hangHelpers(t)
	h := bodyHandler(t, "<p>Hello</p>")
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read_conversation","arguments":{"folder":"INBOX","uid":7}}}`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/mcp/a@example.test", strings.NewReader(call))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+goodPW)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	if !eventually(5*time.Second, func() bool { return len(started()) == 1 }) {
		t.Fatal("no helper started")
	}
	pid := started()[0]
	cancel()
	idle := func() bool {
		h.inFlight.mu.Lock()
		defer h.inFlight.mu.Unlock()
		return !alive(pid) && h.inFlight.n["a@example.test"] == 0 && len(conversions.all) == 0
	}
	if !eventually(1500*time.Millisecond, idle) {
		t.Errorf("after the caller left: helper alive %v, in flight %v, conversions %d", alive(pid), h.inFlight.n, len(conversions.all))
	}
}

// bodies is n messages, newest last, each with an HTML body.
func bodies(n int) ([]pbmail.Message, []messageOut) {
	msgs := make([]pbmail.Message, n)
	for i := range msgs {
		msgs[i] = pbmail.Message{Folder: "INBOX", UID: imap.UID(7 + i), HasBody: true}
	}
	return msgs, make([]messageOut, n)
}

// A read whose context ends starts no more helpers for the rest of the conversation.
func TestReadEndStartsNoMoreHelpers(t *testing.T) {
	started := hangHelpers(t)
	h := bodyHandler(t, "<p>Hello</p>")
	msgs, out := bodies(4)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		eventually(5*time.Second, func() bool { return len(started()) == 1 })
		cancel()
	}()
	err := h.readBodies(ctx, &session{mailbox: "a@example.test", password: goodPW}, msgs, out, readArgs{Folder: "INBOX", ID: 7})
	if err == nil {
		t.Error("the read went on after its context ended")
	}
	time.Sleep(200 * time.Millisecond)
	if n := len(started()); n != 1 {
		t.Errorf("%d helpers started", n)
	}
}

// One read spends at most maxConversionTime in helpers; the bodies left are omitted, to be
// read one at a time, as past the character total.
func TestConversionTimeTotal(t *testing.T) {
	started := hangHelpers(t)
	timeout, total := convertTimeout, maxConversionTime
	t.Cleanup(func() { convertTimeout, maxConversionTime = timeout, total })
	convertTimeout, maxConversionTime = 200*time.Millisecond, 500*time.Millisecond
	h := bodyHandler(t, "<p>Hello</p>")
	msgs, out := bodies(6)
	if err := h.readBodies(t.Context(), &session{mailbox: "a@example.test", password: goodPW}, msgs, out, readArgs{Folder: "INBOX", ID: 7}); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range out {
		switch {
		case o.BodyOmitted:
			got = append(got, "omitted")
		case o.Body == msgConvertFailed:
			got = append(got, "failed")
		default:
			got = append(got, fmt.Sprintf("%q", o.Body))
		}
	}
	if want := "[omitted omitted omitted failed failed failed]"; fmt.Sprint(got) != want || len(started()) != 3 {
		t.Errorf("got %v with %d helpers, want %s with 3", got, len(started()), want)
	}
}
