package main

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "write the CLI reference into website/index.html")

// TestCLIReference: the manual's CLI reference is the one the command tree makes. When a command or flag changes,
// go test ./cmd/holdfast -run TestCLIReference -update writes it.
func TestCLIReference(t *testing.T) {
	// The global flags' defaults come from the environment; the manual shows the built-in ones.
	t.Setenv("HOLDFAST_SOCKET", "")
	t.Setenv("HOLDFAST_SERVER", "")
	want := referenceHTML(newRoot())
	path := filepath.Join("..", "..", "website", "index.html")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const start, end = "<!-- cli-reference:start -->", "<!-- cli-reference:end -->"
	// A checkout with CRLF line endings, as on Windows, compares the same and keeps its endings on -update.
	crlf := strings.Contains(string(b), "\r\n")
	page := strings.ReplaceAll(string(b), "\r\n", "\n")
	i, j := strings.Index(page, start), strings.Index(page, end)
	if i < 0 || j < i {
		t.Fatalf("%s has no %s … %s", path, start, end)
	}
	if page[i+len(start):j] == want {
		return
	}
	if !*update {
		t.Fatal("the manual's CLI reference is stale: go test ./cmd/holdfast -run TestCLIReference -update")
	}
	page = page[:i+len(start)] + want + page[j:]
	if crlf {
		page = strings.ReplaceAll(page, "\n", "\r\n")
	}
	if err := os.WriteFile(path, []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
}
