package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kabsdk/holdfast/internal/pin"
	"github.com/kabsdk/holdfast/internal/proto"
)

// TestRefusalsThroughThePoll: what the agent refuses comes in real polls, from a server that sends whatever it likes,
// and the agent's next polls and its events say what became of it. A refused config or set of credentials leaves the
// ones it applied, and the next poll reports those. A refused command is acknowledged and fails in the host's
// history, except that an ID with a NUL, which the server cannot have stored, is never acknowledged, so the polls
// after it still go through and acknowledge the commands that follow.
func TestRefusalsThroughThePoll(t *testing.T) {
	var mu sync.Mutex
	var polls []proto.PollRequest
	var events []proto.Event
	var next []proto.PollResponse
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+proto.Base+"/poll", func(w http.ResponseWriter, r *http.Request) {
		var req proto.PollRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		polls = append(polls, req)
		resp := proto.PollResponse{ServerTime: time.Now()}
		if len(next) > 0 {
			resp, next = next[0], next[1:]
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("POST "+proto.Base+"/events", func(w http.ResponseWriter, r *http.Request) {
		var req proto.EventsRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp := proto.EventsResponse{Acked: []string{}}
		mu.Lock()
		for _, ev := range req.Events {
			events = append(events, ev)
			resp.Acked = append(resp.Acked, ev.ID)
		}
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(resp)
	})
	url, pinned := agentListener(t, mux)

	dir := t.TempDir()
	bin := filepath.Join(dir, "restic")
	if err := os.WriteFile(bin, []byte(fakeRestic), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Server: url, CASHA256: pinned, FQDN: "web01.example.com", StateDir: filepath.Join(dir, "state"),
		CredentialsDir: filepath.Join(dir, "creds"), ResticBin: bin, PollTimeout: time.Second}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	id, err := pin.NewIdentity(cfg.FQDN)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.StateDir, identityFile), id, 0o600); err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	hc := proto.HostConfig{FQDN: cfg.FQDN, Revision: 1, Jobs: []proto.JobConfig{{ID: "j", Engine: "restic", Paths: []string{dir}}}}
	hc.SHA256 = hc.ComputeSHA256()
	bad := hc
	bad.Revision, bad.Jobs = 2, []proto.JobConfig{{ID: "../escaped", Engine: "restic", Paths: []string{dir}}}
	bad.SHA256 = bad.ComputeSHA256()
	const good = "0f8e7c2a-5b1d-4e3f-9a6b-1c2d3e4f5a6b"
	next = []proto.PollResponse{
		{Config: &hc, Credentials: &proto.Credentials{Version: 1, RepoPassword: "repo-password"}},
		{Credentials: &proto.Credentials{Version: 2, RepoPassword: "another", PostgreSQL: map[string]proto.PGSecret{"x/../../escaped": {Password: "planted"}}}},
		{Config: &bad},
		{Commands: []proto.Command{{ID: "../escaped", Kind: proto.CommandBackupNow, JobID: "j"}, {ID: "x\x00y", Kind: proto.CommandBackupNow, JobID: "j"},
			{ID: good, Kind: proto.CommandBackupNow, JobID: "j"}}},
	}
	ctx := context.Background()
	for i, wantErr := range []bool{false, true, true, false, false} {
		if err := a.pollOnce(ctx, 0); (err != nil) != wantErr {
			t.Fatalf("poll %d: error %v, want an error: %v", i+1, err, wantErr)
		}
	}
	mu.Lock()
	sent := slices.Clone(polls)
	mu.Unlock()
	// After each refusal the agent goes on reporting what it applied: revision 1, credentials 1.
	for i := 1; i <= 3; i++ {
		if sent[i].Applied.Revision != 1 || sent[i].Applied.SHA256 != hc.SHA256 || sent[i].CredentialsVersion != 1 {
			t.Fatalf("poll %d after a refusal reports revision %d, credentials %d", i+1, sent[i].Applied.Revision, sent[i].CredentialsVersion)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(cfg.CredentialsDir, "repo.pass")); string(b) != "repo-password" {
		t.Fatalf("refused credentials changed the repository password: %q", b)
	}
	acked := sent[4].AckedCommands
	if !slices.Contains(acked, "../escaped") || !slices.Contains(acked, good) || slices.ContainsFunc(acked, func(s string) bool { return strings.ContainsRune(s, 0) }) {
		t.Fatalf("the poll after the commands acknowledges %q: want the refused one and %s, and never an ID with a NUL", acked, good)
	}

	// The refused commands fail in the host's history: their events reach the server, without a NUL.
	if err := a.flush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	failed := 0
	for _, ev := range events {
		if strings.ContainsRune(ev.CommandID+ev.Kind+ev.JobID+ev.Error, 0) {
			t.Fatalf("an event with a NUL reached the server: %q", ev.CommandID)
		}
		if ev.Status == proto.StatusFailed && strings.Contains(ev.Error, "refused by this host") {
			failed++
		}
	}
	if failed != 2 {
		t.Fatalf("the two refused commands must fail in the host's history: %d events %+v", failed, events)
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "escaped*")); len(m) > 0 {
		t.Fatalf("the agent wrote outside its directories: %v", m)
	}
}
