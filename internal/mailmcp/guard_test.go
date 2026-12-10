package mailmcp

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// forbidden are the names that remove, rename or send mail. The server never does any of
// those (spec, "Non-goals"), so its code must not name them.
var forbidden = map[string]bool{
	"Expunge": true, "UIDExpunge": true, "UnselectAndExpunge": true, "Delete": true, "Rename": true,
	"DiscardDraft": true, "DeleteFolder": true, "RenameFolder": true, "FlagDeleted": true,
	"FileSent": true, "NewSubmitter": true,
}

func TestServerNeverRemovesOrSends(t *testing.T) {
	var files []string
	for _, dir := range []string{".", "../../cmd/postbox-mcp"} {
		m, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		files = append(files, m...)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if path == "net/smtp" || strings.HasSuffix(path, "/internal/outbox") {
				t.Errorf("%s imports %s", name, path)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.SelectorExpr:
				if forbidden[n.Sel.Name] {
					t.Errorf("%s: names %s", fset.Position(n.Pos()), n.Sel.Name)
				}
			case *ast.CallExpr:
				// SaveDraft replaces the draft it is given, which removes the old one.
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "SaveDraft" && len(n.Args) == 2 {
					if lit, ok := n.Args[1].(*ast.BasicLit); !ok || lit.Value != "0" {
						t.Errorf("%s: SaveDraft with a draft to replace", fset.Position(n.Pos()))
					}
				}
			}
			return true
		})
	}
	if len(files) < 10 {
		t.Fatalf("found only %d files to check", len(files))
	}
}
