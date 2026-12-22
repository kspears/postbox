package mailmcp

import (
	"context"
	"fmt"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kspears/postbox/internal/clock"
	pbmail "github.com/kspears/postbox/internal/mail"
)

// The SDK runs tool handlers on goroutines of its own with no recover, so a panic on hostile
// mail would stop the process. The adapter recovers it and answers with the generic error,
// leaving the mail out of both the answer and the log.
func TestToolPanicIsRecovered(t *testing.T) {
	h := &Handler{cfg: Config{Folder: DefaultFolder}, clock: &clock.Clock{}}
	s := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	mcp.AddTool(s, &mcp.Tool{Name: "boom"}, tool(h, "boom", func(context.Context, *session, noArgs) (any, error) {
		var m map[string]int
		m["secret subject"]++ // a nil map: a runtime panic
		return nil, nil
	}))
	ctx := context.WithValue(t.Context(), sessionKey{}, &session{mailbox: "a@example.test"})
	st, ct := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for range 2 { // the server still answers after the first
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "boom", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || res.Content[0].(*mcp.TextContent).Text != msgInternal {
			t.Errorf("result: %+v", res.Content[0])
		}
	}
}

// A search whose folder work panicked on one of its own goroutines answers as a panic does.
func TestSearchPanicAnswer(t *testing.T) {
	h := &Handler{}
	if got := h.toolError(&session{}, fmt.Errorf("search: %w", pbmail.ErrInternal)); got != msgInternal {
		t.Errorf("answer %q", got)
	}
}
