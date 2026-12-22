package mailmcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"time"
)

// Turning a body into text runs in a short-lived child process: the server's own binary,
// started with ConvertArg, reading a job on stdin and writing its result on stdout. compose's
// work budget bounds what anyone has found a body can make the conversion do; the child bounds
// what nobody has found yet, so that one email can cost its own text and nothing more.
//
//   - It is killed after convertTimeout, or when the request it serves ends.
//   - It keeps the memory its runtime holds (heap and stacks) under childMaxHeap: a garbage
//     collector target of half that, and a watchdog that exits past it. It asks the kernel to
//     pick it first should the container run out of memory anyway.
//   - The parent reads at most maxHelperOutput bytes of its answer, or maxPageOutput for a
//     read's page: a read asks for the page it returns (Chars from Offset), so the server never
//     holds a whole body's text, which redaction can make several times the body.
//   - It has an empty environment, and uses no network and no file.
//
// childMaxHeap is sized from the body compose's work budget lets cost the most, 400 open fonts
// before 20,000 paragraphs, which needs 64 MiB and no more: the helper is for what the budget
// misses, not a second, tighter budget. The hidden-attribute rewrite (unhideAttribute) parses
// the whole body before the budget applies, so a crafted body with the word hidden can pass
// the limit there; it then fails, as the spec's known limits record. Two such children and the
// server at its worst fit the container's 256 MiB (docs/specs/mail-mcp.md).
var (
	convertTimeout  = 10 * time.Second
	childMaxHeap    = 64 << 20
	maxHelperOutput = 8 << 20
	// maxPageOutput is far above a page's answer: bodyLimit characters, each at most 6 bytes
	// written as JSON.
	maxPageOutput = 64 << 10
)

// ConvertArg is the argument that starts the binary as the conversion helper. It is internal:
// only the server starts it.
const ConvertArg = "--postbox-internal-convert"

// helperArgs are the arguments a helper is started with.
var helperArgs = []string{ConvertArg}

// maxConversions is how many bodies are turned into text at once across the process, one of
// them at most for any one mailbox, so a mailbox reading many large bodies leaves the other
// slot to everyone else.
const maxConversions = 2

// job is one body to turn into text, and the limit the child holds its heap under.
type job struct {
	Source string `json:"source"`
	HTML   bool   `json:"html"`
	Strip  bool   `json:"strip,omitempty"`  // take out the earlier messages it quotes
	Redact bool   `json:"redact,omitempty"` // redact the text
	// Cut says Source is the start of a longer body, so its text is redacted as redactCutBody
	// does.
	Cut bool `json:"cut,omitempty"`
	// Chars, when more than 0, asks for a page: at most Chars characters of the text from
	// character Offset on, after End is added to it. End is the line that ends a body not read
	// whole (bodyEnd), or "".
	Chars   int    `json:"chars,omitempty"`
	Offset  int    `json:"offset,omitempty"`
	End     string `json:"end,omitempty"`
	MaxHeap int    `json:"max_heap"`
	// Limit is the most time the helper is given, at most convertTimeout; 0 is convertTimeout.
	Limit time.Duration `json:"-"`
}

// result is a job's text, or the page of it asked for. Cut: the body was too complex to convert
// whole (bodyText); Quote: quoted text was taken out; Truncated: more text follows the page;
// BodyCut: the text ends in a line saying it is not the whole body. Failed: the conversion did
// not finish, by time, memory, a crash, an answer that is not one or hidden attributes that
// could not be rewritten (bodyText), and Text is empty.
type result struct {
	Text      string `json:"text"`
	Cut       bool   `json:"cut,omitempty"`
	Quote     bool   `json:"quote,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	BodyCut   bool   `json:"body_cut,omitempty"`
	Failed    bool   `json:"-"`
	// Took is how long the helper ran.
	Took time.Duration `json:"-"`
	// Stopped: the helper was stopped at a Limit shorter than convertTimeout, so the body was
	// left out, not found too costly.
	Stopped bool `json:"-"`
}

func (j job) run() result {
	var r result
	var was string
	var ok bool
	if r.Text, r.Cut, was, ok = bodyText(j.Source, j.HTML); !ok {
		return result{Failed: true}
	}
	if j.Strip {
		r.Text, r.Quote = stripQuoted(r.Text)
		was, _ = stripQuoted(was)
	}
	switch {
	case !j.Redact:
	case j.Cut || r.Cut:
		r.Text = redactCutBody(r.Text)
	default:
		r.Text = redact(r.Text)
		if was != "" {
			r.Text = keepMasks(r.Text, was)
		}
	}
	if j.Chars > 0 {
		r.page(j)
	}
	return r
}

// page cuts r's text to the page j asks for, once the line that ends a body not read whole is
// added. A conversion cut comes first in the text, so it is the one named.
func (r *result) page(j job) {
	end := j.End
	if r.Cut {
		end = msgBodyComplex
	}
	if end != "" {
		if r.Text != "" {
			end = "\n" + end
		}
		r.Text, r.BodyCut = r.Text+end, true
	}
	r.Text, r.Truncated = cut(r.Text, j.Offset, j.Chars)
}

var conversions = slots{size: maxConversions}

// convert turns j into text in a helper once mailbox has no conversion running and fewer than
// maxConversions are. It waits as long as ctx allows; ctx ending stops the helper too. Only
// ctx's end is an error: a helper that fails gives a result marked Failed.
func convert(ctx context.Context, mailbox string, j job) (result, error) {
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	done, err := conversions.acquire(ctx, mailbox)
	if err != nil {
		return result{}, err
	}
	defer done()
	j.MaxHeap = childMaxHeap
	start := time.Now()
	limit := convertTimeout
	if j.Limit > 0 {
		limit = min(limit, j.Limit)
	}
	helper, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r, ok := runHelper(helper, j)
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	if !ok {
		r = result{Failed: true, Stopped: limit < convertTimeout && helper.Err() != nil}
	}
	r.Took = time.Since(start)
	return r, nil
}

func runHelper(ctx context.Context, j job) (result, bool) {
	exe, err := os.Executable()
	if err != nil {
		return result{}, false
	}
	// Without HTML escaping, a body's < and > are a byte each, not six.
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(j); err != nil {
		return result{}, false
	}
	cmd := exec.CommandContext(ctx, exe, helperArgs...)
	cmd.Env = []string{}
	cmd.Stdin = &in
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return result{}, false
	}
	if err := cmd.Start(); err != nil {
		return result{}, false
	}
	limit := maxHelperOutput
	if j.Chars > 0 {
		limit = maxPageOutput
	}
	answer, readErr := io.ReadAll(io.LimitReader(out, int64(limit)+1))
	if len(answer) > limit {
		cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil || readErr != nil || len(answer) > limit {
		return result{}, false
	}
	var r result
	if err := json.Unmarshal(answer, &r); err != nil {
		return result{}, false
	}
	return r, true
}

// RunConverter is the helper: it reads one job on stdin, writes its result on stdout and
// returns the exit status.
func RunConverter() int {
	// Raising its own score needs no privilege; where there is no such file, nothing to do.
	os.WriteFile("/proc/self/oom_score_adj", []byte("1000"), 0)
	var j job
	if err := json.NewDecoder(io.LimitReader(os.Stdin, 8*maxSourceBytes)).Decode(&j); err != nil || j.MaxHeap <= 0 {
		return 2
	}
	debug.SetMemoryLimit(int64(j.MaxHeap / 2))
	go watchHeap(uint64(j.MaxHeap))
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	r := j.run()
	if r.Failed {
		return 2
	}
	if err := enc.Encode(r); err != nil {
		return 2
	}
	return 0
}

// watchHeap exits the process when the memory its runtime holds from the system, heap and
// stacks alike, passes limit.
func watchHeap(limit uint64) {
	sample := []metrics.Sample{
		{Name: "/memory/classes/total:bytes"},
		{Name: "/memory/classes/heap/released:bytes"},
	}
	for {
		metrics.Read(sample)
		if sample[0].Value.Uint64()-sample[1].Value.Uint64() > limit {
			os.Exit(3)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// slots holds the calls doing one costly thing: at most size at once, one per mailbox.
type slots struct {
	size      int
	all       chan struct{}
	mu        sync.Mutex
	mailboxes map[string]*mailboxSlot
}

// mailboxSlot is one mailbox's slot, and the calls holding or waiting for it.
type mailboxSlot struct {
	held  chan struct{}
	users int
}

// acquire waits for a slot for mailbox, as long as ctx allows, and returns its release.
func (s *slots) acquire(ctx context.Context, mailbox string) (func(), error) {
	s.mu.Lock()
	if s.mailboxes == nil {
		s.mailboxes = map[string]*mailboxSlot{}
		s.all = make(chan struct{}, s.size)
	}
	m := s.mailboxes[mailbox]
	if m == nil {
		m = &mailboxSlot{held: make(chan struct{}, 1)}
		s.mailboxes[mailbox] = m
	}
	m.users++
	s.mu.Unlock()
	leave := func() {
		s.mu.Lock()
		if m.users--; m.users == 0 {
			delete(s.mailboxes, mailbox)
		}
		s.mu.Unlock()
	}
	select {
	case m.held <- struct{}{}:
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
	select {
	case s.all <- struct{}{}:
	case <-ctx.Done():
		<-m.held
		leave()
		return nil, ctx.Err()
	}
	return func() {
		<-s.all
		<-m.held
		leave()
	}, nil
}
