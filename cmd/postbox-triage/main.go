// Command postbox-triage compares what server-side triage would do with a mailbox's mail with
// what the scheduled postbox-mcp runs did (docs/specs/mailbox-cleanup.md, "Triage"). It only
// reads the mailbox.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/kspears/postbox/internal/clock"
	"github.com/kspears/postbox/internal/mail"
	"github.com/kspears/postbox/internal/mailmcp"
	"github.com/kspears/postbox/internal/triage"
)

const usage = `usage: postbox-triage replay [-days 14] [-model claude-sonnet-5-6] <mailbox address>

Compares what triage would do with what postbox-mcp's runs did, and moves nothing. Sends each
message's sender and subject to Anthropic, with what earlier runs did with that sender's mail and
why, the saved cleanup instructions and folder names; never any message text.

Environment:
  POSTBOX_IMAP_ADDR          the mail server, host:port
  POSTBOX_APP_PASSWORD       an app password for the mailbox; it needs neither permission
  POSTBOX_ANTHROPIC_API_KEY  the Anthropic API key
  POSTBOX_CA_FILE, POSTBOX_MCP_FOLDER  as for postbox-mcp, when it sets them
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Getenv, os.Stdout); err != nil {
		if errors.Is(err, errUsage) {
			fmt.Fprint(os.Stderr, usage)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

var errUsage = errors.New("usage")

func run(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	if len(args) == 0 || args[0] != "replay" {
		return errUsage
	}
	flags := flag.NewFlagSet("replay", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	days := flags.Int("days", 14, "")
	model := flags.String("model", triage.DefaultModel, "")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 1 || *days < 1 || *days > 180 {
		return errUsage
	}
	mailbox := strings.ToLower(flags.Arg(0))
	cfg, err := mailmcp.FromEnv(getenv)
	if err != nil {
		return err
	}
	password, key := getenv("POSTBOX_APP_PASSWORD"), getenv("POSTBOX_ANTHROPIC_API_KEY")
	if !mail.IsAppPasswordForm(password) {
		return errors.New("POSTBOX_APP_PASSWORD must be an app password, not the account password")
	}
	if key == "" {
		return errors.New("POSTBOX_ANTHROPIC_API_KEY is required")
	}
	server, err := mail.NewServer(cfg.IMAPAddr, cfg.CAFile)
	if err != nil {
		return err
	}
	clk := &clock.Clock{}
	h := mailmcp.NewHandler(ctx, cfg, mail.NewPairPool(ctx, server, clk.Now, "postbox-triage"), clk)
	claude := triage.New(key, *model)
	cmp, err := h.Replay(ctx, mailbox, password, clk.Now().AddDate(0, 0, -*days), claude.Judge)
	if errors.Is(err, mail.ErrRefused) {
		return errors.New("the mail server refused the address and app password")
	}
	if err != nil {
		return err
	}
	report(out, cmp)
	fmt.Fprintf(out, "\n%s used %d input and %d output tokens in %d requests.\n", *model, claude.Input, claude.Output, claude.Requests)
	return nil
}

// report writes the comparison, worst differences first.
func report(w io.Writer, c *mailmcp.Comparison) {
	var agree, guarded, unjudged int
	var loses, other, left []mailmcp.Compared
	older, olderAgree := 0, 0
	for _, m := range c.Messages {
		if m.Guarded {
			guarded++
		}
		old := !c.InstructionsChanged.IsZero() && m.Received.Before(c.InstructionsChanged)
		if old {
			older++
		}
		switch {
		case m.Agrees():
			agree++
			if old {
				olderAgree++
			}
		case !m.Guarded && !m.Now.Judged:
			unjudged++
			left = append(left, m)
		case m.Loses():
			loses = append(loses, m)
		case m.Now.Action == mailmcp.Keep:
			left = append(left, m)
		default:
			other = append(other, m)
		}
	}
	total := len(c.Messages)
	fmt.Fprintf(w, "Mail from %s to the last run at %s.\n\n", c.Since.UTC().Format("2006-01-02 15:04"), c.Until.UTC().Format("2006-01-02 15:04 MST"))
	fmt.Fprintf(w, "Same choice: %s\n", share(agree, total))
	if older > 0 && older < total {
		fmt.Fprintf(w, "  since the instructions last changed: %s\n", share(agree-olderAgree, total-older))
	}
	fmt.Fprintf(w, "Would trash or junk what was kept or filed: %d\n", len(loses))
	fmt.Fprintf(w, "Would move it somewhere else: %d\n", len(other))
	fmt.Fprintf(w, "Would leave it in the Inbox: %d (%d with no answer from Claude)\n", len(left), unjudged)
	fmt.Fprintf(w, "Kept by the server's own rules: %d\n", guarded)
	fmt.Fprintf(w, "Unsubscribed: %d, of which triage would too: %d. Would unsubscribe from %d more.\n", c.Unsubscribed, c.UnsubscribedToo, c.Unwanted)
	fmt.Fprintf(w, "Not compared: %d no longer where they were put, %d moved from other folders.\n", c.Gone, c.OtherFolders)
	for _, s := range []struct {
		title string
		msgs  []mailmcp.Compared
	}{{"Would trash or junk what was kept or filed", loses}, {"Would move it somewhere else", other}, {"Would leave it in the Inbox", left}} {
		if len(s.msgs) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s\n", s.title)
		for _, m := range s.msgs {
			fmt.Fprintf(w, "- %s | %s | %s\n", m.Received.Format("01-02"), line(m.Sender), line(m.Subject))
			fmt.Fprintf(w, "    then: %s%s\n", line(m.Then.String()), because(m.ThenReason))
			fmt.Fprintf(w, "    now:  %s%s\n", line(m.Now.Choice.String()), because(m.Now.Reason))
		}
	}
}

func share(n, of int) string {
	if of == 0 {
		return "0 of 0"
	}
	return fmt.Sprintf("%d of %d (%d%%)", n, of, 100*n/of)
}

func because(reason string) string {
	if reason == "" {
		return ""
	}
	return " (" + line(reason) + ")"
}

// line keeps text a sender wrote from drawing on the terminal.
func line(v string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r >= 0x7f && r < 0xa0 {
			return ' '
		}
		return r
	}, v)
}
