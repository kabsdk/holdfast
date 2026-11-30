package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kabsdk/holdfast/internal/proto"
	"github.com/kabsdk/holdfast/internal/schedule"
)

// TestServerNamesStayInTheAgentsDirectories: a name the server sends, such as a command's ID or a PostgreSQL
// connection's, never leads a file the agent writes or removes out of its own directories, whatever the server sends.
// Each name below would have led to <test dir>/escaped... before the agent checked them.
func TestServerNamesStayInTheAgentsDirectories(t *testing.T) {
	var now atomic.Int64
	now.Store(at("2026-11-29 20:00:00"))
	a := testAgent(t, schedule.Schedule{}, &now)
	top := filepath.Dir(a.cfg.StateDir)
	escaped := func() []string {
		t.Helper()
		m, _ := filepath.Glob(filepath.Join(top, "escaped*"))
		return m
	}

	// Credentials: refused whole, before the repository password is written.
	err := a.applyCredentials(proto.Credentials{Version: 2, RepoPassword: "repo-password",
		PostgreSQL: map[string]proto.PGSecret{"x/../../escaped": {Password: "planted"}}})
	if err == nil || !strings.Contains(err.Error(), "connection name") {
		t.Fatalf("credentials with a connection name the server cannot save must be refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(a.cfg.CredentialsDir, "repo.pass")); !os.IsNotExist(err) || a.credVer != 0 {
		t.Fatalf("refused credentials must not be applied in part: %v, version %d", err, a.credVer)
	}

	// Config: a job's ID, a connection's name, or what a job names.
	good := *a.hc
	bad := map[string]func(*proto.HostConfig){
		"job ID":          func(hc *proto.HostConfig) { hc.Jobs[0].ID = "../escaped" },
		"connection name": func(hc *proto.HostConfig) { hc.PostgreSQL = map[string]proto.PGConnection{"../escaped": pgConn()} },
		"job's connection": func(hc *proto.HostConfig) {
			hc.Jobs[0].PostgreSQL = &proto.PGJob{Connection: "../escaped", Database: "app"}
		},
		"database": func(hc *proto.HostConfig) {
			hc.Jobs[0].PostgreSQL = &proto.PGJob{Connection: "main", Database: "../escaped"}
		},
	}
	for what, change := range bad {
		hc := good
		hc.Jobs = slices.Clone(good.Jobs)
		hc.PostgreSQL = map[string]proto.PGConnection{"main": pgConn()}
		change(&hc)
		hc.SHA256 = hc.ComputeSHA256()
		if err := a.applyConfig(hc); err == nil {
			t.Errorf("a config with a %s the server cannot save must be refused", what)
		}
		if a.hc.SHA256 != good.SHA256 {
			t.Fatalf("a refused config (%s) must not replace the one the agent has", what)
		}
	}
	if _, err := os.Stat(a.path("config.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused config must not be cached: %v", err)
	}

	// A cached config with such a name, from an agent that did not check, is ignored until the server sends one.
	cached := good
	cached.Jobs = []proto.JobConfig{{ID: "../escaped", Engine: "restic", Paths: []string{top}}}
	cached.SHA256 = cached.ComputeSHA256()
	b, _ := json.Marshal(cached)
	if err := os.WriteFile(a.path("config.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	a.hc = nil
	a.load()
	if a.hc != nil {
		t.Fatalf("a cached config with a name the agent refuses must be ignored: %+v", a.hc)
	}
	a.hc = &good

	// Commands: one whose ID the server cannot make is not stored, is acknowledged, and fails in the host's history.
	ids := []string{"../../escaped", "../escaped-two", "c1", "x\x00y"}
	for _, id := range ids {
		a.queueCommand(proto.Command{ID: id, Kind: proto.CommandBackupNow, JobID: "j"})
		// Acknowledged, or the server sends it again; but never an ID with a NUL, which the server cannot have stored,
		// and whose acknowledgement it would refuse with the whole poll.
		if nul := strings.ContainsRune(id, 0); slices.Contains(a.toAck, id) == nul {
			t.Fatalf("a refused command (%q) acknowledged: %v, want %v: %q", id, nul, !nul, a.toAck)
		}
	}
	if c, ok := a.nextCommand(false); ok {
		t.Fatalf("a refused command must not be stored: %+v", c)
	}
	var failed int
	for _, ev := range spooled(t, a) {
		if ev.Status == proto.StatusFailed && strings.Contains(ev.Error, "refused by this host") && ev.CommandID != "" {
			failed++
		}
		// The server stores events in PostgreSQL, which takes no NUL: one would be refused, and sent again, for ever.
		if strings.ContainsRune(ev.CommandID+ev.Kind+ev.JobID+ev.Error, 0) {
			t.Fatalf("a refused command's event must hold no NUL: %q", ev.CommandID)
		}
	}
	if failed != len(ids) {
		t.Fatalf("each refused command must fail in the host's history: %d of %d", failed, len(ids))
	}
	if _, _, err := a.sourceRunner("../../escaped", proto.RestoreSource{FQDN: "web02.example.com"}); err == nil {
		t.Fatalf("a restore's source directory must not lead out of the state directory")
	}
	// A restore's snapshot ID goes to restic: anything but hex is refused before restic sees it, as it could be taken
	// for one of restic's options.
	before := len(spooled(t, a))
	a.runRestore(context.Background(), proto.Command{ID: "5c1e7a2b-8d3f-4a6e-9b0c-2d4f6a8b0c1e", Kind: proto.CommandRestore,
		Restore: &proto.RestoreSpec{Snapshot: "--cache-dir=" + filepath.Join(top, "escaped-cache"), Target: proto.TargetNew}})
	if evs := spooled(t, a); len(evs) != before+1 || !slices.ContainsFunc(evs, func(ev proto.Event) bool {
		return ev.Kind == proto.KindRestore && ev.Status == proto.StatusFailed && strings.Contains(ev.Error, "is not a snapshot ID")
	}) {
		t.Fatalf("a restore of a snapshot ID that is not one must fail before restic runs: %+v", evs)
	}

	if m := escaped(); len(m) > 0 {
		t.Fatalf("the agent wrote outside its directories: %v", m)
	}

	// What the server does make is taken as before.
	hc := good
	hc.PostgreSQL = map[string]proto.PGConnection{"main": pgConn()}
	hc.Jobs = append(slices.Clone(good.Jobs), proto.JobConfig{ID: "app", Engine: "postgresql",
		PostgreSQL: &proto.PGJob{Connection: "main", Database: "App_2.db"}}, proto.JobConfig{ID: "roles", Engine: "postgresql",
		PostgreSQL: &proto.PGJob{Connection: "main", Globals: true}})
	hc.SHA256 = hc.ComputeSHA256()
	if err := a.applyConfig(hc); err != nil {
		t.Fatalf("a config the server can save must be taken: %v", err)
	}
	if err := a.applyCredentials(proto.Credentials{Version: 3, RepoPassword: "repo-password",
		PostgreSQL: map[string]proto.PGSecret{"main": {Password: "pw", RestorePassword: "rpw"}}}); err != nil {
		t.Fatalf("credentials the server can send must be taken: %v", err)
	}
	for _, f := range []string{"pg-main.pass", "pg-main-restore.pass"} {
		if _, err := os.Stat(filepath.Join(a.cfg.CredentialsDir, f)); err != nil {
			t.Fatalf("the connection's password must be kept in %s: %v", f, err)
		}
	}
	id := "0f8e7c2a-5b1d-4e3f-9a6b-1c2d3e4f5a6b"
	a.queueCommand(proto.Command{ID: id, Kind: proto.CommandBackupNow, JobID: "j"})
	if c, ok := a.nextCommand(false); !ok || c.ID != id {
		t.Fatalf("a command the server makes must be stored: %+v %v", c, ok)
	}
	a.finishCommand(id)
	if _, ok := a.nextCommand(false); ok {
		t.Fatalf("a finished command must be removed")
	}
}

func pgConn() proto.PGConnection {
	return proto.PGConnection{URL: "postgresql://db.example.internal:5432/?sslmode=verify-full", User: "holdfast", RestoreUser: "holdfast_restore"}
}

func TestFileIn(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", "../a", "/a", "a\x00b"} {
		if _, err := fileIn("/dir", name); err == nil {
			t.Errorf("fileIn must refuse %q", name)
		}
	}
	if p, err := fileIn("/dir", "pg-main.pass"); err != nil || p != "/dir/pg-main.pass" {
		t.Errorf("fileIn(pg-main.pass) = %q, %v", p, err)
	}
}
