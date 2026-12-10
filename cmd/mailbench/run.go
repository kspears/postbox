package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

const (
	reps     = 5
	pageSize = 50
)

// run times the server-side work behind the spec's speed targets, on connections that are
// already open and logged in (as Postbox keeps them) unless a line says otherwise. Each
// operation runs five times; the first is shown apart because it often pays for a cold cache.
func run(t target, folder string) error {
	c, err := t.login(nil)
	if err != nil {
		return err
	}
	defer c.Close()
	selected, err := c.Select(folder, nil).Wait()
	if err != nil {
		return fmt.Errorf("select %s (run `just bench generate` first): %w", folder, err)
	}
	fmt.Printf("%s: %d messages\n", folder, selected.NumMessages)
	fmt.Println("Server-side times on open connections, inside the stack's network. They are a floor for")
	fmt.Println("what a person sees, not the spec's by-hand speed criteria.")
	fmt.Printf("\n%-46s %9s %9s %9s\n", "", "first", "median", "slowest")

	var failure error
	measure := func(name string, fn func() error) {
		if failure != nil {
			return
		}
		var took []time.Duration
		for range reps {
			start := time.Now()
			if err := fn(); err != nil {
				failure = fmt.Errorf("%s: %w", name, err)
				return
			}
			took = append(took, time.Since(start))
		}
		first := took[0]
		slices.Sort(took)
		fmt.Printf("%-46s %9s %9s %9s\n", name, ms(first), ms(took[reps/2]), ms(took[reps-1]))
	}

	measure("connect, log in, select (new connection)", func() error {
		fresh, err := t.login(nil)
		if err != nil {
			return err
		}
		defer fresh.Close()
		_, err = fresh.Select(folder, nil).Wait()
		return err
	})

	measure("folder list with unread counts", func() error {
		_, err := c.List("", "*", listWithCounts).Collect()
		return err
	})

	var threads []imapclient.ThreadData
	measure("thread the whole folder (UID THREAD REFS)", func() error {
		threads, err = c.UIDThread(threadRefs).Wait()
		return err
	})
	if failure != nil {
		return failure
	}
	fmt.Printf("  -> %d conversations\n", len(threads))

	// REFS orders conversations by their latest message, oldest first: the first page is the tail.
	if len(threads) == 0 {
		return fmt.Errorf("%s is empty; run `just bench generate` first", folder)
	}
	page := threads[max(0, len(threads)-pageSize):]
	var pageUIDs imap.UIDSet
	var biggest []imap.UID
	for _, thread := range page {
		uids := threadUIDs(thread)
		pageUIDs.AddNum(uids...)
		if len(uids) > len(biggest) {
			biggest = uids
		}
	}
	listFetch := &imap.FetchOptions{UID: true, Flags: true, Envelope: true, InternalDate: true}
	measure(fmt.Sprintf("fetch the first page (%d conversations)", len(page)), func() error {
		_, err := c.Fetch(pageUIDs, listFetch).Collect()
		return err
	})
	measure("open the folder: thread + first page", func() error {
		if _, err := c.UIDThread(threadRefs).Wait(); err != nil {
			return err
		}
		_, err := c.Fetch(pageUIDs, listFetch).Collect()
		return err
	})
	// The mail MCP server's listing pages by arrival time, so it reads every message's.
	var all imap.SeqSet
	all.AddRange(1, 0)
	measure("MCP: arrival time of every message", func() error {
		_, err := c.Fetch(all, &imap.FetchOptions{UID: true, InternalDate: true}).Collect()
		return err
	})
	measure("MCP: open the folder: thread + times + page", func() error {
		if _, err := c.UIDThread(threadRefs).Wait(); err != nil {
			return err
		}
		if _, err := c.Fetch(all, &imap.FetchOptions{UID: true, InternalDate: true}).Collect(); err != nil {
			return err
		}
		_, err := c.Fetch(pageUIDs, listFetch).Collect()
		return err
	})
	if failure != nil {
		return failure
	}
	measure("fallback: UID THREAD REFERENCES", func() error {
		_, err := c.UIDThread(threadFallback).Wait()
		return err
	})
	measure("fallback: UID SORT (REVERSE ARRIVAL)", func() error {
		_, err := c.UIDSort(newestFirst).Wait()
		return err
	})

	whole := &imap.FetchItemBodySection{Peek: true}
	// Opening a conversation: its bodies from this folder, plus the owner's replies from Sent.
	var rootID, word string
	measure(fmt.Sprintf("open a conversation (%d messages, bodies)", len(biggest)), func() error {
		msgs, err := c.Fetch(imap.UIDSetNum(biggest...), &imap.FetchOptions{
			UID: true, Flags: true, Envelope: true,
			BodySection: []*imap.FetchItemBodySection{whole},
		}).Collect()
		if err != nil {
			return err
		}
		if len(msgs) == 0 || msgs[0].Envelope == nil {
			return errors.New("the conversation came back empty")
		}
		rootID = msgs[0].Envelope.MessageID
		// A word that is certainly in the folder, for the searches below.
		_, body, _ := strings.Cut(string(msgs[0].FindBodySection(whole)), "\r\n\r\n")
		for _, w := range strings.Fields(body) {
			if len(w) >= 8 && strings.Trim(w, "abcdefghijklmnopqrstuvwxyz") == "" {
				word = w
				break
			}
		}
		return nil
	})
	if failure != nil {
		return failure
	}
	sent, err := t.login(nil)
	if err != nil {
		return err
	}
	defer sent.Close()
	sentBox, err := sent.Select("Sent", nil).Wait()
	if err != nil {
		return fmt.Errorf("select Sent: %w", err)
	}
	found := 0
	measure(fmt.Sprintf("find its replies in Sent (%d messages)", sentBox.NumMessages), func() error {
		data, err := sent.UIDSearch(&imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "References", Value: "<" + rootID + ">"}}}, nil).Wait()
		if err == nil {
			found = len(data.AllUIDs())
		}
		return err
	})
	if failure != nil {
		return failure
	}
	fmt.Printf("  -> %d replies\n", found)

	// The MCP server's replied: In-Reply-To searches of Sent for the first page's Message-IDs,
	// twenty to a search.
	pageMsgs, err := c.Fetch(pageUIDs, &imap.FetchOptions{UID: true, Envelope: true}).Collect()
	if err != nil {
		return err
	}
	var ids []string
	for _, m := range pageMsgs {
		if m.Envelope != nil && m.Envelope.MessageID != "" {
			ids = append(ids, m.Envelope.MessageID)
		}
	}
	answered := 0
	measure(fmt.Sprintf("MCP: replied for the first page (%d ids)", len(ids)), func() error {
		answered = 0
		for batch := range slices.Chunk(ids, 20) {
			var criteria *imap.SearchCriteria
			for _, id := range batch {
				one := imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "In-Reply-To", Value: "<" + id + ">"}}}
				if criteria == nil {
					criteria = &one
					continue
				}
				criteria = &imap.SearchCriteria{Or: [][2]imap.SearchCriteria{{*criteria, one}}}
			}
			data, err := sent.UIDSearch(criteria, nil).Wait()
			if err != nil {
				return err
			}
			answered += len(data.AllUIDs())
		}
		return nil
	})
	if failure != nil {
		return failure
	}
	fmt.Printf("  -> %d replies in Sent\n", answered)
	if word == "" {
		return errors.New("found no word to search for in the opened conversation")
	}
	for _, term := range []struct{ label, text string }{
		{"body search, whole word", word},
		{"body search, middle of a word", word[1 : len(word)-1]},
	} {
		hits := 0
		measure(term.label, func() error {
			data, err := c.UIDSearch(&imap.SearchCriteria{Text: []string{term.text}}, nil).Wait()
			if err == nil {
				hits = len(data.AllUIDs())
			}
			return err
		})
		if failure == nil {
			fmt.Printf("  -> %d messages match %q\n", hits, term.text)
		}
	}

	newest := imap.UIDSetNum(biggest[len(biggest)-1])
	seen := false
	measure("mark one message read or unread", func() error {
		op := imap.StoreFlagsAdd
		if seen {
			op = imap.StoreFlagsDel
		}
		seen = !seen
		_, err := c.Store(newest, &imap.StoreFlags{Op: op, Flags: []imap.Flag{imap.FlagSeen}}, nil).Collect()
		return err
	})
	if failure == nil && seen {
		// Leave the mailbox as it was found.
		_, failure = c.Store(newest, &imap.StoreFlags{Op: imap.StoreFlagsDel, Flags: []imap.Flag{imap.FlagSeen}}, nil).Collect()
	}
	return failure
}

func threadUIDs(t imapclient.ThreadData) []imap.UID {
	var uids []imap.UID
	for _, n := range t.Chain {
		uids = append(uids, imap.UID(n))
	}
	for _, sub := range t.SubThreads {
		uids = append(uids, threadUIDs(sub)...)
	}
	return uids
}

func ms(d time.Duration) string {
	return fmt.Sprintf("%.0f ms", float64(d.Microseconds())/1000)
}
