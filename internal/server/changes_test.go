package server

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/kabsdk/holdfast/internal/restic"
	"github.com/kabsdk/holdfast/internal/server/store"
)

func TestChangeOnly(t *testing.T) {
	names, marks, err := changeOnly([]string{"content_changed,removed", "removed", " added "})
	if err != nil || !slices.Equal(names, []string{"content_changed", "removed", "added"}) || len(marks) != 3 || !marks["M"] || !marks["-"] || !marks["+"] {
		t.Fatalf("changeOnly: %v %v %v", names, marks, err)
	}
	if names, marks, err := changeOnly(nil); err != nil || names != nil || len(marks) != 0 {
		t.Fatalf("no only is every change: %v %v %v", names, marks, err)
	}
	var v *ValidationError
	if _, _, err := changeOnly([]string{"added,changed"}); !errors.As(err, &v) {
		t.Fatalf("a kind that is not one must be refused as a validation error: %v", err)
	}
}

// TestChangedIn: where a find's matches were added or removed, each snapshot of a job against the one before it.
func TestChangedIn(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 11, d, 2, 0, 0, 0, time.UTC) }
	gone := day(20)
	sn := func(id, job string, d int, goneAt *time.Time) store.Snapshot {
		return store.Snapshot{ID: id + "000000000000", ShortID: id, JobID: job, Time: day(d), GoneAt: goneAt}
	}
	snaps := []store.Snapshot{
		sn("s3", "data", 5, nil), sn("s2", "data", 4, nil), sn("s1", "data", 2, nil),
		// Live in the catalogue, but gone from the repository before the find, so not searched: no part in it, rather
		// than an empty snapshot that removes and adds everything.
		sn("sx", "data", 3, nil),
		// Read by the catalogue after the find ran: not searched either.
		sn("s4", "data", 6, nil),
		// other's oldest kept snapshot is not its first: an older one is gone.
		sn("o0", "other", 1, &gone), sn("o1", "other", 3, nil), sn("o2", "other", 6, nil),
		sn("x1", "", 4, nil), // not made by a job
		// Two snapshots at the same time: neither is before the other, as in Changes, and the one after them is
		// compared with the first by ID; a gone one at that same time is not older.
		sn("tb", "tie", 7, nil), sn("ta", "tie", 7, nil), sn("tc", "tie", 8, nil), sn("tg", "tie", 7, &gone),
	}
	searched := map[string]bool{}
	for _, id := range []string{"s1", "s2", "s3", "o1", "o2", "x1", "n1", "ta", "tb", "tc"} {
		searched[id+"000000000000"] = true
	}
	at := func(id string, paths ...string) FoundIn {
		f := FoundIn{Snapshot: id + "000000000000", ShortID: id}
		for _, p := range paths {
			f.Matches = append(f.Matches, restic.Node{Path: p})
		}
		return f
	}
	found := []FoundIn{
		at("s1", "/d/a.txt", "/d/b.txt"), at("s2", "/d/a.txt", "/d/c.txt"), at("s3", "/d/a.txt", "/d/c.txt"),
		at("o1", "/o/a.txt"), at("o2", "/o/a.txt"), at("x1", "/x/a.txt"),
		at("n1", "/n/a.txt"), // newer than the catalogue
		at("ta", "/t/x"), at("tb", "/t/x", "/t/y"), at("tc", "/t/x"),
	}
	type row struct {
		snap, against string
		paths         []string
		first, older  bool
	}
	got := func(only string) []row {
		var out []row
		for _, f := range changedIn(found, snaps, searched, only) {
			r := row{snap: f.ShortID, against: f.AgainstShortID, first: f.FirstBackup, older: f.OlderGone}
			for _, m := range f.Matches {
				r.paths = append(r.paths, m.Path)
			}
			if f.Change != only || (f.Against == "") != (f.AgainstTime == nil) {
				t.Fatalf("%s: change %q, against %q at %v", only, f.Change, f.Against, f.AgainstTime)
			}
			out = append(out, r)
		}
		return out
	}
	eq := func(a, b []row) bool {
		return slices.EqualFunc(a, b, func(x, y row) bool {
			return x.snap == y.snap && x.against == y.against && slices.Equal(x.paths, y.paths) && x.first == y.first && x.older == y.older
		})
	}
	if r, want := got("removed"), []row{{snap: "s2", against: "s1", paths: []string{"/d/b.txt"}}}; !eq(r, want) {
		t.Fatalf("removed: %+v, want %+v", r, want)
	}
	// Added, newest first: ta and tb are both tie's first backup; c.txt in s2; o1 holds a.txt as other's oldest kept
	// snapshot; s1 is data's first backup.
	want := []row{
		{snap: "ta", paths: []string{"/t/x"}, first: true},
		{snap: "tb", paths: []string{"/t/x", "/t/y"}, first: true},
		{snap: "s2", against: "s1", paths: []string{"/d/c.txt"}},
		{snap: "o1", paths: []string{"/o/a.txt"}, older: true},
		{snap: "s1", paths: []string{"/d/a.txt", "/d/b.txt"}, first: true},
	}
	if r := got("added"); !eq(r, want) {
		t.Fatalf("added: %+v, want %+v", r, want)
	}
}

// TestCatalogued: Find brings the catalogue to the repository when they differ, such as a tombstone for a snapshot
// that is back.
func TestCatalogued(t *testing.T) {
	gone := time.Date(2026, 11, 20, 2, 0, 0, 0, time.UTC)
	cat := []store.Snapshot{{ID: "a"}, {ID: "b"}, {ID: "old", GoneAt: &gone}}
	for _, c := range []struct {
		listed []string
		want   bool
	}{
		{[]string{"a", "b"}, true},
		{[]string{"a", "b", "old"}, false}, // back after its tombstone
		{[]string{"a"}, false},             // b went
		{[]string{"a", "b", "new"}, false}, // not catalogued yet
	} {
		listed := map[string]bool{}
		for _, id := range c.listed {
			listed[id] = true
		}
		if got := catalogued(cat, listed); got != c.want {
			t.Errorf("catalogued with %v listed = %v, want %v", c.listed, got, c.want)
		}
	}
}
