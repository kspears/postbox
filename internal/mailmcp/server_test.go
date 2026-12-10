package mailmcp

import (
	"slices"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kspears/postbox/internal/clock"
)

// Criterion 12, and that only the tools that never change anything say they only read.
func TestToolList(t *testing.T) {
	h := &Handler{cfg: Config{Folder: DefaultFolder}, clock: &clock.Clock{}}
	st, ct := mcp.NewInMemoryTransports()
	if _, err := newMCPServer(h).Connect(t.Context(), st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names, readOnly []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
		if tool.Annotations != nil && tool.Annotations.ReadOnlyHint {
			readOnly = append(readOnly, tool.Name)
		}
	}
	slices.Sort(names)
	slices.Sort(readOnly)
	want := []string{"activity", "create_folder", "file_summary", "get_instructions", "list_conversations",
		"list_folders", "move", "read_conversation", "restore", "save_draft", "search", "set_flags",
		"unsubscribe", "update_instructions"}
	if !slices.Equal(names, want) {
		t.Errorf("tools %v, want %v", names, want)
	}
	wantRO := []string{"activity", "get_instructions", "list_conversations", "list_folders", "read_conversation", "search"}
	if !slices.Equal(readOnly, wantRO) {
		t.Errorf("read-only tools %v, want %v", readOnly, wantRO)
	}
}
