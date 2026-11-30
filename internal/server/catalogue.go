package server

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/holdfast/internal/config"
	"github.com/kabsdk/holdfast/internal/restic"
	"github.com/kabsdk/holdfast/internal/server/store"
)

// The snapshot catalogue and the reads. Reads run on the server with the maintenance key and
// --no-lock, so they work while a host is offline and never contend with its agent. Only names
// and metadata come out of them, never file contents.

const (
	catalogueEach = 24 * time.Hour   // a host's catalogue is read at least this often
	readTimeout   = 2 * time.Minute  // one directory listing or diff
	findTimeout   = 5 * time.Minute  // a find over every snapshot
	pageSize      = 1000             // entries per page
	refreshLimit  = 10 * time.Minute // one catalogue refresh
)

// catalogueRefresher coalesces refreshes: one runs per host at a time, and a request that arrives while one
// runs makes it run once more afterwards.
type catalogueRefresher struct {
	mu      sync.Mutex
	running map[string]bool
	again   map[string]bool
}

var snapshotIDPattern = regexp.MustCompile(`^[0-9a-f]{8,64}$`)

func toCatalogueRow(fqdn string, sn restic.Snapshot) store.Snapshot {
	row := store.Snapshot{FQDN: fqdn, ID: sn.ID, ShortID: sn.ShortID, Time: sn.Time, Hostname: sn.Hostname, Tags: sn.Tags, Paths: sn.Paths, Parent: sn.Parent,
		Original: sn.Original}
	for _, t := range sn.Tags {
		if id, ok := strings.CutPrefix(t, "job="); ok {
			row.JobID = id
		}
	}
	if sn.Summary != nil {
		files, bytes, added, packed := sn.Summary.TotalFilesProcessed, sn.Summary.TotalBytesProcessed, sn.Summary.DataAdded, sn.Summary.DataAddedPacked
		row.TotalFiles, row.TotalBytes, row.DataAdded, row.DataAddedPacked = &files, &bytes, &added, &packed
	}
	return row
}

// readRunner is a restic runner for one host's repository that never takes a lock.
func (s *Server) readRunner(ctx context.Context, fqdn string) (restic.Runner, func(), error) {
	r, cleanup, err := s.maintRunner(ctx, fqdn)
	if err != nil {
		return restic.Runner{}, nil, err
	}
	r.NoLock = true
	return r, cleanup, nil
}

// RefreshCatalogue reads a host's repository and makes the catalogue match it. Snapshots that are no longer
// there keep a tombstone. A disappearance Holdfast did not cause is audited, and it raises the host's
// banner (decision 032).
func (s *Server) RefreshCatalogue(ctx context.Context, fqdn string) error {
	if _, err := s.st.Q().GetHost(ctx, fqdn); err != nil {
		return fmt.Errorf("host %s: %w", fqdn, err)
	}
	ctx, cancel := context.WithTimeout(ctx, refreshLimit)
	defer cancel()
	r, cleanup, err := s.readRunner(ctx, fqdn)
	if err != nil {
		return err
	}
	defer cleanup()
	// The read counts from when the listing started: a backup reported while restic lists is not in this read, and the
	// storage witness (store.ReportedInBucket) must not take it for missing.
	at := s.now()
	list, err := r.Snapshots(ctx)
	if err != nil {
		_ = s.st.Q().RecordCatalogueError(ctx, fqdn, err.Error())
		return fmt.Errorf("reading the snapshots of %s: %w", fqdn, err)
	}
	if err := s.syncCatalogue(ctx, fqdn, list, at); err != nil {
		return err
	}
	// The repository's passwords: one added outside Holdfast raises a banner (decision 032).
	if keys, err := r.Keys(ctx); err != nil {
		s.log.Warn("listing the repository's keys", "host", fqdn, "err", err)
	} else {
		ids := make([]string, 0, len(keys))
		for _, k := range keys {
			ids = append(ids, k.ID)
		}
		err := s.st.InTx(ctx, func(q *store.Q) error {
			_, fresh, err := q.RecordRepositoryKeys(ctx, fqdn, ids)
			if err != nil || len(fresh) == 0 {
				return err
			}
			s.log.Warn("a restic password was added to a repository outside Holdfast", "host", fqdn, "keys", fresh)
			return q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "repository.key_added_outside", FQDN: fqdn,
				Detail: map[string]any{"keys": fresh}})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// syncCatalogue makes a host's catalogue match a listing of its repository that started at at, unless a listing that
// started later has been synced already: that one is newer, and stays.
func (s *Server) syncCatalogue(ctx context.Context, fqdn string, list []restic.Snapshot, at time.Time) error {
	rows := make([]store.Snapshot, 0, len(list))
	for _, sn := range list {
		rows = append(rows, toCatalogueRow(fqdn, sn))
	}
	var added, gone int
	if err := s.st.InTx(ctx, func(q *store.Q) error {
		newer, err := q.CatalogueNewer(ctx, fqdn, at)
		if err != nil || newer {
			return err
		}
		added, gone, err = q.SyncSnapshots(ctx, fqdn, rows, at)
		if err != nil || gone == 0 {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "snapshot.disappeared", FQDN: fqdn,
			Detail: map[string]any{"count": gone}})
	}); err != nil {
		return err
	}
	if gone > 0 {
		s.log.Warn("snapshots disappeared from a repository without Holdfast deleting them", "host", fqdn, "count", gone)
	}
	if added > 0 {
		s.log.Debug("catalogue refreshed", "host", fqdn, "added", added)
	}
	return nil
}

// refreshSoon refreshes a host's catalogue in the background, after a backup event.
func (s *Server) refreshSoon(fqdn string) {
	c := &s.refresher
	c.mu.Lock()
	if c.running[fqdn] {
		c.again[fqdn] = true
		c.mu.Unlock()
		return
	}
	c.running[fqdn] = true
	c.mu.Unlock()
	go func() {
		for {
			ctx := s.background()
			if err := s.RefreshCatalogue(ctx, fqdn); err != nil {
				s.log.Warn("refreshing the snapshot catalogue", "host", fqdn, "err", err)
			}
			// What the snapshots take changes with them: measured again each time, so Stored is never a day old.
			s.measure(ctx, fqdn)
			c.mu.Lock()
			if !c.again[fqdn] {
				delete(c.running, fqdn)
				c.mu.Unlock()
				return
			}
			delete(c.again, fqdn)
			c.mu.Unlock()
		}
	}()
}

// refreshCatalogueDue refreshes the catalogue of each enrolled host not read for a day.
func (s *Server) refreshCatalogueDue(ctx context.Context) {
	hosts, err := s.st.Q().ListHosts(ctx)
	if err != nil {
		return
	}
	for _, h := range hosts {
		if h.State == "enrolled" && (h.CatalogueRefreshedAt == nil || s.now().Sub(*h.CatalogueRefreshedAt) >= catalogueEach) {
			s.refreshSoon(h.FQDN)
		}
	}
}

// SnapshotQuery narrows Snapshots.
type SnapshotQuery struct {
	JobID   string
	Month   string // YYYY-MM, in the fleet's zone
	All     bool   // with tombstones
	Refresh bool   // read the repository first
	// Retention adds, for one job, why each snapshot is kept and until when a pending one stays. It asks
	// restic, with --dry-run and no lock.
	Retention bool
	// Sort is "" or "time", newest first, or "added", what each backup added first (spec §5.2).
	Sort string
}

// Snapshots lists a host's snapshots, newest first (spec §5.2).
func (s *Server) Snapshots(ctx context.Context, fqdn string, in SnapshotQuery) ([]store.Snapshot, error) {
	if _, err := s.st.Q().GetHost(ctx, fqdn); err != nil {
		return nil, fmt.Errorf("host %s: %w", fqdn, err)
	}
	f := store.SnapshotFilter{JobID: in.JobID, WithGone: in.All}
	if in.JobID != "" {
		if err := config.ValidJobID(in.JobID); err != nil {
			return nil, &ValidationError{config.Problems{{Path: "job", Message: err.Error()}}}
		}
	}
	if in.Month != "" {
		m, err := time.ParseInLocation("2006-01", in.Month, s.zone)
		if err != nil {
			return nil, &ValidationError{config.Problems{{Path: "month", Message: "the month is YYYY-MM"}}}
		}
		f.From, f.Until = m, m.AddDate(0, 1, 0)
	}
	if in.Sort != "" && in.Sort != "time" && in.Sort != "added" {
		return nil, &ValidationError{config.Problems{{Path: "sort", Message: "sort is time or added"}}}
	}
	if in.Refresh {
		if err := s.RefreshCatalogue(ctx, fqdn); err != nil {
			return nil, err
		}
	}
	list, err := s.st.Q().ListSnapshots(ctx, fqdn, f)
	if err != nil {
		return nil, err
	}
	if in.Retention && in.JobID != "" {
		jr, err := s.jobRetentionNow(ctx, fqdn, in.JobID)
		if err != nil {
			return nil, err
		}
		pending := map[string]time.Time{}
		for _, p := range jr.Pending {
			pending[p.ID] = p.PrunableAt
		}
		for i := range list {
			list[i].KeptBy = jr.KeptBy[list[i].ID]
			if t, ok := pending[list[i].ID]; ok {
				list[i].PendingUntil = &t
			}
		}
	}
	if err := s.pgRestoreNames(ctx, fqdn, list); err != nil {
		return nil, err
	}
	if in.Sort == "added" {
		// What each backup added, as stored, most first; those without restic's figure last; newest first among equals.
		added := func(s store.Snapshot) int64 {
			if s.DataAddedPacked == nil {
				return -1
			}
			return *s.DataAddedPacked
		}
		sort.SliceStable(list, func(i, j int) bool { return added(list[i]) > added(list[j]) })
	}
	return list, s.deletionDates(ctx, fqdn, list)
}

// pgRestoreNames fills in, for each snapshot of a PostgreSQL database's job, the database a restore beside the original
// makes (decision 055), so every client shows the name the restore will use.
func (s *Server) pgRestoreNames(ctx context.Context, fqdn string, list []store.Snapshot) error {
	head, err := s.head(ctx, s.st.Q())
	if err != nil {
		return err
	}
	type pgJob struct {
		j  config.Job
		ok bool
	}
	jobs := map[string]pgJob{} // a removed job is looked up in the config history once
	for i := range list {
		id := list[i].JobID
		pj, seen := jobs[id]
		if !seen {
			pj.j, pj.ok = s.pgJobOf(ctx, head, fqdn, id)
			jobs[id] = pj
		}
		if !pj.ok {
			continue
		}
		list[i].PostgreSQL = pj.j.PostgreSQL
		if !pj.j.PostgreSQL.Globals && pj.j.PostgreSQL.Database != "" {
			list[i].RestoreDatabase = s.pgRestoreName(pj.j.PostgreSQL.Database, list[i].Time)
		}
	}
	return nil
}

// deletionDates fills in when deletions were asked for, and when deleted data is really gone: S3 keeps the
// old versions for the lifecycle rule's days after the prune that followed the forget (decision 031).
func (s *Server) deletionDates(ctx context.Context, fqdn string, list []store.Snapshot) error {
	dels, err := s.st.Q().ListPendingDeletions(ctx, fqdn)
	if err != nil {
		return err
	}
	asked := map[string]time.Time{}
	for _, d := range dels {
		asked[d.SnapshotID] = d.RequestedAt
	}
	var runs []store.MaintenanceRun
	h, err := s.st.Q().GetHost(ctx, fqdn)
	if err != nil {
		return err
	}
	days := noncurrentDays(h)
	for i := range list {
		sn := &list[i]
		if t, ok := asked[sn.ID]; ok {
			sn.DeletionRequestedAt = &t
		}
		if !sn.DeletedByUs || sn.GoneAt == nil || days == 0 {
			continue
		}
		if runs == nil {
			if runs, err = s.st.Q().ListMaintenanceRuns(ctx, fqdn, 1000); err != nil {
				return err
			}
		}
		// runs are newest first: the oldest prune that finished after the forget
		for _, r := range runs {
			if r.Pruned && r.FinishedAt != nil && !r.FinishedAt.Before(*sn.GoneAt) {
				sn.ReallyGoneBy = s.goneBy(*r.FinishedAt, days)
			}
		}
	}
	return nil
}

// snapshot resolves a snapshot ID or prefix of a host, reading the repository once if the catalogue does
// not know it yet. A snapshot that has gone cannot be read.
func (s *Server) snapshot(ctx context.Context, fqdn, id string) (store.Snapshot, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if !snapshotIDPattern.MatchString(id) {
		return store.Snapshot{}, &ValidationError{config.Problems{{Path: "snapshot", Message: "a snapshot ID is 8 to 64 hex digits"}}}
	}
	sn, err := s.st.Q().GetSnapshot(ctx, fqdn, id)
	if errors.Is(err, store.ErrNotFound) {
		if rerr := s.RefreshCatalogue(ctx, fqdn); rerr != nil {
			return store.Snapshot{}, rerr
		}
		sn, err = s.st.Q().GetSnapshot(ctx, fqdn, id)
	}
	if err != nil {
		return store.Snapshot{}, fmt.Errorf("snapshot %s of %s: %w", id, fqdn, err)
	}
	if sn.GoneAt != nil {
		return store.Snapshot{}, fmt.Errorf("snapshot %s of %s is no longer in the repository (gone %s): %w", sn.ShortID, fqdn, sn.GoneAt.Format(time.RFC3339), ErrNotFound)
	}
	return sn, nil
}

func page[T any](all []T, n int) ([]T, int, int) {
	pages := max(1, (len(all)+pageSize-1)/pageSize)
	n = min(max(n, 1), pages)
	from := (n - 1) * pageSize
	return all[from:min(from+pageSize, len(all))], n, pages
}

// FilesPage is one page of one directory of a snapshot: names and metadata only (spec §5.3).
type FilesPage struct {
	Snapshot string        `json:"snapshot"`
	Path     string        `json:"path"`
	Entries  []restic.Node `json:"entries"`
	Total    int           `json:"total"`
	Page     int           `json:"page"`
	Pages    int           `json:"pages"`
}

// Files lists one directory of a snapshot, a page of entries at a time.
func (s *Server) Files(ctx context.Context, fqdn, id, dir string, pageNo int) (FilesPage, error) {
	sn, err := s.snapshot(ctx, fqdn, id)
	if err != nil {
		return FilesPage{}, err
	}
	if dir == "" {
		dir = "/"
	}
	if !strings.HasPrefix(dir, "/") || strings.ContainsRune(dir, 0) {
		return FilesPage{}, &ValidationError{config.Problems{{Path: "path", Message: "the path must be absolute"}}}
	}
	dir = path.Clean(dir)
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, cleanup, err := s.readRunner(ctx, fqdn)
	if err != nil {
		return FilesPage{}, err
	}
	defer cleanup()
	nodes, err := r.Ls(ctx, sn.ID, dir)
	if err != nil {
		return FilesPage{}, err
	}
	entries, n, pages := page(nodes, pageNo)
	return FilesPage{Snapshot: sn.ID, Path: dir, Entries: entries, Total: len(nodes), Page: n, Pages: pages}, nil
}

// ChangesView is what changed between two snapshots: counts, and the changed paths a page at a time. It
// never shows contents (spec §5.3). The counts are always of every change; with Only, the paths, Total and the pages
// are of those kinds only.
type ChangesView struct {
	Snapshot string           `json:"snapshot"`
	Against  string           `json:"against"`
	Only     []string         `json:"only,omitempty"`
	Added    int              `json:"added"`
	Removed  int              `json:"removed"`
	Content  int              `json:"content_changed"`
	Metadata int              `json:"metadata_changed"`
	Type     int              `json:"type_changed"`
	Stats    restic.DiffStats `json:"stats"`
	Changes  []restic.Change  `json:"changes"`
	Total    int              `json:"total"`
	Page     int              `json:"page"`
	Pages    int              `json:"pages"`
}

// changeKinds are the kinds of change restic diff marks, by the names the counts of ChangesView, ?only= and --only
// give them.
var changeKinds = map[string]string{"added": "+", "removed": "-", "content_changed": "M", "metadata_changed": "U", "type_changed": "T"}

// changeOnly reads ?only=: kinds of change, comma-separated or repeated, as the marks restic diff gives them. None is
// every change.
func changeOnly(vals []string) (names []string, marks map[string]bool, err error) {
	marks = map[string]bool{}
	for _, v := range vals {
		for _, w := range strings.Split(v, ",") {
			w = strings.TrimSpace(w)
			if w == "" {
				continue
			}
			m, ok := changeKinds[w]
			if !ok {
				return nil, nil, &ValidationError{config.Problems{{Path: "only", Message: fmt.Sprintf("%q is not a kind of change: give added, removed, content_changed, metadata_changed or type_changed", w)}}}
			}
			if !marks[m] {
				marks[m] = true
				names = append(names, w)
			}
		}
	}
	return names, marks, nil
}

// Changes compares a snapshot with an older one: by default the previous snapshot of the same job. only, when given,
// keeps the changes of those kinds (changeOnly).
func (s *Server) Changes(ctx context.Context, fqdn, id, against string, only []string, pageNo int) (ChangesView, error) {
	names, marks, err := changeOnly(only)
	if err != nil {
		return ChangesView{}, err
	}
	sn, err := s.snapshot(ctx, fqdn, id)
	if err != nil {
		return ChangesView{}, err
	}
	var older store.Snapshot
	if against != "" {
		if older, err = s.snapshot(ctx, fqdn, against); err != nil {
			return ChangesView{}, err
		}
	} else {
		list, err := s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{JobID: sn.JobID, Until: sn.Time})
		if err != nil {
			return ChangesView{}, err
		}
		if len(list) == 0 {
			return ChangesView{}, fmt.Errorf("snapshot %s is the oldest of its job; give --against: %w", sn.ShortID, ErrNotFound)
		}
		older = list[0]
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r, cleanup, err := s.readRunner(ctx, fqdn)
	if err != nil {
		return ChangesView{}, err
	}
	defer cleanup()
	changes, stats, err := r.Diff(ctx, older.ID, sn.ID)
	if err != nil {
		return ChangesView{}, err
	}
	v := ChangesView{Snapshot: sn.ID, Against: older.ID, Only: names, Stats: stats}
	kept := changes[:0:0]
	for _, c := range changes {
		if len(marks) == 0 || marks[c.Modifier] {
			kept = append(kept, c)
		}
		switch c.Modifier {
		case "+":
			v.Added++
		case "-":
			v.Removed++
		case "M":
			v.Content++
		case "U":
			v.Metadata++
		case "T":
			v.Type++
		}
	}
	v.Total = len(kept)
	v.Changes, v.Page, v.Pages = page(kept, pageNo)
	return v, nil
}

// FoundIn is one snapshot's matches of a find.
type FoundIn struct {
	Snapshot string        `json:"snapshot"`
	ShortID  string        `json:"short_id"`
	Time     time.Time     `json:"time"`
	JobID    string        `json:"job_id,omitempty"`
	Matches  []restic.Node `json:"matches"`
	// With only=added or removed: the change, and the snapshot of the job before this one it is against. A match
	// removed is as it was in that snapshot, the last that held it.
	Change         string     `json:"change,omitempty"`
	Against        string     `json:"against,omitempty"`
	AgainstShortID string     `json:"against_short_id,omitempty"`
	AgainstTime    *time.Time `json:"against_time,omitempty"`
	// With only=added, a match in the job's oldest snapshot, which nothing is before: its first backup, or, when
	// older snapshots of the job are gone, the oldest kept, so it was added then or before.
	FirstBackup bool `json:"first_backup,omitempty"`
	OlderGone   bool `json:"older_gone,omitempty"`
}

// FindInput is what a find looks for: a name or a pattern, in one snapshot or all, with restic find's options.
// Oldest and Newest are days, YYYY-MM-DD, in Zone (the server's when empty): files modified from the start of Oldest
// to the end of Newest. Only, added or removed, shows where the matches were added or removed instead of every
// snapshot that holds them (changedIn).
type FindInput struct {
	Pattern, Snapshot    string
	IgnoreCase           bool
	Oldest, Newest, Zone string
	Only                 string
}

// findOptions checks a find's options and turns them into restic's: a day that is not one, a day after today, or an
// oldest after the newest is refused.
func (s *Server) findOptions(in FindInput) (restic.FindOptions, error) {
	o := restic.FindOptions{IgnoreCase: in.IgnoreCase}
	loc := time.Local
	if in.Zone != "" {
		l, err := time.LoadLocation(in.Zone)
		if err != nil {
			return o, &ValidationError{config.Problems{{Path: "tz", Message: "not a time zone, such as Europe/Copenhagen: " + in.Zone}}}
		}
		loc = l
	}
	today := s.now().In(loc).Format(time.DateOnly)
	day := func(path, v string) (time.Time, error) {
		if v == "" {
			return time.Time{}, nil
		}
		d, err := time.ParseInLocation(time.DateOnly, v, loc)
		if err != nil {
			return d, &ValidationError{config.Problems{{Path: path, Message: fmt.Sprintf("“%s” isn't a date: type it as YYYY-MM-DD, such as 2026-11-01.", v)}}}
		}
		if v > today {
			return d, &ValidationError{config.Problems{{Path: path, Message: v + " is after today: no file has been modified then yet."}}}
		}
		return d, nil
	}
	var err error
	if o.Oldest, err = day("oldest", in.Oldest); err != nil {
		return o, err
	}
	if o.Newest, err = day("newest", in.Newest); err != nil {
		return o, err
	}
	if in.Oldest != "" && in.Newest != "" && in.Oldest > in.Newest {
		return o, &ValidationError{config.Problems{{Path: "oldest", Message: fmt.Sprintf("From (%s) is after To (%s).", in.Oldest, in.Newest)}}}
	}
	if !o.Newest.IsZero() {
		o.Newest = o.Newest.AddDate(0, 0, 1).Add(-time.Second) // the end of the day
	}
	return o, nil
}

// Find looks for a file name pattern in all of a host's snapshots, newest first, or in one snapshot (spec §5.2).
func (s *Server) Find(ctx context.Context, fqdn string, in FindInput) ([]FoundIn, error) {
	pattern, snapshot := in.Pattern, in.Snapshot
	if strings.TrimSpace(pattern) == "" || len(pattern) > 1024 || strings.ContainsRune(pattern, 0) {
		return nil, &ValidationError{config.Problems{{Path: "pattern", Message: "give a file name or a pattern such as *.conf"}}}
	}
	opts, err := s.findOptions(in)
	if err != nil {
		return nil, err
	}
	switch {
	case in.Only != "" && in.Only != "added" && in.Only != "removed":
		return nil, &ValidationError{config.Problems{{Path: "only", Message: fmt.Sprintf("%q is not added or removed", in.Only)}}}
	case in.Only != "" && snapshot != "":
		return nil, &ValidationError{config.Problems{{Path: "only", Message: "added or removed compares each snapshot of a job with the one before it, so it looks in all of them, not in one"}}}
	case in.Only != "" && (in.Oldest != "" || in.Newest != ""):
		return nil, &ValidationError{config.Problems{{Path: "only", Message: "added or removed compares whole snapshots, so it takes no From or To"}}}
	}
	if _, err := s.st.Q().GetHost(ctx, fqdn); err != nil {
		return nil, fmt.Errorf("host %s: %w", fqdn, err)
	}
	var only []string
	if snapshot != "" {
		sn, err := s.snapshot(ctx, fqdn, snapshot)
		if err != nil {
			return nil, err
		}
		only = []string{sn.ID}
	}
	fctx, cancel := context.WithTimeout(ctx, findTimeout)
	defer cancel()
	r, cleanup, err := s.readRunner(fctx, fqdn)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	// Added or removed compares snapshots by what restic find saw in them, so only the ones in the repository while it
	// ran count: they are read before and after it, and the find runs again if they changed meanwhile.
	var found []restic.Found
	var searched map[string]bool
	var list []store.Snapshot // the catalogue, which for added or removed holds what the find searched
	var after []restic.Snapshot
	var afterAt time.Time
	for try := 1; ; try++ {
		var before []restic.Snapshot
		if in.Only != "" {
			before, err = r.Snapshots(fctx)
		}
		if err == nil {
			found, err = r.Find(fctx, pattern, opts, only...)
		}
		if err == nil && in.Only != "" {
			afterAt = s.now()
			after, err = r.Snapshots(fctx)
		}
		if errors.Is(fctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("find stopped after %s; narrow the pattern: %w", findTimeout, ErrTimeout)
		}
		if err != nil {
			return nil, err
		}
		if in.Only == "" {
			break
		}
		if searched = sameSnapshots(before, after); searched != nil {
			// The gone ones too: they say whether a job's oldest snapshot is its first.
			if list, err = s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{WithGone: true}); err != nil {
				return nil, err
			}
			// The catalogue can be behind the repository just read: a backup it has not read yet, or a snapshot back after
			// its tombstone, which would take no part and make a false addition. It is brought to that listing first, as
			// a refresh would, so the comparisons and the links to them use the snapshots the find searched. A refresh
			// newer than the listing is kept instead, and the find runs again if the two still differ.
			if !catalogued(list, searched) {
				if err := s.syncCatalogue(ctx, fqdn, after, afterAt); err != nil {
					return nil, err
				}
				if list, err = s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{WithGone: true}); err != nil {
					return nil, err
				}
			}
			if catalogued(list, searched) {
				break
			}
		}
		if try == 3 {
			return nil, fmt.Errorf("the repository's snapshots changed during each of 3 finds; try again: %w", ErrConflict)
		}
	}
	if in.Only == "" {
		if list, err = s.st.Q().ListSnapshots(ctx, fqdn, store.SnapshotFilter{}); err != nil {
			return nil, err
		}
	}
	byID := map[string]store.Snapshot{}
	for _, sn := range list {
		byID[sn.ID] = sn
	}
	out := []FoundIn{}
	for _, f := range found {
		sn, ok := byID[f.Snapshot]
		if !ok {
			sn.ShortID = f.Snapshot[:min(8, len(f.Snapshot))] // newer than the catalogue
		}
		out = append(out, FoundIn{Snapshot: f.Snapshot, ShortID: sn.ShortID, Time: sn.Time, JobID: sn.JobID, Matches: f.Matches})
	}
	if in.Only != "" {
		return changedIn(out, list, searched, in.Only), nil
	}
	return out, nil
}

// sameSnapshots is the set of snapshot IDs in both lists, or nil when they differ.
func sameSnapshots(a, b []restic.Snapshot) map[string]bool {
	if len(a) != len(b) {
		return nil
	}
	ids := map[string]bool{}
	for _, sn := range a {
		ids[sn.ID] = true
	}
	for _, sn := range b {
		if !ids[sn.ID] {
			return nil
		}
	}
	return ids
}

// catalogued says whether the catalogue holds what a listing of the repository held: each listed snapshot, and no
// other that is not gone.
func catalogued(list []store.Snapshot, listed map[string]bool) bool {
	live := 0
	for _, sn := range list {
		if sn.GoneAt == nil {
			if !listed[sn.ID] {
				return false
			}
			live++
		}
	}
	return live == len(listed)
}

// changedIn turns a find's matches into where they were added or removed (spec §5.2): each snapshot of a job against
// the one before it, by path. Only the catalogue's snapshots that the find searched take part: in the catalogue, not
// gone, and in the repository while it ran (searched). The one before is the one Changes compares with: the newest
// with an earlier time, and of those at that time the first by ID, as ListSnapshots orders them. A match in a
// snapshot with none before it counts as added there, marked FirstBackup, or OlderGone when the job had snapshots
// before it that are gone. Snapshots of no job are left out. Newest first.
func changedIn(found []FoundIn, snaps []store.Snapshot, searched map[string]bool, only string) []FoundIn {
	matches := map[string][]restic.Node{}
	for _, f := range found {
		matches[f.Snapshot] = f.Matches
	}
	jobs := map[string][]store.Snapshot{}
	var others []store.Snapshot // the job's snapshots that take no part: gone, or not searched
	for _, sn := range snaps {
		switch {
		case sn.JobID == "":
		case sn.GoneAt == nil && searched[sn.ID]:
			jobs[sn.JobID] = append(jobs[sn.JobID], sn)
		default:
			others = append(others, sn)
		}
	}
	olderGone := func(sn store.Snapshot) bool {
		for _, o := range others {
			if o.JobID == sn.JobID && o.Time.Before(sn.Time) {
				return true
			}
		}
		return false
	}
	without := func(a, b []restic.Node) []restic.Node { // what a holds and b does not
		in := map[string]bool{}
		for _, n := range b {
			in[n.Path] = true
		}
		var out []restic.Node
		for _, n := range a {
			if !in[n.Path] {
				out = append(out, n)
			}
		}
		return out
	}
	out := []FoundIn{}
	for _, list := range jobs {
		sort.Slice(list, func(i, j int) bool {
			if !list[i].Time.Equal(list[j].Time) {
				return list[i].Time.Before(list[j].Time)
			}
			return list[i].ID < list[j].ID
		})
		for i, sn := range list {
			j := i - 1
			for j >= 0 && !list[j].Time.Before(sn.Time) { // the same time is not before, as in Changes
				j--
			}
			if j < 0 {
				if only == "added" && len(matches[sn.ID]) > 0 {
					gone := olderGone(sn)
					out = append(out, FoundIn{Snapshot: sn.ID, ShortID: sn.ShortID, Time: sn.Time, JobID: sn.JobID, Change: only,
						Matches: matches[sn.ID], FirstBackup: !gone, OlderGone: gone})
				}
				continue
			}
			for j > 0 && list[j-1].Time.Equal(list[j].Time) {
				j--
			}
			before := list[j]
			got := without(matches[sn.ID], matches[before.ID])
			if only == "removed" {
				got = without(matches[before.ID], matches[sn.ID])
			}
			if len(got) == 0 {
				continue
			}
			t := before.Time
			out = append(out, FoundIn{Snapshot: sn.ID, ShortID: sn.ShortID, Time: sn.Time, JobID: sn.JobID, Change: only, Matches: got,
				Against: before.ID, AgainstShortID: before.ShortID, AgainstTime: &t})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Time.Equal(out[j].Time) {
			return out[i].Time.After(out[j].Time)
		}
		return out[i].Snapshot < out[j].Snapshot
	})
	return out
}

// Acknowledged is what AcknowledgeOutside cleared.
type Acknowledged struct {
	Snapshots int `json:"snapshots"` // disappeared snapshots; their tombstones stay, and stay searchable
	Keys      int `json:"keys"`      // repository keys added outside Holdfast, now accepted as known
}

// AcknowledgeOutside clears a host's red banners after an admin has looked into them (decision 032).
func (s *Server) AcknowledgeOutside(ctx context.Context, a Actor, fqdn string) (Acknowledged, error) {
	if _, err := s.st.Q().GetHost(ctx, fqdn); err != nil {
		return Acknowledged{}, fmt.Errorf("host %s: %w", fqdn, err)
	}
	var got Acknowledged
	err := s.st.InTx(ctx, func(q *store.Q) error {
		var err error
		if got.Snapshots, err = q.AcknowledgeDisappeared(ctx, fqdn, s.now()); err != nil {
			return err
		}
		if got.Keys, err = q.AcknowledgeRepositoryKeys(ctx, fqdn); err != nil {
			return err
		}
		if got.Snapshots == 0 && got.Keys == 0 {
			return nil
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "host.outside_changes_acknowledged", FQDN: fqdn,
			Detail: map[string]any{"snapshots": got.Snapshots, "keys": got.Keys}})
	})
	return got, err
}

// ErrTimeout is returned as 504 when a read ran out of time.
var ErrTimeout = errors.New("timed out")
