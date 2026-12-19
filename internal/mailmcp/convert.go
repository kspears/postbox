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
	"strings"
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
//   - The parent reads at most maxHelperOutput bytes of its answer.
//   - It has an empty environment, and uses no network and no file.
//
// childMaxHeap is sized from the body compose's work budget lets cost the most, 400 open fonts
// before 20,000 paragraphs, which needs 64 MiB and no more: the helper is for what the budget
// misses, not a second, tighter budget. Two such children and the server at its worst fit the
// container's 256 MiB (docs/specs/mail-mcp.md).
var (
	convertTimeout  = 10 * time.Second
	childMaxHeap    = 64 << 20
	maxHelperOutput = 8 << 20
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
	// Cut says Source is the start of a longer body, so the end of its text is redacted as
	// redactCut does.
	Cut     bool `json:"cut,omitempty"`
	MaxHeap int  `json:"max_heap"`
	// Limit is the most time the helper is given, at most convertTimeout; 0 is convertTimeout.
	Limit time.Duration `json:"-"`
}

// result is a job's text. Cut: the body was too complex to convert whole (bodyText); Quote:
// quoted text was taken out. Failed: the conversion did not finish, by time, memory, a crash or
// an answer that is not one, and Text is empty.
type result struct {
	Text   string `json:"text"`
	Cut    bool   `json:"cut,omitempty"`
	Quote  bool   `json:"quote,omitempty"`
	Failed bool   `json:"-"`
	// Took is how long the helper ran.
	Took time.Duration `json:"-"`
	// Stopped: the helper was stopped at a Limit shorter than convertTimeout, so the body was
	// left out, not found too costly.
	Stopped bool `json:"-"`
}

func (j job) run() result {
	var r result
	r.Text, r.Cut = bodyText(j.Source, j.HTML)
	// Redacting first lets a quote's words count for the reply's numbers, and the cut's end,
	// trimmed by redactCut, falls in the quoted history when a quote longer than cutReach ends
	// the text; a shorter one leaves the trim in the reply.
	strip := stripQuoted
	if !j.Strip {
		strip = nil
	}
	if j.Redact {
		r.Text, r.Quote = redactStripped(r.Text, j.Cut || r.Cut, strip)
	} else if strip != nil {
		r.Text, r.Quote = strip(r.Text)
	}
	return r
}

// redactStripped redacts text, cut or not, then, given strip, takes its quotes out. Taking a
// quote out can bring a code word and a number together ("Your code:", a quoted line,
// "482913"), so the number rules run again over what is left, reading a [code] mark the first
// pass wrote as the number it hides, not as a code word. So the sender's own "[code]", which is
// one, can be told from a mark, it is written in a case the text does not hold while the rules
// run and put back after; the rules ignore case. A text holding all sixteen cases keeps every
// mark a code word on the second pass, which then only hides more.
func redactStripped(text string, cut bool, strip func(string) (string, bool)) (string, bool) {
	const mark = "[code]"
	again, alias := againRules, ""
	if strings.Contains(text, mark) {
		again, alias = mainRules, unusedCase(text, mark)
		if alias != "" {
			again, text = againRules, strings.ReplaceAll(text, mark, alias)
		}
	}
	text = redactCut(text, cut)
	quote := false
	if strip != nil {
		if text, quote = strip(text); quote {
			text = redactNumbers(redactNumbers(text, again), spaceRules)
		}
	}
	if alias != "" {
		text = strings.ReplaceAll(text, alias, mark)
	}
	return text, quote
}

// unusedCase returns w with its letters in a case s does not hold, other than w's own, or "".
func unusedCase(s, w string) string {
	var letters []int
	for i := range len(w) {
		if 'a' <= w[i] && w[i] <= 'z' {
			letters = append(letters, i)
		}
	}
	for n := 1; n < 1<<len(letters); n++ {
		b := []byte(w)
		for k, i := range letters {
			if n&(1<<k) != 0 {
				b[i] -= 'a' - 'A'
			}
		}
		if !strings.Contains(s, string(b)) {
			return string(b)
		}
	}
	return ""
}

var conversions slots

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
	in, err := json.Marshal(j)
	if err != nil {
		return result{}, false
	}
	cmd := exec.CommandContext(ctx, exe, helperArgs...)
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(in)
	cmd.WaitDelay = time.Second
	out, err := cmd.StdoutPipe()
	if err != nil {
		return result{}, false
	}
	if err := cmd.Start(); err != nil {
		return result{}, false
	}
	answer, readErr := io.ReadAll(io.LimitReader(out, int64(maxHelperOutput)+1))
	if len(answer) > maxHelperOutput {
		cmd.Process.Kill()
	}
	if err := cmd.Wait(); err != nil || readErr != nil || len(answer) > maxHelperOutput {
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
	if err := enc.Encode(j.run()); err != nil {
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

// slots holds the conversions running: at most maxConversions, one per mailbox.
type slots struct {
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
		s.all = make(chan struct{}, maxConversions)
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
