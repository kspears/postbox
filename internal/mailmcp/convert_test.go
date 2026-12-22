package mailmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
		"page":   func() { maxPageOutput = 100 },
	} {
		t.Run(name, func(t *testing.T) {
			timeout, heap, output, page := convertTimeout, childMaxHeap, maxHelperOutput, maxPageOutput
			t.Cleanup(func() { convertTimeout, childMaxHeap, maxHelperOutput, maxPageOutput = timeout, heap, output, page })
			set()
			start := time.Now()
			j := job{Source: body, HTML: true}
			if name == "page" {
				j.Chars = bodyLimit
			}
			res, err := convert(t.Context(), "a@example.test", j)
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
	s := slots{size: maxConversions}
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
	start := time.Now()
	if err := h.readBodies(t.Context(), &session{mailbox: "a@example.test", password: goodPW}, msgs, out, readArgs{Folder: "INBOX", ID: 7}); err != nil {
		t.Fatal(err)
	}
	// Two helpers run their 200 ms; the third gets the 100 ms left of the total, and the body
	// it was converting is omitted with those after it, not marked as failed.
	if d := time.Since(start); d > 2*maxConversionTime {
		t.Errorf("the read took %v against a total of %v", d, maxConversionTime)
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
	if want := "[omitted omitted omitted omitted failed failed]"; fmt.Sprint(got) != want || len(started()) != 3 {
		t.Errorf("got %v with %d helpers, want %s with 3", got, len(started()), want)
	}
}

// The lines that stand for a body that could not be read or converted go through the same
// offset and character total as a body: a read past the line gives nothing, and the line
// never passes what is left of the total.
func TestBodyLinesCut(t *testing.T) {
	h := &Handler{}
	s := &session{mailbox: "a@example.test", password: goodPW}
	msgs := []pbmail.Message{{Folder: "INBOX", UID: 7, Unreadable: true}}
	out := make([]messageOut, 1)
	if err := h.readBodies(t.Context(), s, msgs, out, readArgs{Folder: "INBOX", UID: 7, Offset: 1000}); err != nil {
		t.Fatal(err)
	}
	if out[0].Body != "" || !out[0].BodyCut {
		t.Errorf("past the line: %q, cut %v", out[0].Body, out[0].BodyCut)
	}
	many := make([]pbmail.Message, totalLimit/len(msgUnreadable)+10)
	for i := range many {
		many[i] = pbmail.Message{Folder: "INBOX", UID: imap.UID(7 + i), Unreadable: true}
	}
	out = make([]messageOut, len(many))
	if err := h.readBodies(t.Context(), s, many, out, readArgs{Folder: "INBOX", ID: 7}); err != nil {
		t.Fatal(err)
	}
	sum, truncated := 0, 0
	for _, o := range out {
		sum += len([]rune(o.Body))
		if o.Truncated {
			truncated++
		}
	}
	if sum > totalLimit || truncated != 1 {
		t.Errorf("%d characters in all, %d truncated", sum, truncated)
	}
}

// runHelperMeasured runs the helper on j as convert does, with convert's limits, and reports
// its result, whether it gave one, how long it ran and its peak resident memory in bytes.
func runHelperMeasured(t *testing.T, j job) (r result, ok bool, took time.Duration, peak int64) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	j.MaxHeap = childMaxHeap
	in, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), convertTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, helperArgs...)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(in)
	start := time.Now()
	out, err := cmd.Output()
	took = time.Since(start)
	if cmd.ProcessState != nil {
		peak = cmd.ProcessState.SysUsage().(*syscall.Rusage).Maxrss
		if runtime.GOOS != "darwin" { // Linux reports kilobytes, Darwin bytes
			peak <<= 10
		}
	}
	ok = err == nil && json.Unmarshal(out, &r) == nil
	return r, ok, took, peak
}

// origin/main's hidden-attribute rewrite builds the whole tree before compose's work budget:
// on this 162 KB body it allocated about 2.3 GB in the server. It now runs only in the helper,
// whose memory limit stops it: the conversion fails well inside its time limit, and the
// helper's peak resident memory stays near its 64 MiB limit (the race detector's own memory,
// about three times as much again, aside).
func TestHiddenRewriteBoundedInHelper(t *testing.T) {
	var b strings.Builder
	b.WriteString("<p hidden>")
	for i := range 400 {
		fmt.Fprintf(&b, "<font color=%d>", i)
	}
	b.WriteString(strings.Repeat("</p><p>x", 20_000))
	j := job{Source: b.String(), HTML: true, Redact: true, Cut: true}
	r, ok, took, peak := runHelperMeasured(t, j)
	t.Logf("%d KB: gave a result %v, %v, peak %d MiB", b.Len()>>10, ok, took, peak>>20)
	if ok {
		t.Errorf("converted: %.80q", r.Text)
	}
	if took > convertTimeout/2 || peak > 2*int64(childMaxHeap)*slow {
		t.Errorf("took %v, peak %d MiB", took, peak>>20)
	}
	if res, err := convert(t.Context(), "a@example.test", j); err != nil || !res.Failed {
		t.Errorf("convert: %+v, %v", res, err)
	}
}

// A crafted body that main's hidden-attribute parse cannot finish in time, here attributes
// merged into body 256 KiB long with the word hidden in it, ends at the helper's time limit as a
// failed conversion: the accepted cost of reading hidden text with main's code (spec, known
// limits). It takes the full limit, so -short skips it.
func TestHiddenRewriteTimeLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("takes convertTimeout")
	}
	src := `<div style="overflow:hidden">` + readPathShapes["attributes merged into body"].make(256<<10) + `</div>`
	start := time.Now()
	res, err := convert(t.Context(), "a@example.test", job{Source: src, HTML: true, Strip: true, Redact: true})
	took := time.Since(start)
	t.Logf("%d KB: failed %v in %v", len(src)>>10, res.Failed, took)
	if err != nil || !res.Failed || took > convertTimeout+2*time.Second {
		t.Errorf("got %d bytes, failed %v, %v, in %v", len(res.Text), res.Failed, err, took)
	}
}

// A body nested deeper than the parser allows cannot have its hidden attributes rewritten.
// origin/main then reads it as sent, so text under a hidden attribute shows whenever the
// sanitiser drops the deep tags. Before this was a failure, this branch showed it in one more
// case, where its work budget cut the body before the deep tags and origin/main showed nothing.
// The conversion fails instead, in the helper and so for a read and a reply's quote alike.
func TestHiddenRewriteFailsClosed(t *testing.T) {
	deep := map[string]string{
		"tags the sanitiser drops": `<p>Visible</p><p hidden>SECRET hidden attr</p>` + strings.Repeat("<x>", 600) + `<p>tail</p>`,
		"cut by the work budget":   `<p hidden>SECRET hidden words</p><p>visible</p>` + strings.Repeat("<br>", 50_001) + strings.Repeat("<div>", 600) + "end",
	}
	for name, src := range deep {
		j := job{Source: src, HTML: true, Redact: true}
		if r := j.run(); !r.Failed || r.Text != "" {
			t.Errorf("%s: run gave %.60q, failed %v", name, r.Text, r.Failed)
		}
		if r, err := convert(t.Context(), "a@example.test", j); err != nil || !r.Failed || r.Text != "" {
			t.Errorf("%s: convert gave %.60q, failed %v, %v", name, r.Text, r.Failed, err)
		}
	}
	// The same bodies read as before when they are not too deep, or do not say hidden at all.
	for src, want := range map[string]string{
		`<p>Visible</p><p hidden>SECRET</p>` + strings.Repeat("<x>", 100) + `<p>tail</p>`: "Visible\ntail",
		`<p>Visible</p>` + strings.Repeat("<x>", 600) + `<p>tail</p>`:                     "Visible\ntail",
	} {
		r, err := convert(t.Context(), "a@example.test", job{Source: src, HTML: true, Redact: true})
		if err != nil || r.Failed || r.Text != want {
			t.Errorf("%.40q: got %q, failed %v, %v; want %q", src, r.Text, r.Failed, err, want)
		}
	}
}

// craftedBody is a body just under maxSourceBytes whose redacted text is just under 8 MiB: a
// long link of digit groups, each of which redaction marks, written once per paragraph.
func craftedBody() string {
	b := `<html><body><p><a href="https://e.com/` + strings.Repeat("1aaaaaa/", 400) + `">q` +
		strings.Repeat("<p>q", 12000) + "</body></html>"
	return b + strings.Repeat(" ", maxSourceBytes-10-len(b))
}

// readAlloc is the bytes the server allocates reading one message holding body with uid.
func readAlloc(t *testing.T, body string) uint64 {
	t.Helper()
	h := bodyHandler(t, body)
	msgs, out := bodies(1)
	s := &session{mailbox: "a@example.test", password: goodPW}
	in := readArgs{Folder: "INBOX", UID: 7}
	if err := h.readBodies(t.Context(), s, msgs, out, in); err != nil { // warm the pool
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := h.readBodies(t.Context(), s, msgs, out, in); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if out[0].Body == "" || out[0].Body == msgConvertFailed {
		t.Fatalf("no text: %q", out[0].Body)
	}
	return after.TotalAlloc - before.TotalAlloc
}

// The server holds no more of a body's text than the page it returns: reading the crafted body,
// whose text is just under 8 MiB, allocates at most 256 KiB more than reading a body of the
// same size whose text is one word. On origin/main it allocated about 70 MiB more.
func TestReadHoldsOnlyThePage(t *testing.T) {
	if slow > 1 {
		t.Skip("the race detector's helper cannot convert this body in time, and its allocations are not the server's")
	}
	crafted := craftedBody()
	plain := "<p>q" + strings.Repeat(" ", len(crafted)-4)
	extra := int64(readAlloc(t, crafted)) - int64(readAlloc(t, plain))
	t.Logf("the crafted body cost %d KiB more", extra>>10)
	if extra > 256<<10 {
		t.Errorf("the crafted body cost %d KiB more than a plain one of its size", extra>>10)
	}
}

// A page the helper returns is the page origin/main's server cut from the whole text: the
// same characters, truncated and body_cut, at every offset, for plain and HTML bodies, cut or
// complex ones, with and without the quote taken out.
func TestHelperPageLikeWhole(t *testing.T) {
	bodies := []job{
		{Source: "Hello, code 123456 for sign-in.\r\n\r\n> old reply", Strip: true, Redact: true},
		{Source: "<p>Café 4539 1488 0343 6467</p><blockquote>quoted</blockquote>", HTML: true, Strip: true, Redact: true},
		{Source: "<p>" + strings.Repeat("word ", 300) + "</p>", HTML: true, Redact: true, Cut: true, End: msgBodyCut},
		{Source: "bad \xff\xfe bytes ünï", Redact: true, End: msgBodyDamaged},
		{Source: outOfScope("div", 64<<10), HTML: true, Redact: true},
		{Source: "", Redact: true, End: msgBodyCut},
	}
	for i, j := range bodies {
		whole := j
		whole.End = ""
		w, err := convert(t.Context(), "a@example.test", whole)
		if err != nil || w.Failed {
			t.Fatalf("%d: %+v, %v", i, w, err)
		}
		end := j.End
		if w.Cut {
			end = msgBodyComplex
		}
		text, bodyCut := w.Text, end != ""
		if bodyCut {
			if text != "" {
				end = "\n" + end
			}
			text += end
		}
		n := len([]rune(text))
		for _, at := range []struct{ offset, chars int }{{0, 4000}, {0, 7}, {5, 10}, {n - 3, 10}, {n, 10}, {n + 5, 10}, {-2, 10}} {
			r := []rune(text)
			off := min(max(at.offset, 0), len(r))
			want, wantMore := string(r[off:]), false
			if len(r)-off > at.chars {
				want, wantMore = string(r[off:off+at.chars]), true
			}
			p := j
			p.Offset, p.Chars = at.offset, at.chars
			got, err := convert(t.Context(), "a@example.test", p)
			if err != nil || got.Failed || got.Text != want || got.Truncated != wantMore || got.BodyCut != bodyCut || got.Quote != w.Quote {
				t.Errorf("%d at %d+%d: got %q %v %v, want %q %v %v", i, at.offset, at.chars, got.Text, got.Truncated, got.BodyCut, want, wantMore, bodyCut)
			}
		}
	}
}

// A conversation read waits for a place among the loads, gives up when its request ends, and
// leaves none held once it has answered, here with "nothing with that id".
func TestConversationLoadSlot(t *testing.T) {
	h := bodyHandler(t, "<p>Hello</p>")
	s := &session{mailbox: "a@example.test", password: goodPW}
	in := readArgs{Folder: "INBOX", ID: 7}
	var held []func()
	for i := range maxLoads {
		done, err := loads.acquire(t.Context(), fmt.Sprintf("other%d@example.test", i))
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, done)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := h.readConversation(ctx, s, in); err == nil {
		t.Error("a read went on with every place held")
	}
	for _, done := range held {
		done()
	}
	if _, err := h.readConversation(t.Context(), s, in); err == nil || !strings.Contains(err.Error(), "Nothing with that id") {
		t.Errorf("got %v", err)
	}
	if n := len(loads.all); n != 0 {
		t.Errorf("%d places held after the read", n)
	}
}
