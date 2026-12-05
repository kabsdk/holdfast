package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/chromedp/chromedp"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// M5:
//   - the escrow file decrypts with the age key and opens the repository with plain restic;
//   - the repository's size, with S3's old versions;
//   - rotate, then a backup with the new password, after enrolling again;
//   - decommission, with its wait and its cancellation.

type escrowFile struct {
	Format             string `json:"format"`
	FQDN               string `json:"fqdn"`
	Repository         string `json:"repository"`
	RepoPassword       string `json:"repo_password"`
	CredentialsVersion int    `json:"credentials_version"`
}

// s3 is a client with MinIO's root, as the storage admin has.
func s3(t *testing.T) *minio.Client {
	t.Helper()
	u, _ := url.Parse(s3Endpoint)
	c, err := minio.New(u.Host, &minio.Options{Creds: credentials.NewStaticV4(s3User, s3Pass, ""), Secure: u.Scheme == "https", Region: "us-east-1"})
	must(t, err)
	return c
}

// escrowFile reads escrow/<fqdn>.age from the bucket and decrypts it with the offline key, as someone
// recovering would.
func (e *env) escrowFile(fqdn string) escrowFile {
	e.t.Helper()
	o, err := s3(e.t).GetObject(context.Background(), e.bucket, "escrow/"+fqdn+".age", minio.GetObjectOptions{})
	must(e.t, err)
	defer o.Close()
	raw, err := io.ReadAll(o)
	must(e.t, err)
	r, err := age.Decrypt(bytes.NewReader(raw), e.escrowKey)
	if err != nil {
		e.t.Fatalf("the escrow file does not decrypt with the age key: %v", err)
	}
	var f escrowFile
	b, _ := io.ReadAll(r)
	must(e.t, json.Unmarshal(b, &f))
	return f
}

// objects counts the current objects and all versions under a prefix.
func (e *env) objects(prefix string) (current, versions int) {
	e.t.Helper()
	c := s3(e.t)
	for o := range c.ListObjects(context.Background(), e.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		must(e.t, o.Err)
		current++
	}
	for o := range c.ListObjects(context.Background(), e.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
		must(e.t, o.Err)
		if !o.IsDeleteMarker {
			versions++
		}
	}
	return current, versions
}

func hasProblem(h hostView, code string) bool {
	return slices.ContainsFunc(h.Problems, func(p problem) bool { return p.Code == code })
}

func TestEscrowSizeAndRotate(t *testing.T) {
	ctx := context.Background()
	src := smallSource(t)
	e := newEnv(t)
	const fqdn = "esc01.example.com"
	a := e.startAgent(fqdn, e.addHost(fqdn, "data", "--path", src, "--daily", "02:00"))
	e.waitProgress(fqdn, "first_backup_done", 2*time.Minute)

	// The escrow file, written at host add, opens the repository with plain restic and the offline key.
	f := e.escrowFile(fqdn)
	if f.FQDN != fqdn || f.Format != "holdfast-escrow-1" || f.RepoPassword == "" || !strings.HasSuffix(f.Repository, "/repos/"+fqdn) {
		t.Fatalf("escrow file: %+v", f)
	}
	old := e.resticFor(escrowHost{Repository: f.Repository, RepoPassword: f.RepoPassword})
	if n := snapshots(t, old); n != 1 {
		t.Fatalf("the escrowed password opens the repository with %d snapshots, want 1", n)
	}
	if h := e.host(fqdn); !h.Escrow.Current || hasProblem(h, "escrow") {
		t.Fatalf("escrow on the host page: %+v %+v", h.Escrow, h.Problems)
	}
	if m := metrics(t, e.url+"/metrics"); m[`holdfast_escrow_current{host="`+fqdn+`"}`] != 1 || m["holdfast_escrow_configured"] != 1 {
		t.Fatal("the escrow metrics are missing")
	}

	// The daily listing measures the repository at the first maintenance pass.
	waitFor(t, "the repository's size", 3*time.Minute, func() bool {
		s := e.host(fqdn).Size
		return s != nil && s.Current > 0 && s.Objects > 0
	})
	if m := metrics(t, e.url+"/metrics"); m[`holdfast_repository_bytes{host="`+fqdn+`",versions="current"}`] <= 0 {
		t.Fatal("the size metric is missing")
	}
	// Each job's size, measured with the repository's once the first backup is there: what restic stats --mode
	// raw-data says of the job's snapshots, no more than the repository holds.
	waitFor(t, "the job's stored size", 3*time.Minute, func() bool {
		h := e.host(fqdn)
		return len(h.Jobs) == 1 && h.Jobs[0].Stored != nil && h.Jobs[0].Stored.Bytes > 0
	})
	want, err := old.Stored(ctx, "job=data")
	must(t, err)
	if h := e.host(fqdn); h.Jobs[0].Stored.Bytes != want.TotalSize || want.TotalSize > h.Size.Current {
		t.Fatalf("the job's stored size is %d; restic says %d, and the repository holds %d", h.Jobs[0].Stored.Bytes, want.TotalSize, h.Size.Current)
	}

	// Rotate: a new password, the old one gone, the token revoked, a new code.
	var rot struct {
		Revoked            bool     `json:"revoked"`
		Pending            bool     `json:"pending"`
		CredentialsVersion int      `json:"credentials_version"`
		NewKey             string   `json:"new_key"`
		RemovedKeys        []string `json:"removed_keys"`
		Escrowed           bool     `json:"escrowed"`
		Warning            string   `json:"warning"`
		Enrollment         struct {
			Code string `json:"code"`
		} `json:"enrollment"`
	}
	must(t, json.Unmarshal(e.cli("agent", "rotate", fqdn, "-m", "e2e: suspected compromise"), &rot))
	if !rot.Revoked || rot.Pending || rot.Warning != "" || len(rot.RemovedKeys) != 1 || !rot.Escrowed || rot.Enrollment.Code == "" || rot.NewKey == "" {
		t.Fatalf("rotate: %+v", rot)
	}
	if _, err := old.Snapshots(ctx); err == nil {
		t.Fatal("the old password still opens the repository")
	}
	f2 := e.escrowFile(fqdn)
	if f2.RepoPassword == f.RepoPassword || f2.CredentialsVersion != rot.CredentialsVersion {
		t.Fatalf("the escrow file must hold the new password: %+v", f2)
	}
	next := e.resticFor(escrowHost{Repository: f2.Repository, RepoPassword: f2.RepoPassword})
	keys, err := next.Keys(ctx)
	if err != nil || len(keys) != 1 || keys[0].ID != rot.NewKey {
		t.Fatalf("the repository's keys after the rotation: %+v %v", keys, err)
	}
	h := e.host(fqdn)
	if h.State != "awaiting_enrollment" || !hasProblem(h, "enroll") {
		t.Fatalf("the agent's certificate must be unpinned: %s %+v", h.State, h.Problems)
	}
	resp, err := e.agentClient(a).Post(e.url+"/agent/v1/poll?wait=0s", "application/json", strings.NewReader("{}"))
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the rotated host's old certificate still works: %d", resp.StatusCode)
	}

	// Enrolled again with the new code, the agent backs up with the new password.
	a.kill(syscall.SIGTERM)
	e.startAgent(fqdn, rot.Enrollment.Code)
	waitFor(t, "the agent to be back", time.Minute, func() bool { return e.host(fqdn).State == "enrolled" })
	before := countStatus(e.events(fqdn), "data", "success")
	e.cli("job", "run", fqdn, "data")
	waitFor(t, "a backup with the new password", 2*time.Minute, func() bool { return countStatus(e.events(fqdn), "data", "success") > before })
	if n := snapshots(t, next); n != 2 {
		t.Fatalf("snapshots after the rotation: %d, want 2", n)
	}
	// The new key is Holdfast's own: no alert.
	if raw := e.hostRaw(fqdn); raw["foreign_keys"] != nil {
		t.Fatalf("the rotated key is reported as added outside Holdfast: %v", raw["foreign_keys"])
	}
	var actions []string
	for _, x := range e.audit(fqdn) {
		actions = append(actions, x.Action)
	}
	for _, want := range []string{"agent.revoked", "host.rotated", "repository.key_removed", "escrow.written"} {
		if !slices.Contains(actions, want) {
			t.Errorf("no %s in the audit log: %v", want, actions)
		}
	}
}

func TestDecommission(t *testing.T) {
	src := smallSource(t)
	e := newEnvWith(t, envOpts{UI: true})
	const fqdn = "dec01.example.com"
	e.startAgent(fqdn, e.addHost(fqdn, "data", "--path", src, "--daily", "02:00"))
	e.waitProgress(fqdn, "first_backup_done", 2*time.Minute)
	prefix := "repos/" + fqdn + "/"
	if cur, _ := e.objects(prefix); cur == 0 {
		t.Fatal("no repository")
	}

	// Only a removed host can be decommissioned.
	if out, err := e.cliErr("agent", "decommission", fqdn, "--confirm", fqdn); err == nil || !strings.Contains(string(out), "remove") {
		t.Fatalf("a host in the config was decommissioned: %v %s", err, out)
	}
	e.cli("agent", "remove", fqdn)
	waitFor(t, "the host to be retired", time.Minute, func() bool { return e.host(fqdn).State == "retired" })
	if out := string(e.cliText("agent", "show", fqdn)); !strings.Contains(out, "to delete it: decommission it first") {
		t.Fatalf("agent show of a removed agent says what deleting it takes:\n%s", out)
	}
	if out, err := e.cliErr("agent", "decommission", fqdn, "--confirm", "dec01"); err == nil || !strings.Contains(string(out), "FQDN") {
		t.Fatalf("decommission without the FQDN typed: %v %s", err, out)
	}

	// Asked for, cancelled, asked for again.
	e.cli("agent", "decommission", fqdn, "--confirm", fqdn, "-m", "e2e")
	if h := e.host(fqdn); h.Decommission == nil || time.Until(h.Decommission.DueAt) < 6*24*time.Hour {
		t.Fatalf("decommission waits 7 days: %+v", h.Decommission)
	}
	e.cli("agent", "decommission", fqdn, "--cancel")
	if h := e.host(fqdn); h.Decommission != nil {
		t.Fatalf("cancelled: %+v", h.Decommission)
	}
	e.cli("agent", "decommission", fqdn, "--confirm", fqdn)
	if h := e.host(fqdn); !hasProblem(h, "decommission") {
		t.Fatalf("a waiting decommission is shown: %+v", h.Problems)
	}

	// 8 days later it runs (the unit test checks the exact end of the wait): the current objects go; S3 keeps the versions; the page says when they are gone.
	e.restartServer([]string{"HOLDFAST_TEST_NOW_OFFSET=192h"}, "-test")
	waitFor(t, "the decommission", 3*time.Minute, func() bool {
		d := e.host(fqdn).Decommission
		return d != nil && d.DoneAt != nil
	})
	h := e.host(fqdn)
	cur, versions := e.objects(prefix)
	if cur != 0 || versions == 0 || h.Decommission.Objects == 0 {
		t.Fatalf("after decommission: %d current objects, %d versions, %d deleted", cur, versions, h.Decommission.Objects)
	}
	if h.Decommission.GoneAt == nil || h.Decommission.GoneAt.Sub(*h.Decommission.DoneAt) != 30*24*time.Hour {
		t.Fatalf("really gone date: %+v", h.Decommission)
	}
	if cur, _ := e.objects("escrow/" + fqdn + ".age"); cur != 0 {
		t.Fatal("the escrow file must be deleted too")
	}
	audited := false
	for _, x := range e.audit(fqdn) {
		audited = audited || x.Action == "host.decommissioned"
	}
	if !audited {
		t.Fatal("the decommission is not audited")
	}
	t.Logf("decommissioned: %d objects deleted; S3 keeps %d versions", h.Decommission.Objects, versions)

	// Until S3 keeps none of it, the agent cannot be deleted, and says why: what S3 still keeps (decision 063).
	waitFor(t, "the size after the decommission", 3*time.Minute, func() bool {
		s := e.host(fqdn).Size
		return s != nil && s.Objects == 0 && s.Noncurrent > 0
	})
	if h := e.host(fqdn); h.Deletable || !strings.Contains(h.DeleteBlocked, "S3 still keeps") {
		t.Fatalf("deletable while S3 keeps old versions: %v %q", h.Deletable, h.DeleteBlocked)
	}
	if out := string(e.cliText("agent", "show", fqdn)); !strings.Contains(out, "not deletable yet: S3 still keeps") {
		t.Fatalf("agent show of a decommissioned agent:\n%s", out)
	}
	if out, err := e.cliErr("agent", "delete", fqdn, "--confirm", fqdn); err == nil || !strings.Contains(string(out), "S3 still keeps") {
		t.Fatalf("deleted while S3 keeps old versions: %v %s", err, out)
	}
	t.Run("UI", func(t *testing.T) {
		ctx := newBrowser(t)
		errs := jsErrors(ctx)
		run(t, ctx, "log in", chromedp.Navigate(e.rootLink()), chromedp.WaitVisible(`nav.side`, chromedp.ByQuery))
		run(t, ctx, "the Overview lists the agent", chromedp.WaitVisible(`.hostrow a[href="#/agents/`+fqdn+`"]`, chromedp.ByQuery))
		waitText(t, ctx, "repository deleted")
		open(t, ctx, "#/agents/"+fqdn)
		waitText(t, ctx, "kept by S3")
		waitText(t, ctx, "not yet: S3 still keeps")
		waitText(t, ctx, "Holdfast deletes nothing by itself")
		var del []string
		run(t, ctx, "the Delete agent button", chromedp.Evaluate(`(() => { const b = [...document.querySelectorAll('button')].find((x) => x.textContent.includes('Delete agent'));
			return b ? [b.getAttribute('aria-disabled') || '', b.getAttribute('data-tip') || ''] : []; })()`, &del))
		if len(del) != 2 || del[0] != "true" || !strings.Contains(del[1], "S3 still keeps") {
			t.Fatalf("Delete agent… while S3 keeps old versions: %q, want greyed out with why", del)
		}
		run(t, ctx, "its runs", chromedp.WaitVisible(`#runs-h`, chromedp.ByQuery))
		var n int
		run(t, ctx, "look for jobs and actions", chromedp.Evaluate(`document.querySelectorAll('#jobs-h, [aria-label="More agent actions"]').length`, &n))
		if n != 0 {
			t.Fatal("a decommissioned agent's page offers its jobs or actions")
		}
		if errs := errs(); len(errs) > 0 {
			t.Fatalf("JavaScript errors: %v", errs)
		}
	})

	// The lifecycle rule expires the old versions; here MinIO's root key deletes them for good. Delete markers stay, and
	// so does the escrow file's old version, outside repos/.
	ctx := context.Background()
	c := s3(t)
	for o := range c.ListObjects(ctx, e.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true, WithVersions: true}) {
		must(t, o.Err)
		if !o.IsDeleteMarker {
			must(t, c.RemoveObject(ctx, e.bucket, o.Key, minio.RemoveObjectOptions{VersionID: o.VersionID}))
		}
	}
	if cur, versions := e.objects(prefix); cur != 0 || versions != 0 {
		t.Fatalf("left under %s: %d current objects, %d versions", prefix, cur, versions)
	}
	// The next day's listing finds it empty: the agent can be deleted, and stays until an admin does.
	e.restartServer([]string{"HOLDFAST_TEST_NOW_OFFSET=240h"}, "-test")
	waitFor(t, "the agent to be deletable", 3*time.Minute, func() bool { return e.host(fqdn).Deletable })
	if out := string(e.cliText("agent", "show", fqdn)); !strings.Contains(out, "holdfast agent delete "+fqdn) {
		t.Fatalf("agent show of a deletable agent:\n%s", out)
	}
	t.Run("UI delete", func(t *testing.T) {
		ctx := newBrowser(t)
		errs := jsErrors(ctx)
		run(t, ctx, "log in", chromedp.Navigate(e.rootLink()), chromedp.WaitVisible(`nav.side`, chromedp.ByQuery))
		open(t, ctx, "#/agents/"+fqdn)
		waitText(t, ctx, "S3 keeps none of its data")
		clickText(t, ctx, "button", "Delete agent…")
		field(t, ctx, "Type the agent's name", fqdn)
		field(t, ctx, "Why", "e2e")
		run(t, ctx, "delete it", chromedp.Click(`.panel button.danger`, chromedp.ByQuery), chromedp.WaitNotPresent(`.panel`, chromedp.ByQuery))
		run(t, ctx, "back on the Overview, without the agent", chromedp.WaitVisible(`nav.side`, chromedp.ByQuery),
			chromedp.WaitNotPresent(`.hostrow a[href="#/agents/`+fqdn+`"]`, chromedp.ByQuery))
		var hash string
		run(t, ctx, "the page", chromedp.Evaluate(`location.hash`, &hash))
		if hash != "#/" {
			t.Fatalf("after the deletion the UI is at %q, want the Overview", hash)
		}
		if errs := errs(); len(errs) > 0 {
			t.Fatalf("JavaScript errors: %v", errs)
		}
	})
	waitFor(t, "the agent to be gone", 30*time.Second, func() bool {
		out, err := e.cliErr("agent", "show", fqdn)
		return err != nil && strings.Contains(string(out), "not found")
	})
	deleted := false
	for _, x := range e.audit(fqdn) {
		deleted = deleted || x.Action == "host.deleted"
	}
	if !deleted {
		t.Fatal("the deletion is not audited")
	}
	t.Run("UI audit log", func(t *testing.T) {
		ctx := newBrowser(t)
		run(t, ctx, "log in", chromedp.Navigate(e.rootLink()), chromedp.WaitVisible(`nav.side`, chromedp.ByQuery))
		open(t, ctx, "#/audit/"+fqdn)
		waitText(t, ctx, "host.deleted")
	})

	// Its name added again is a new agent, with nothing of the old one.
	e.addAgent(fqdn)
	if h := e.host(fqdn); h.State != "awaiting_enrollment" || h.Decommission != nil {
		t.Fatalf("added again: %+v", h)
	}
}
