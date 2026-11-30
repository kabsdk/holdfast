package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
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

// TestFindKeepsANewerRefresh: a refresh whose listing started after the find's has written the catalogue first, with
// a backup made since. Find never takes the catalogue back to its older listing: the backup stays, the refresh's time
// stays, nothing is audited as gone, and the find runs again rather than compare with what it did not search. Once
// the find's listing is the newer one, it is synced.
func TestFindKeepsANewerRefresh(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	s := newTestServer(t, func() time.Time { return now })
	ctx := context.Background()
	const fqdn = "web01.example.com"
	if _, err := s.AddHost(ctx, root, AddHostInput{FQDN: fqdn, JobID: "data", Job: job("/srv")}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	a := snapJSON(snapA, "2026-11-28T02:00:00Z") // the repository holds A only: B, made since, is not in this listing
	script := `#!/bin/sh
case "$*" in
*"cat config"*) exit 10 ;;
*"snapshots --json"*) echo '[` + a + `]' ;;
*"find --json"*) echo find >> ` + dir + `/finds; echo '[{"snapshot":"` + snapA + `","matches":[{"path":"/srv/a.txt","type":"file"}]}]' ;;
esac
exit 0
`
	s.set.ResticBin = filepath.Join(dir, "restic")
	if err := os.WriteFile(s.set.ResticBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sn := func(id, at string) restic.Snapshot {
		tm, _ := time.Parse(time.RFC3339, at)
		return restic.Snapshot{ID: id, ShortID: id[:8], Time: tm, Hostname: fqdn, Tags: []string{"job=data"}}
	}
	newer := now.Add(time.Minute)
	if err := s.syncCatalogue(ctx, fqdn, []restic.Snapshot{sn(snapA, "2026-11-28T02:00:00Z"), sn(snapB, "2026-11-29T02:00:00Z")}, newer); err != nil {
		t.Fatal(err)
	}
	finds := func() int { b, _ := os.ReadFile(filepath.Join(dir, "finds")); return len(b) / len("find\n") }

	if _, err := s.Find(ctx, fqdn, FindInput{Pattern: "a.txt", Only: "added"}); !errors.Is(err, ErrConflict) || finds() != 3 {
		t.Fatalf("a find whose listing is older than the catalogue must run again, then give up: %v after %d finds", err, finds())
	}
	live, err := s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{})
	if err != nil || len(live) != 2 {
		t.Fatalf("the newer refresh's backup must stay in the catalogue: %d snapshots, %v", len(live), err)
	}
	if h, err := s.st.Q().GetHost(ctx, fqdn); err != nil || h.CatalogueRefreshedAt == nil || !h.CatalogueRefreshedAt.Equal(newer) {
		t.Fatalf("the catalogue's refresh time must stay the newer one: %v, %v", h.CatalogueRefreshedAt, err)
	}
	if n := len(audited(t, s, fqdn, "snapshot.disappeared")); n != 0 {
		t.Fatalf("an older listing must not audit the newer backup as gone: %d entries", n)
	}

	// Later, the find's listing is the newer one: B is gone from the repository, and the catalogue follows.
	now = now.Add(2 * time.Minute)
	found, err := s.Find(ctx, fqdn, FindInput{Pattern: "a.txt", Only: "added"})
	if err != nil || len(found) != 1 || found[0].Snapshot != snapA || !found[0].FirstBackup {
		t.Fatalf("find a.txt --only added: %+v, %v", found, err)
	}
	if live, _ := s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{}); len(live) != 1 || live[0].ID != snapA {
		t.Fatalf("the find's newer listing must be synced: %+v", live)
	}
	if n := len(audited(t, s, fqdn, "snapshot.disappeared")); n != 1 {
		t.Fatalf("B's disappearance must be audited once: %d entries", n)
	}
}

// TestCatalogueSyncsNeverOverlap: two syncs of one host at once, an older listing and a newer one, in either order:
// the catalogue always ends as the newer one has it.
func TestCatalogueSyncsNeverOverlap(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	const fqdn = "web01.example.com"
	if _, err := s.AddHost(ctx, root, AddHostInput{FQDN: fqdn, JobID: "data", Job: job("/srv")}); err != nil {
		t.Fatal(err)
	}
	a := restic.Snapshot{ID: snapA, ShortID: snapA[:8], Time: time.Date(2026, 11, 28, 2, 0, 0, 0, time.UTC), Tags: []string{"job=data"}}
	b := restic.Snapshot{ID: snapB, ShortID: snapB[:8], Time: time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC), Tags: []string{"job=data"}}
	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	for i := range 20 {
		older, newer := base.Add(time.Duration(2*i)*time.Second), base.Add(time.Duration(2*i+1)*time.Second)
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(2)
		go func() { defer wg.Done(); errs[0] = s.syncCatalogue(ctx, fqdn, []restic.Snapshot{a}, older) }()
		go func() { defer wg.Done(); errs[1] = s.syncCatalogue(ctx, fqdn, []restic.Snapshot{a, b}, newer) }()
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		live, err := s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{})
		h, _ := s.st.Q().GetHost(ctx, fqdn)
		if err != nil || len(live) != 2 || h.CatalogueRefreshedAt == nil || !h.CatalogueRefreshedAt.Equal(newer) {
			t.Fatalf("round %d: the older listing took the catalogue back: %d snapshots, refreshed %v, %v", i, len(live), h.CatalogueRefreshedAt, err)
		}
	}
}
