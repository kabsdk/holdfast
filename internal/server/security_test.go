package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kabsdk/holdfast/internal/config"
	"github.com/kabsdk/holdfast/internal/proto"
	"github.com/kabsdk/holdfast/internal/server/storage"
	"github.com/kabsdk/holdfast/internal/server/store"
)

// Decision 061: what Holdfast already promised, enforced. These tests use restic stand-ins; test/e2e runs the same
// against real restic and MinIO.

// retentionHost adds web01 with one policy that keeps the newest snapshot, and A, B and C from its agent: the daily
// run forgets A and B (retentionRestic's "keep the newest 1"). D is the hand-made one.
func retentionHost(t *testing.T, s *Server) (fqdn string) {
	t.Helper()
	ctx := context.Background()
	fqdn = "web01.example.com"
	j := job("/srv")
	j.Retention = config.Retention{KeepLast: 1}
	if _, err := s.AddHost(ctx, root, AddHostInput{FQDN: fqdn, JobID: "data", Job: j, Accept: []string{"R101", "R104"}}); err != nil {
		t.Fatal(err)
	}
	q := s.st.Q()
	var rows []store.Snapshot
	for i, id := range []string{snapA, snapB, snapC, snapD} {
		rows = append(rows, store.Snapshot{FQDN: fqdn, ID: id, ShortID: id[:8], Time: time.Now().Add(-time.Duration(4-i) * 24 * time.Hour), JobID: "data"})
		if id != snapD {
			if _, err := q.InsertEvent(ctx, store.Event{FQDN: fqdn, ID: "ev-" + id[:4], Kind: "backup", JobID: "data", Status: "success", SnapshotID: id,
				Started: time.Now(), Finished: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, _, err := q.SyncSnapshots(ctx, fqdn, rows, time.Now()); err != nil {
		t.Fatal(err)
	}
	return fqdn
}

func resticLog(t *testing.T, log string) string {
	t.Helper()
	b, _ := os.ReadFile(log)
	return string(b)
}

func audited(t *testing.T, s *Server, fqdn, action string) []store.AuditEntry {
	t.Helper()
	all, err := s.st.Q().ListAudit(context.Background(), fqdn, 500)
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(all, func(e store.AuditEntry) bool { return e.Action != action })
}

// A run that prunes starts only on storage that passes its contract test now, and on a repository whose check passes:
// otherwise nothing is forgotten. A test that cannot finish fails its checks, so it stops the run too. Delete now
// prunes nothing, and is not held.
func TestRunsNeedSoundStorageAndRepository(t *testing.T) {
	p := &testProber{}
	s := newTestServerWith(t, func(d *Deps) { d.Prober = p })
	bin, log, dir := retentionRestic(t)
	s.set.ResticBin = bin
	ctx := context.Background()
	fqdn := retentionHost(t, s)
	run := func() store.MaintenanceRun {
		t.Helper()
		started, err := s.RunRetention(ctx, root, fqdn)
		if err != nil {
			t.Fatal(err)
		}
		return waitRunDone(t, s, fqdn, started.Run)
	}

	// Versioning off: the storage test fails B008, and nothing is forgotten.
	p.fail("B008")
	r := run()
	if r.Status != "failed" || len(r.Forgotten) != 0 || r.Pruned || !strings.Contains(r.Error, "B008") || !strings.Contains(r.Error, "nothing was forgotten") {
		t.Fatalf("a run on storage that fails its contract: %+v", r)
	}
	if strings.Contains(resticLog(t, log), "forget -- ") {
		t.Fatalf("restic forget ran on storage that failed its contract:\n%s", resticLog(t, log))
	}
	if b := audited(t, s, fqdn, "repository.prune_blocked"); len(b) != 1 || !slices.Contains(b[0].Detail["storage"].([]any), any("B008")) {
		t.Fatalf("the blocked run is audited with its codes: %+v", b)
	}
	if h, _ := s.st.Q().GetHost(ctx, fqdn); h.Storage == nil || h.Storage.OK() {
		t.Fatal("the run's storage test is recorded, as the daily one is")
	}

	// A test that could not finish (the maintenance key cannot write, so the version tests never ran) stops it too.
	p.fail("B004")
	if r := run(); r.Status != "failed" || len(r.Forgotten) != 0 || !strings.Contains(r.Error, "B004") {
		t.Fatalf("a run on storage whose test could not finish: %+v", r)
	}

	// The storage passes; the repository check does not: still nothing is forgotten.
	p.fail()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dir, "check-exit"), []byte("1"), 0o644))
	if r := run(); r.Status != "failed" || len(r.Forgotten) != 0 || !strings.Contains(r.Error, "check failed, so nothing was forgotten or pruned") {
		t.Fatalf("a run on a repository whose check fails: %+v", r)
	}
	if strings.Contains(resticLog(t, log), "forget -- ") {
		t.Fatalf("restic forget ran on a repository whose check failed:\n%s", resticLog(t, log))
	}
	if h, _ := s.st.Q().GetHost(ctx, fqdn); h.PruneNeeded {
		t.Fatal("nothing was forgotten, so no prune is due")
	}

	// Both sound: the check, then the forget, then the prune.
	must(os.WriteFile(filepath.Join(dir, "check-exit"), []byte("0"), 0o644))
	if r := run(); r.Status != "success" || !slices.Equal(r.Forgotten, []string{snapA, snapB}) || !r.Pruned {
		t.Fatalf("a run on sound storage and repository: %+v", r)
	}
	l := resticLog(t, log)
	check, forget, prune := strings.LastIndex(l, "10m0s check\n"), strings.Index(l, "forget -- "+snapA+" "+snapB), strings.LastIndex(l, "10m0s prune\n")
	if check < 0 || forget < check || prune < forget {
		t.Fatalf("the check must come before the forget, and the forget before the prune:\n%s", l)
	}

	// Delete now prunes nothing, so a failing storage test does not hold it.
	p.fail("B008")
	del, err := s.DeleteSnapshot(ctx, root, fqdn, snapC[:8], DeleteSnapshotInput{Now: true, Confirm: "web01", Message: "a password in it"})
	if err != nil {
		t.Fatal(err)
	}
	if r := waitRunDone(t, s, fqdn, del.Run); r.Status != "success" || !slices.Equal(r.Forgotten, []string{snapC}) || r.Pruned {
		t.Fatalf("Delete now: %+v", r)
	}

	// Prune now always says why.
	var ve *ValidationError
	if _, err := s.PruneNow(ctx, root, fqdn, PruneNowInput{Confirm: "web01", Message: " "}); !errors.As(err, &ve) || ve.Problems[0].Path != "message" {
		t.Fatalf("Prune now without a reason: %v", err)
	}
}

// A run whose request cannot be audited does not start, and leaves the host free.
func TestRunNotStartedWithoutItsAudit(t *testing.T) {
	s := newTestServer(t)
	bin, log, _ := retentionRestic(t)
	s.set.ResticBin = bin
	ctx := context.Background()
	fqdn := retentionHost(t, s)
	if _, err := s.st.Pool().Exec(ctx, `CREATE FUNCTION audit_full() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN IF NEW.action IN ('retention.run_requested', 'retention.prune_now', 'snapshot.delete_now') THEN RAISE EXCEPTION 'the audit log refuses'; END IF; RETURN NEW; END $$;
		CREATE TRIGGER audit_full BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION audit_full()`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunRetention(ctx, root, fqdn); err == nil {
		t.Fatal("Run retention now started without its audit entry")
	}
	if _, err := s.PruneNow(ctx, root, fqdn, PruneNowInput{Confirm: "web01", Message: "disk full"}); err == nil {
		t.Fatal("Prune now started without its audit entry")
	}
	if _, err := s.DeleteSnapshot(ctx, root, fqdn, snapC[:8], DeleteSnapshotInput{Now: true, Confirm: "web01", Message: "a password in it"}); err == nil {
		t.Fatal("Delete now started without its audit entry")
	}
	if s.maintBusy.isBusy(fqdn) {
		t.Fatal("a run that did not start holds the host")
	}
	if runs, _ := s.st.Q().ListMaintenanceRuns(ctx, fqdn, 100); len(runs) != 0 {
		t.Fatalf("runs that did not start are on record: %+v", runs)
	}
	if sn, _ := s.st.Q().GetSnapshot(ctx, fqdn, snapC); sn.DeletionReason != "" {
		t.Fatalf("a Delete now that did not start left its reason on the snapshot: %+v", sn)
	}
	time.Sleep(200 * time.Millisecond) // no worker started, so none can call restic late
	if strings.Contains(resticLog(t, log), "forget") {
		t.Fatalf("restic ran for a run that did not start:\n%s", resticLog(t, log))
	}
	// The host is free: once the audit log takes it, the run starts.
	if _, err := s.st.Pool().Exec(ctx, `DROP TRIGGER audit_full ON audit_log`); err != nil {
		t.Fatal(err)
	}
	started, err := s.RunRetention(ctx, root, fqdn)
	if err != nil {
		t.Fatal(err)
	}
	if r := waitRunDone(t, s, fqdn, started.Run); r.Status != "success" {
		t.Fatalf("the run after: %+v", r)
	}
}

// keysRestic answers restic's key commands from a directory of keys, each a file named by its ID that holds its
// password: "current" is the key whose password RESTIC_PASSWORD_FILE holds. key add fails while key-add-fails exists.
func keysRestic(t *testing.T) (bin, dir string) {
	dir = t.TempDir()
	script := `#!/bin/sh
D=` + dir + `
echo "ARGS $*" >> $D/log
pw=$(cat "$RESTIC_PASSWORD_FILE" 2>/dev/null)
idof() { printf %s "$1" | sha256sum | cut -c1-64; }
case "$*" in
*"cat config"*) [ -d $D/keys ] && exit 0; exit 10 ;;
*"key list --json"*)
  printf '['; sep=''
  for f in $D/keys/*; do id=$(basename $f); cur=false; [ "$(cat $f)" = "$pw" ] && cur=true
    printf '%s{"id":"%s","current":%s}' "$sep" "$id" "$cur"; sep=','; done
  echo ']'; exit 0 ;;
*"key add --new-password-file "*)
  [ -e $D/key-add-fails ] && { echo "Fatal: unable to create lock in backend: repository is already locked" >&2; exit 1; }
  f=${*##*--new-password-file }; np=$(cat "$f"); printf %s "$np" > $D/keys/$(idof "$np"); exit 0 ;;
*"key remove -- "*) id=${*##*key remove -- }; [ "$(cat $D/keys/$id)" = "$pw" ] && exit 1; rm -f $D/keys/$id; exit 0 ;;
*init*) mkdir -p $D/keys; printf %s "$pw" > $D/keys/$(idof "$pw"); exit 0 ;;
esac
exit 0
`
	bin = filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func repoKeys(t *testing.T, dir string) []string {
	t.Helper()
	ents, _ := os.ReadDir(filepath.Join(dir, "keys"))
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func enrolledHost(t *testing.T, s *Server, fqdn string) {
	t.Helper()
	ctx := context.Background()
	res, err := s.AddHost(ctx, root, AddHostInput{FQDN: fqdn, JobID: "data", Job: job("/srv")})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(ctx, proto.EnrollRequest{FQDN: fqdn, Code: res.Enrollment.Code}, certOf(fqdn)); err != nil {
		t.Fatal(err)
	}
}

func problemOf(t *testing.T, s *Server, fqdn, code string) *Problem {
	t.Helper()
	v, err := s.Host(context.Background(), fqdn)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range v.Problems {
		if p.Code == code {
			return &p
		}
	}
	return nil
}

// A rotation cuts the host off at once, even while a forget or prune holds its repository; the server then sets the
// new password by itself, and only then can the host enroll again.
func TestRotateCutsOffFirst(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	s := newTestServerWith(t, func(d *Deps) { d.Now = clock.Now })
	bin, dir := keysRestic(t)
	s.set.ResticBin = bin
	ctx := context.Background()
	const fqdn = "web01.example.com"
	enrolledHost(t, s, fqdn)
	before := repoKeys(t, dir)
	if len(before) != 1 {
		t.Fatalf("the repository's keys: %v", before)
	}

	if !s.maintBusy.acquire(fqdn) { // a prune runs
		t.Fatal("the host is busy already")
	}
	res, err := s.RotateHost(ctx, root, fqdn, RotateInput{Message: "INC-1: suspected compromise"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Revoked || !res.Pending || res.Enrollment != nil || res.NewKey != "" || !strings.Contains(res.Warning, "forget or prune") {
		t.Fatalf("a rotation while a prune runs: %+v", res)
	}
	if _, err := s.st.Q().AgentByCertificate(ctx, certOf(fqdn)); err == nil {
		t.Fatal("the agent's certificate still works")
	}
	h, _ := s.st.Q().GetHost(ctx, fqdn)
	if h.State != "awaiting_enrollment" || h.Rotation == nil || h.Rotation.RequestedBy != root.Name {
		t.Fatalf("the host after the revocation: %s %+v", h.State, h.Rotation)
	}
	if _, err := s.IssueEnrollmentCode(ctx, root, fqdn); !errors.Is(err, ErrConflict) {
		t.Fatalf("an enrollment code before the new password is set: %v", err)
	}
	if p := problemOf(t, s, fqdn, "rotation"); p == nil || p.Severity != "warning" || problemOf(t, s, fqdn, "enroll") != nil {
		t.Fatalf("the host's problems while the password waits: %+v", p)
	}
	if !slices.Equal(repoKeys(t, dir), before) {
		t.Fatal("the repository's keys changed while the prune held it")
	}

	// While the prune runs, the server waits; once it is done, it sets the password by itself.
	s.rotationDue(ctx)
	if h, _ := s.st.Q().GetHost(ctx, fqdn); h.Rotation == nil {
		t.Fatal("the password was set while the prune ran")
	}
	s.maintBusy.release(fqdn)
	s.rotationDue(ctx)
	waitFor(t, "the new password", func() bool { h, _ := s.st.Q().GetHost(ctx, fqdn); return h.Rotation == nil })
	waitFor(t, "the host to be free", func() bool { return !s.maintBusy.isBusy(fqdn) })
	after := repoKeys(t, dir)
	if len(after) != 1 || after[0] == before[0] {
		t.Fatalf("the repository's keys after the rotation: %v, before %v", after, before)
	}
	rot := audited(t, s, fqdn, "host.rotated")
	if len(rot) != 1 || rot[0].Actor != systemActor.Name || rot[0].Detail["requested_by"] != root.Name || rot[0].Detail["message"] != "INC-1: suspected compromise" {
		t.Fatalf("the rotation's audit entry: %+v", rot)
	}
	if rev := audited(t, s, fqdn, "agent.revoked"); len(rev) != 1 || rev[0].Actor != root.Name {
		t.Fatalf("the revocation's audit entry: %+v", rev)
	}
	if problemOf(t, s, fqdn, "rotation") != nil {
		t.Fatal("a rotation problem after the rotation is done")
	}

	// Now the host can enroll again, with a new certificate; the old one stays revoked.
	e, err := s.IssueEnrollmentCode(ctx, root, fqdn)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Enroll(ctx, proto.EnrollRequest{FQDN: fqdn, Code: e.Code}, creds2(fqdn)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.st.Q().AgentByCertificate(ctx, certOf(fqdn)); err == nil {
		t.Fatal("the old certificate works again")
	}
}

func creds2(fqdn string) string { return certOf("rebuilt " + fqdn) }

// A rotation whose password step fails leaves the host cut off, with no code and the error on the host page. Asking
// again, or the server by itself after rotationRetry, finishes it, and the old certificate never comes back.
func TestRotationResumesAfterAFailure(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	s := newTestServerWith(t, func(d *Deps) { d.Now = clock.Now })
	bin, dir := keysRestic(t)
	s.set.ResticBin = bin
	ctx := context.Background()
	const fqdn = "web01.example.com"
	enrolledHost(t, s, fqdn)
	before := repoKeys(t, dir)
	fails := filepath.Join(dir, "key-add-fails")
	if err := os.WriteFile(fails, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := s.RotateHost(ctx, root, fqdn, RotateInput{Message: "INC-2"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Revoked || !res.Pending || res.Enrollment != nil || !strings.Contains(res.Warning, "could not be set yet") || !strings.Contains(res.Error, "already locked") {
		t.Fatalf("a rotation whose password step fails: %+v", res)
	}
	if p := problemOf(t, s, fqdn, "rotation"); p == nil || p.Severity != "error" || !strings.Contains(p.Message, "failed") {
		t.Fatalf("the failure shows on the host: %+v", p)
	}
	// Asked again while it still fails: still cut off, nothing changed in the repository.
	if res, err := s.RotateHost(ctx, root, fqdn, RotateInput{Message: "INC-2, again"}); err != nil || !res.Pending {
		t.Fatalf("the second rotation: %+v %v", res, err)
	}
	if _, err := s.IssueEnrollmentCode(ctx, root, fqdn); !errors.Is(err, ErrConflict) {
		t.Fatalf("an enrollment code while the password is not set: %v", err)
	}
	if !slices.Equal(repoKeys(t, dir), before) {
		t.Fatalf("a failed rotation left keys behind: %v", repoKeys(t, dir))
	}

	// The server waits rotationRetry after a failed try, then sets it by itself.
	if err := os.Remove(fails); err != nil {
		t.Fatal(err)
	}
	s.rotationDue(ctx)
	time.Sleep(100 * time.Millisecond)
	if h, _ := s.st.Q().GetHost(ctx, fqdn); h.Rotation == nil {
		t.Fatal("tried again before rotationRetry")
	}
	clock.Add(rotationRetry + time.Minute)
	s.rotationDue(ctx)
	waitFor(t, "the new password", func() bool { h, _ := s.st.Q().GetHost(ctx, fqdn); return h.Rotation == nil })
	waitFor(t, "the host to be free", func() bool { return !s.maintBusy.isBusy(fqdn) })
	if after := repoKeys(t, dir); len(after) != 1 || after[0] == before[0] {
		t.Fatalf("the keys after the rotation: %v", after)
	}
	if rot := audited(t, s, fqdn, "host.rotated"); len(rot) != 1 || rot[0].Detail["message"] != "INC-2, again" {
		t.Fatalf("the rotation's audit entry has the newest reason: %+v", rot)
	}
	if _, err := s.st.Q().AgentByCertificate(ctx, certOf(fqdn)); err == nil {
		t.Fatal("the old certificate works again")
	}
	if _, err := s.IssueEnrollmentCode(ctx, root, fqdn); err != nil {
		t.Fatal(err)
	}
}

// The plain case stays as it was: nothing runs on the host, so the rotation is done at once, with its code.
func TestRotateAtOnce(t *testing.T) {
	s := newTestServer(t)
	bin, dir := keysRestic(t)
	s.set.ResticBin = bin
	ctx := context.Background()
	const fqdn = "web01.example.com"
	enrolledHost(t, s, fqdn)
	before := repoKeys(t, dir)
	res, err := s.RotateHost(ctx, root, fqdn, RotateInput{Message: "INC-3"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Revoked || res.Pending || res.Enrollment == nil || res.Enrollment.Code == "" || res.NewKey == "" || res.Warning != "" ||
		!slices.Equal(res.RemovedKeys, before) {
		t.Fatalf("a rotation with the repository free: %+v", res)
	}
	if h, _ := s.st.Q().GetHost(ctx, fqdn); h.Rotation != nil || h.RepoKeyRetiring != "" || s.maintBusy.isBusy(fqdn) {
		t.Fatalf("the host after the rotation: %+v", h.Rotation)
	}
	if rot := audited(t, s, fqdn, "host.rotated"); len(rot) != 1 || rot[0].Actor != root.Name || rot[0].Detail["requested_by"] != nil {
		t.Fatalf("the rotation's audit entry: %+v", rot)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("waited 10s for %s", what)
}

// After a compromise, the host is cut off first and rolled back after: a rollback to a time before the rotation brings
// back what a forged snapshot made the daily run forget, and leaves keys/ as it is, so the old password's key does not
// come back and today's password still opens the repository. The run plans again with the rotation as it is when it
// starts, so a rotation between the preview and the run is kept too.
func TestRollbackPastARotation(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	b := &storage.MemBucket{}
	s := newTestServerWith(t, func(d *Deps) { d.Bucket, d.Now = b, func() time.Time { return now } })
	ctx := context.Background()
	const fqdn = "web01.example.com"
	if _, err := s.AddHost(ctx, root, AddHostInput{FQDN: fqdn, JobID: "data", Job: job("/srv")}); err != nil {
		t.Fatal(err)
	}
	if err := s.st.Q().RecordStorageCheck(ctx, fqdn, storage.Report{CheckedAt: now, Findings: []storage.Finding{}, NoncurrentDays: 30}); err != nil {
		t.Fatal(err)
	}
	day := func(d int) time.Time { return now.AddDate(0, 0, -d) }
	p := storage.Prefix(fqdn) + "/"
	b.Objects = map[string][]storage.ObjectVersion{
		p + "config":             {{Key: p + "config", VersionID: "c1", LastModified: day(10)}},
		p + "keys/old":           {{Key: p + "keys/old", VersionID: "o1", LastModified: day(10)}, {Key: p + "keys/old", VersionID: "o2", LastModified: day(1), IsDeleteMarker: true}},
		p + "keys/new":           {{Key: p + "keys/new", VersionID: "n1", LastModified: day(1)}},
		p + "snapshots/" + snapA: {{Key: p + "snapshots/" + snapA, VersionID: "a1", LastModified: day(9)}, {Key: p + "snapshots/" + snapA, VersionID: "a2", LastModified: day(5), IsDeleteMarker: true}},
	}

	// Before the rotation is on record, keys/ would be rolled back with the rest.
	pre, err := s.RollbackPreviewFor(ctx, fqdn, day(6))
	if err != nil || pre.Refused != "" || pre.KeysKept || pre.BringBack["keys"] != 1 || pre.SetAside["keys"] != 1 {
		t.Fatalf("a rollback with no rotation since: %+v %v", pre, err)
	}
	// The rotation lands between the preview and the run.
	if _, err := s.st.Pool().Exec(ctx, `INSERT INTO audit_log (at, actor, source, action, fqdn) VALUES ($1, 'local:root', 'cli', 'host.rotated', $2)`, day(1), fqdn); err != nil {
		t.Fatal(err)
	}
	pre, err = s.RollbackPreviewFor(ctx, fqdn, day(6))
	if err != nil || pre.Refused != "" || !pre.KeysKept || !slices.Equal(pre.SnapshotsBack, []string{snapA}) || pre.BringBack["keys"] != 0 || pre.SetAside["keys"] != 0 {
		t.Fatalf("a rollback past the rotation: %+v %v", pre, err)
	}
	if pts, err := s.RollbackPointsFor(ctx, fqdn); err != nil || !pts.Oldest.Equal(day(30)) {
		t.Fatalf("the rotation no longer bounds how far back: %+v %v", pts, err)
	}

	// The run does what the preview says: the snapshot comes back, and keys/ is not touched.
	r, err := s.Rollback(ctx, root, fqdn, RollbackInput{To: day(6), Confirm: fqdn, Message: "INC-1: forged snapshots"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the rollback", func() bool {
		list, _ := s.st.Q().ListRollbacks(ctx, fqdn, 5)
		return len(list) > 0 && list[0].ID == r.ID && list[0].Status != "running"
	})
	if list, _ := s.st.Q().ListRollbacks(ctx, fqdn, 5); list[0].Status != "success" || list[0].BroughtBack != 1 || list[0].SetAside != 0 {
		t.Fatalf("the rollback: %+v", list[0])
	}
	if !slices.Equal(b.Copies, []string{p + "snapshots/" + snapA + "@a1"}) || len(b.Markers) != 0 {
		t.Fatalf("what the rollback did: copies %v, markers %v; keys/ must stay as it is", b.Copies, b.Markers)
	}

	// After the rotation, keys/ is rolled back as everything else.
	after, err := s.RollbackPreviewFor(ctx, fqdn, now.Add(-time.Hour))
	if err != nil || after.Refused != "" || after.KeysKept {
		t.Fatalf("a rollback after the rotation: %+v %v", after, err)
	}
}
