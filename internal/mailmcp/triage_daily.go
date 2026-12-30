package mailmcp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/kspears/postbox/internal/account"
	pbmail "github.com/kspears/postbox/internal/mail"
)

const (
	triageTick = time.Minute
	// triageTimeout bounds one mailbox's run.
	triageTimeout = 30 * time.Minute
	// passwordSettles is how long the mail server may take to know a password just made.
	passwordSettles = 2 * time.Second
	// offCheck is how often a run looks whether triage was switched off.
	offCheck = 15 * time.Second
)

// triageRetries are the waits before a run is made again that failed before it did anything. After
// the last, the failure is reported as the day's run.
var triageRetries = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour}

// Daily makes the daily runs of every mailbox whose triage an admin switched on, one at a time.
// mailctl keeps the switch, when each mailbox last ran and what it reported; Daily keeps only what
// it can lose, so a restart at worst repeats a run, which finds nothing new.
type Daily struct {
	Handler *Handler
	API     TriageAPI
	Judge   Judge
	At      TimeOfDay

	boxes   map[string]*dailyBox
	apiDown bool
	settle  time.Duration
}

// TriageAPI is mailctl's side of triage: account.TriageClient.
type TriageAPI interface {
	List(context.Context) ([]account.TriageMailbox, error)
	Password(ctx context.Context, address string) (string, error)
	Report(context.Context, account.TriageReport) error
	Instructions(ctx context.Context, address string) (account.StoredInstructions, error)
}

type dailyBox struct {
	password string
	ran      time.Time
	// failed counts the tries of the current run that did nothing, tried is when the last began and
	// retry is when the next is.
	failed       int
	tried, retry time.Time
	// copied is set once the instructions the mailbox held were offered to mailctl.
	copied bool
	// owed is set while the owner may still have to be told of a change made after owedSince, because
	// the last run could not reach the mailbox.
	owed      bool
	owedSince time.Time
	unsent    *account.TriageReport
}

// TimeOfDay is a time each day in a time zone.
type TimeOfDay struct {
	hour, minute int
	zone         *time.Location
}

// ParseTimeOfDay reads "HH:MM Zone", such as "06:00 America/Los_Angeles".
func ParseTimeOfDay(v string) (TimeOfDay, error) {
	clock, zone, _ := strings.Cut(v, " ")
	t, err := time.Parse("15:04", clock)
	if err != nil || zone == "" {
		return TimeOfDay{}, fmt.Errorf("%q is not a time and zone such as 06:00 America/Los_Angeles", v)
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return TimeOfDay{}, fmt.Errorf("%q: %w", v, err)
	}
	return TimeOfDay{t.Hour(), t.Minute(), loc}, nil
}

// last is the latest such time that is not after now.
func (t TimeOfDay) last(now time.Time) time.Time {
	now = now.In(t.zone)
	at := time.Date(now.Year(), now.Month(), now.Day(), t.hour, t.minute, 0, 0, t.zone)
	if at.After(now) {
		at = time.Date(now.Year(), now.Month(), now.Day()-1, t.hour, t.minute, 0, 0, t.zone)
	}
	return at
}

// Run checks for work each minute until ctx ends. A run in progress then stops between steps.
func (d *Daily) Run(ctx context.Context) {
	d.settle = passwordSettles
	t := time.NewTicker(triageTick)
	defer t.Stop()
	for {
		d.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Daily) tick(ctx context.Context) {
	list, err := d.API.List(ctx)
	if err != nil {
		if !d.apiDown && ctx.Err() == nil {
			log.Printf("triage: cannot ask which mailboxes to run, trying each minute: %v", err)
		}
		d.apiDown = true
		return
	}
	d.apiDown = false
	boxes := map[string]*dailyBox{} // a mailbox switched off is forgotten, its password with it
	for _, m := range list {
		b := d.boxes[m.Address]
		if b == nil {
			b = &dailyBox{}
		}
		boxes[m.Address] = b
	}
	d.boxes = boxes
	for _, m := range list {
		b := boxes[m.Address]
		if b.unsent != nil {
			d.report(ctx, b)
		}
		if !b.copied && ctx.Err() == nil {
			b.copied = true // tried once: a run does it too
			d.copyInstructions(ctx, m.Address, b)
		}
		if now := d.Handler.now(); ctx.Err() == nil && (!now.Before(b.retry) || m.Requested.After(b.tried)) && d.due(m, b, now) {
			d.run(ctx, m, b)
		}
	}
}

func (d *Daily) due(m account.TriageMailbox, b *dailyBox, now time.Time) bool {
	last := b.ran
	if m.LastRun.After(last) {
		last = m.LastRun
	}
	scheduled := d.At.last(now)
	return scheduled.After(m.Since) && scheduled.After(last) || m.Requested.After(last)
}

func (d *Daily) run(ctx context.Context, m account.TriageMailbox, b *dailyBox) {
	start := d.Handler.now()
	limited, cancel := context.WithTimeout(ctx, triageTimeout)
	defer cancel()
	res, err := d.triage(limited, m, b)
	if ctx.Err() != nil {
		return // cut short by a shutdown: with no report, it is made again after the start
	}
	if errors.Is(err, account.ErrTriageOff) {
		log.Printf("mailbox=%s triage: stopped, switched off: moved=%d kept=%d unsubscribed=%d", m.Address, res.Moved, res.Kept, res.Unsubscribed)
		return
	}
	outcome := "ok"
	if err != nil {
		outcome = err.Error()
	}
	if b.failed < len(triageRetries) && worthRetrying(res, err) {
		b.retry = d.Handler.now().Add(triageRetries[b.failed])
		b.failed++
		b.tried = start
		log.Printf("mailbox=%s triage: nothing done, trying again at %s: %s", m.Address, rfc3339(b.retry), plainLine(outcome))
		return
	}
	b.ran, b.failed, b.retry = start, 0, time.Time{}
	log.Printf("mailbox=%s triage: moved=%d kept=%d unsubscribed=%d unjudged=%d problem=%q: %s",
		m.Address, res.Moved, res.Kept, res.Unsubscribed, res.Unjudged, res.Problem, plainLine(outcome))
	d.tellOwner(ctx, m, b, start)
	b.unsent = &account.TriageReport{Address: m.Address, Time: b.ran, Moved: res.Moved, Kept: res.Kept, Problem: res.Problem}
	d.report(ctx, b)
}

// tellOwner files a notice when someone else changed the instructions since the last run that could.
func (d *Daily) tellOwner(ctx context.Context, m account.TriageMailbox, b *dailyBox, start time.Time) {
	if !b.owed {
		b.owed, b.owedSince = true, m.LastRun
	}
	if b.password == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := guarded(func() error { return d.Handler.noticeChange(ctx, m.Address, b.password, b.owedSince, start) }); err != nil {
		log.Printf("mailbox=%s triage: could not tell the owner of changed instructions, the next run tries again: %s", m.Address, plainLine(err.Error()))
		return
	}
	b.owed = false
}

// guarded turns a panic in f into an error: hostile mail must not stop the process for every mailbox.
func guarded(f func() error) (err error) {
	defer func() {
		if v := recover(); v != nil {
			log.Printf("triage: %s\n%s", pbmail.PanicText(v), debug.Stack())
			err = errors.New("panic")
		}
	}()
	return f()
}

// worthRetrying reports whether a run failed before it did anything, for a reason that may pass.
func worthRetrying(res TriageResult, err error) bool {
	return err != nil && res.Moved+res.Kept+res.Unsubscribed == 0 &&
		(res.Problem == ProblemMail || res.Problem == ProblemInternal || res.Problem == ProblemClaude)
}

// copyInstructions has mailctl take over what a mailbox held, soon after the start rather than at the
// next run, so that Postbox and the admin UI show it.
func (d *Daily) copyInstructions(ctx context.Context, address string, b *dailyBox) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	in, err := d.API.Instructions(ctx, address)
	if errors.Is(err, account.ErrNotFound) {
		return // an older mailctl, which keeps none
	}
	if err == nil && !in.Known {
		if b.password == "" {
			if b.password, err = d.API.Password(ctx, address); err != nil {
				b.password = ""
			}
			time.Sleep(d.settle)
		}
		if err == nil {
			err = guarded(func() error {
				_, err := d.Handler.readInstructions(ctx, &session{mailbox: address, password: b.password})
				return err
			})
		}
	}
	if err != nil {
		log.Printf("mailbox=%s triage: could not hand over the saved instructions, the next run tries again: %s", address, plainLine(err.Error()))
	}
}

// triage makes one run, with a new password when there is none or the mail server refuses it.
func (d *Daily) triage(ctx context.Context, m account.TriageMailbox, b *dailyBox) (res TriageResult, err error) {
	// Hostile mail must not stop the process for every mailbox (see tool).
	defer func() {
		if v := recover(); v != nil {
			log.Printf("mailbox=%s triage: %s\n%s", m.Address, pbmail.PanicText(v), debug.Stack())
			res.Problem, err = ProblemInternal, errors.New("panic")
		}
	}()
	// An admin may switch triage off during a run. Revoking the password does not end a connection
	// already open.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	check := func() {
		if d.off(ctx, m.Address) {
			stop(account.ErrTriageOff)
		}
	}
	go every(ctx, offCheck, check)
	judge := func(limited context.Context, req TriageRequest) []Verdict {
		verdicts := d.Judge(limited, req)
		check() // before the first move, whenever the last look was
		return verdicts
	}
	for fresh := false; ; fresh = true {
		if b.password == "" || fresh {
			if b.password, err = d.API.Password(ctx, m.Address); err != nil {
				b.password = ""
				if errors.Is(err, account.ErrTooManyIssued) {
					return TriageResult{Problem: ProblemPasswords}, err
				}
				return TriageResult{Problem: ProblemInternal}, err
			}
			fresh = true
			time.Sleep(d.settle)
		}
		res, err = d.Handler.Triage(ctx, m.Address, b.password, m.Since, judge)
		if errors.Is(context.Cause(ctx), account.ErrTriageOff) {
			return res, account.ErrTriageOff
		}
		if fresh || !errors.Is(err, pbmail.ErrRefused) {
			return res, err
		}
	}
}

// off reports whether triage is known to be switched off for a mailbox.
func (d *Daily) off(ctx context.Context, address string) bool {
	list, err := d.API.List(ctx)
	return err == nil && !slices.ContainsFunc(list, func(m account.TriageMailbox) bool { return m.Address == address })
}

// every calls fn each interval until ctx ends.
func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

func (d *Daily) report(ctx context.Context, b *dailyBox) {
	err := d.API.Report(ctx, *b.unsent)
	if err == nil || errors.Is(err, account.ErrTriageOff) {
		b.unsent = nil
		return
	}
	log.Printf("mailbox=%s triage: the run's report was not taken, trying again: %v", b.unsent.Address, err)
}
