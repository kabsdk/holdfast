// Package agent is holdfast-agent: it runs its cached config on its own, whether the server is
// reachable or not (decision 006). The server configures it; it never needs the server to back up.
package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kabsdk/holdfast/internal/gateway"
	"github.com/kabsdk/holdfast/internal/pin"
	"github.com/kabsdk/holdfast/internal/proto"
	"github.com/kabsdk/holdfast/internal/restic"
	"github.com/kabsdk/holdfast/internal/schedule"
)

// Version is set at build time.
var Version = "dev"

// jobState is what the scheduler remembers per job, across restarts.
type jobState struct {
	ScheduleSHA string    `json:"schedule_sha"`
	LastSlot    time.Time `json:"last_slot"`    // newest nominal slot handled: run, caught up or skipped
	NextSlot    time.Time `json:"next_slot"`    // the planned slot; zero: run as soon as possible
	NextDelayS  int       `json:"next_delay_s"` // spread for NextSlot, drawn once and kept over restarts
	LastAttempt time.Time `json:"last_attempt"`
	LastStatus  string    `json:"last_status"`
	// A failed scheduled backup is retried before the job's next slot: Retries made so far,
	// and when the next one is due; zero: none is.
	Retries   int       `json:"retries,omitempty"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
	retryable bool      // the last run failed in a way a retry can fix: not stopped by its timeout
}

// RetryAfter are the waits before each retry of a failed scheduled backup.
var RetryAfter = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

type runMarker struct {
	Kind      string    `json:"kind"`
	JobID     string    `json:"job_id,omitempty"`
	CommandID string    `json:"command_id,omitempty"`
	Started   time.Time `json:"started"`
	Revision  int64     `json:"revision"`
}

// Agent is one running agent.
type Agent struct {
	cfg        Config
	client     *http.Client
	log        *slog.Logger
	now        func() time.Time
	runTimeout func(schedule.Schedule) time.Duration // RunTimeout; tests shorten it

	// identity is the agent's own key and certificate, which the server pinned at enrollment (identity.go); nil
	// before the first enrollment.
	identity *tls.Certificate

	mu        sync.Mutex
	hc        *proto.HostConfig
	credVer   int
	sched     map[string]*jobState
	toAck     []string
	done      map[string]time.Time // command IDs already run, so a re-sent command runs once
	running   *proto.Running
	check     checkState // check.json: when the daily check last started, and what a check that did not pass left
	factsOnce sync.Once
	base      proto.Facts // facts that do not change while the agent runs

	warnedNewer bool // logged once: the server is older than this agent (only the poll loop sets it)

	// paused is set by a pause command, under mu: no run starts until it ends.
	paused *proto.Paused

	// pgClientVersion is pg_dump's version in postgresql.bin_dir, once found (decision 055).
	pgClientVersion string

	wake     chan struct{}
	flushNow chan struct{}
}

// New prepares an agent from its configuration and state directory.
func New(cfg Config, log *slog.Logger) (*Agent, error) {
	cfg.Defaults()
	if log == nil {
		log = slog.Default()
	}
	for _, d := range []string{cfg.StateDir, filepath.Join(cfg.StateDir, "spool"), filepath.Join(cfg.StateDir, "commands"), filepath.Join(cfg.StateDir, "cache"), cfg.CredentialsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	a := &Agent{cfg: cfg, log: log, now: time.Now, runTimeout: RunTimeout, sched: map[string]*jobState{}, done: map[string]time.Time{},
		wake: make(chan struct{}, 1), flushNow: make(chan struct{}, 1)}
	// The identity made at enrollment. Without one the agent can only enroll.
	if id, err := pin.LoadIdentity(a.path(identityFile)); err == nil {
		a.identity = id
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the agent's identity %s cannot be read (enroll again to make a new one): %w", a.path(identityFile), err)
	}
	client, err := pin.Client(cfg.Server, cfg.CASHA256, a.identity)
	if err != nil {
		return nil, err
	}
	a.client = client
	a.load()
	return a, nil
}

var verifyPinned = pin.Verify

func (a *Agent) path(name string) string { return filepath.Join(a.cfg.StateDir, name) }

func (a *Agent) load() {
	if b, err := os.ReadFile(a.path("config.json")); err == nil {
		var hc proto.HostConfig
		// A cached config that does not match its own hash was edited by hand: report it as drift by
		// treating it as absent, so the server sends the right one again.
		// One with a name the server could not have saved came from an agent that did not check names: the same.
		switch {
		case json.Unmarshal(b, &hc) != nil || hc.ComputeSHA256() != hc.SHA256:
			a.log.Warn("cached config does not match its hash; ignoring it until the server sends it again")
		case checkConfig(hc) != nil:
			a.log.Warn("cached config holds a name the agent refuses; ignoring it until the server sends it again", "err", checkConfig(hc))
		default:
			a.hc = &hc
		}
	}
	if b, err := os.ReadFile(a.path("credentials.version")); err == nil {
		fmt.Sscan(string(b), &a.credVer)
	}
	if b, err := os.ReadFile(a.path("schedule.json")); err == nil {
		_ = json.Unmarshal(b, &a.sched)
	}
	if b, err := os.ReadFile(a.path("commands-done.json")); err == nil {
		_ = json.Unmarshal(b, &a.done)
	}
	if b, err := os.ReadFile(a.path("check.json")); err == nil {
		var c checkState // an older agent's file has last only: nothing is pending
		if json.Unmarshal(b, &c) == nil {
			a.check = c
		}
	}
	if b, err := os.ReadFile(a.path("paused.json")); err == nil {
		var p proto.Paused
		if json.Unmarshal(b, &p) == nil {
			a.paused = &p
		}
	}
}

// maxPause is the longest a pause lasts: then the agent resumes by itself.
const maxPause = 2 * time.Hour

// pause stops runs starting until until, at most maxPause from now. A run under way has finished: the
// work loop runs one thing at a time.
func (a *Agent) pause(id string, until *time.Time) {
	end := a.now().Add(maxPause)
	if until != nil && until.Before(end) {
		end = *until
	}
	p := proto.Paused{Command: id, Until: end.UTC()}
	b, _ := json.Marshal(p)
	a.mu.Lock()
	a.paused = &p
	a.mu.Unlock()
	if err := writeFileAtomic(a.path("paused.json"), b, 0o600); err != nil {
		a.log.Error("saving the pause", "err", err)
	}
	a.log.Warn("paused by the server: no run starts until it resumes", "until", p.Until)
}

// resume ends a pause.
func (a *Agent) resume() {
	a.mu.Lock()
	was := a.paused != nil
	a.paused = nil
	a.mu.Unlock()
	_ = os.Remove(a.path("paused.json"))
	if was {
		a.log.Info("resumed: runs start again, and missed slots are caught up")
	}
}

// isPaused says whether a pause holds now, and ends one that is over.
func (a *Agent) isPaused() bool {
	a.mu.Lock()
	p := a.paused
	a.mu.Unlock()
	if p == nil {
		return false
	}
	if !a.now().Before(p.Until) {
		a.resume()
		return false
	}
	return true
}

// writeFileAtomic writes through a temporary file and a rename, so a crash never leaves half a file.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (a *Agent) saveSchedule() {
	b, _ := json.MarshalIndent(a.sched, "", "  ")
	if err := writeFileAtomic(a.path("schedule.json"), b, 0o600); err != nil {
		a.log.Error("saving schedule state", "err", err)
	}
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func nudge(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

/* ---------------- enrollment ---------------- */

// Enroll makes the agent a new key and certificate, and redeems a code with them: the server pins the certificate
// the connection was made with (decision 041). It is run once, by `holdfast-agent enroll`. An identity the agent had
// before stays in place until the server has accepted the new one.
func Enroll(ctx context.Context, cfg Config, code string, log *slog.Logger) error {
	a, err := New(cfg, log)
	if err != nil {
		return err
	}
	id, err := pin.NewIdentity(cfg.FQDN)
	if err != nil {
		return err
	}
	fresh := a.path(identityFile + ".new")
	if err := writeFileAtomic(fresh, id, 0o600); err != nil {
		return err
	}
	defer os.Remove(fresh)
	cert, err := pin.ParseIdentity(id)
	if err != nil {
		return err
	}
	if a.client, err = pin.Client(cfg.Server, cfg.CASHA256, cert); err != nil {
		return err
	}
	body, _ := json.Marshal(proto.EnrollRequest{FQDN: cfg.FQDN, Code: code, Facts: a.facts(ctx)})
	var resp proto.EnrollResponse
	if err := a.call(ctx, "/enroll", "", body, &resp); err != nil {
		return err
	}
	if err := os.Rename(fresh, a.path(identityFile)); err != nil {
		return err
	}
	_ = os.Remove(a.path("token")) // an agent from before certificates
	// The server's certificate may have changed since an earlier enrollment: restic gets the one pinned now.
	_ = os.Remove(a.path(serverCAFile))
	if err := a.savePinned(); err != nil {
		return err
	}
	log.Info("enrolled", "fqdn", cfg.FQDN)
	return nil
}

func (a *Agent) call(ctx context.Context, path, query string, body []byte, out any) error {
	url := strings.TrimSuffix(a.cfg.Server, "/") + proto.Base + path
	if query != "" {
		url += "?" + query
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req) // the agent's certificate, in the TLS handshake, says who it is
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var e proto.ErrorResponse
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			err = fmt.Errorf("%s: %s", resp.Status, e.Error)
		} else {
			err = fmt.Errorf("%s: %s", resp.Status, strings.TrimSpace(string(b)))
		}
		if resp.StatusCode == http.StatusUpgradeRequired {
			return &tooOldError{err}
		}
		return err
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// tooOldError is the server's answer to an agent older than it accepts. The agent goes on
// backing up from its cached config, and asks again now and then.
type tooOldError struct{ error }

// tooOldWait is how long the agent waits before asking a server that found it too old again.
var tooOldWait = 5 * time.Minute

/* ---------------- facts ---------------- */

// facts returns the host facts. The ones that do not change are read once.
func (a *Agent) facts(ctx context.Context) proto.Facts {
	a.factsOnce.Do(func() { a.base = a.readFacts(ctx) })
	f := a.base
	if f.ResticVersion == "" { // restic may be installed after the agent started
		if v, err := (restic.Runner{Bin: a.cfg.ResticBin}).Version(ctx); err == nil {
			a.base.ResticVersion, f.ResticVersion = v, v
		}
	}
	f.Now = a.now().UTC()
	bounds := a.cfg.Restore
	f.RestoreBounds = &bounds
	f.PostgreSQL = a.pgFacts(ctx)
	return f
}

func (a *Agent) readFacts(ctx context.Context) proto.Facts {
	f := proto.Facts{Protocol: proto.Protocol, AgentVersion: Version}
	if v, err := (restic.Runner{Bin: a.cfg.ResticBin}).Version(ctx); err == nil {
		f.ResticVersion = v
	}
	if b, err := os.ReadFile("/etc/os-release"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			v = strings.Trim(v, `"`)
			switch k {
			case "ID":
				f.OSID = v
			case "VERSION_ID":
				f.OSVersion = v
			}
		}
	}
	// The machine's hostname is not read: an agent is known by its name and the address it connects from (decision 056).
	f.Timezone = time.Local.String()
	if runtime.GOOS != "linux" {
		f.OSID = runtime.GOOS
	}
	return f
}

/* ---------------- run loops ---------------- */

// Run starts the agent and blocks until ctx ends.
func (a *Agent) Run(ctx context.Context) error {
	if a.identity == nil {
		return errors.New("not enrolled: run holdfast-agent enroll first")
	}
	a.recoverInterrupted(ctx)
	// Pick up changes made while the agent was down before running anything; with the server down,
	// carry on from the cached config.
	sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	if err := a.pollOnce(sctx, 0); err != nil {
		a.log.Warn("startup sync failed; running from the cached config", "err", err)
	}
	cancel()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); a.pollLoop(ctx) }()
	go func() { defer wg.Done(); a.flushLoop(ctx) }()
	go func() { defer wg.Done(); a.workLoop(ctx) }()
	wg.Wait()
	return nil
}

func (a *Agent) pollLoop(ctx context.Context) {
	backoff := time.Second
	down := false
	for ctx.Err() == nil {
		if err := a.pollOnce(ctx, a.cfg.PollTimeout); err != nil {
			var old *tooOldError
			switch {
			case ctx.Err() != nil:
			case errors.As(err, &old):
				a.log.Error("the server needs a newer agent: upgrade holdfast-agent. Scheduled backups continue from the cached config", "err", err)
				sleep(ctx, tooOldWait)
				continue
			default:
				a.log.Warn("poll failed; backups need the server's gateway, and are retried once it answers", "err", err)
				down = true
			}
			sleep(ctx, backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if down {
			down = false
			a.serverBack()
		}
	}
}

// serverBack brings the retries of failed backups forward once the server answers again: backups go through its
// gateway (decision 041), so a backup that failed while it was away can run now.
func (a *Agent) serverBack() {
	a.mu.Lock()
	now, n := a.now(), 0
	for _, st := range a.sched {
		if !st.RetryAt.IsZero() && st.RetryAt.After(now) {
			st.RetryAt = now
			n++
		}
	}
	if n > 0 {
		a.saveSchedule()
	}
	a.mu.Unlock()
	if n > 0 {
		a.log.Info("the server answers again: retrying the backups that failed while it was away", "jobs", n)
		nudge(a.wake)
	}
}

func (a *Agent) pollOnce(ctx context.Context, wait time.Duration) error {
	a.mu.Lock()
	req := proto.PollRequest{CredentialsVersion: a.credVer, AckedCommands: append([]string(nil), a.toAck...), Running: a.running}
	if a.hc != nil {
		req.Applied = proto.Applied{Revision: a.hc.Revision, SHA256: a.hc.SHA256}
	}
	if a.paused != nil && a.running == nil { // paused, and idle: what a rollback waits for
		p := *a.paused
		req.Paused = &p
	}
	a.mu.Unlock()
	req.Facts = a.facts(ctx)
	body, _ := json.Marshal(req)
	pctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	var resp proto.PollResponse
	if err := a.call(pctx, "/poll", "wait="+wait.String(), body, &resp); err != nil {
		return err
	}
	a.mu.Lock()
	a.toAck = a.toAck[len(req.AckedCommands):] // the server has these now
	a.mu.Unlock()
	if p := resp.Protocol; p != nil && p.Max < proto.Protocol && !a.warnedNewer {
		a.warnedNewer = true
		a.log.Warn("this agent is newer than the server: upgrade the server first", "agent_protocol", proto.Protocol, "server_max", p.Max)
	}
	if resp.Credentials != nil {
		if err := a.applyCredentials(*resp.Credentials); err != nil {
			return err
		}
	}
	if resp.Config != nil {
		if err := a.applyConfig(*resp.Config); err != nil {
			return err
		}
	}
	for _, c := range resp.Commands {
		a.queueCommand(c)
	}
	return nil
}

func (a *Agent) applyCredentials(c proto.Credentials) error {
	// Refused whole, before anything is written: the agent keeps the credentials it has.
	if err := checkCredentials(c); err != nil {
		return fmt.Errorf("refused the server's credentials: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(a.cfg.CredentialsDir, "repo.pass"), []byte(c.RepoPassword), 0o600); err != nil {
		return err
	}
	// An agent from before decision 041 kept an S3 key here. No host holds one now.
	_ = os.Remove(filepath.Join(a.cfg.CredentialsDir, "s3.env"))
	// The PostgreSQL connections' passwords (decision 055), root-only, beside it.
	if err := a.writePGSecrets(c.PostgreSQL); err != nil {
		return err
	}
	digest := credentialsDigest(append([]byte(c.RepoPassword), a.pgSecretsDigest()...))
	if err := writeFileAtomic(a.path("credentials.sha256"), []byte(digest), 0o600); err != nil {
		return err
	}
	if err := writeFileAtomic(a.path("credentials.version"), []byte(fmt.Sprint(c.Version)), 0o600); err != nil {
		return err
	}
	a.mu.Lock()
	a.credVer = c.Version
	a.mu.Unlock()
	a.log.Info("applied credentials", "version", c.Version)
	return nil
}

func credentialsDigest(pass []byte) string {
	sum := sha256.Sum256(pass)
	return hex.EncodeToString(sum[:])
}

// verifyCredentials checks, before each run, that the credential files still hold what the server sent
// (decision 032). They are Holdfast's own files. If someone changed them, the agent records it in the
// host's history and asks the server for them again: its next poll reports version 0, and the server
// sends the current ones. The run goes ahead, and its result shows whether the changed files worked.
func (a *Agent) verifyCredentials() {
	want, err := os.ReadFile(a.path("credentials.sha256"))
	if err != nil {
		return // credentials not received yet, or written by an agent from before this check
	}
	pass, err := os.ReadFile(filepath.Join(a.cfg.CredentialsDir, "repo.pass"))
	if err == nil && credentialsDigest(append(pass, a.pgSecretsDigest()...)) == strings.TrimSpace(string(want)) {
		return
	}
	a.mu.Lock()
	already := a.credVer == 0
	a.credVer = 0
	a.mu.Unlock()
	if already {
		return // reported once; the server's answer will repair them
	}
	_ = writeFileAtomic(a.path("credentials.version"), []byte("0"), 0o600)
	now := a.now().UTC()
	a.spool(proto.Event{Kind: proto.KindNotice, Status: proto.StatusWarning, Started: now, Finished: now, Revision: a.revision(),
		Error: "the credential files in " + a.cfg.CredentialsDir + " were changed or removed on the host; the agent is fetching them again from the server"})
}

func (a *Agent) applyConfig(hc proto.HostConfig) error {
	if hc.ComputeSHA256() != hc.SHA256 {
		return errors.New("the server sent a config that does not match its own hash")
	}
	if err := checkConfig(hc); err != nil {
		return fmt.Errorf("refused the server's config: %w", err)
	}
	b, _ := json.MarshalIndent(hc, "", "  ")
	if err := writeFileAtomic(a.path("config.json"), b, 0o600); err != nil {
		return err
	}
	a.mu.Lock()
	a.hc = &hc
	a.mu.Unlock()
	a.log.Info("applied config", "revision", hc.Revision, "jobs", len(hc.Jobs))
	nudge(a.wake)
	return nil
}

func (a *Agent) queueCommand(c proto.Command) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ran := a.done[c.ID]; ran {
		a.toAck = append(a.toAck, c.ID)
		return
	}
	// A command whose ID the server cannot have made is not stored, as its ID names its file. It is acknowledged, so
	// the server stops sending it, and failed, so the host's history shows it.
	p, err := fileIn(a.path("commands"), c.ID+".json")
	if err == nil {
		err = validCommandID(c.ID)
	}
	if err != nil {
		a.log.Error("refused a command from the server", "err", err)
		// The server keeps its commands in PostgreSQL, which stores no NUL in text: an ID with one was never stored
		// there, and acknowledging it would make the server refuse the whole poll, and every one after it.
		if !strings.ContainsRune(c.ID, 0) {
			a.toAck = append(a.toAck, c.ID)
		}
		// The same holds for an event: one holding a NUL would be refused, and sent again, for ever.
		noNUL := func(s string) string { return strings.ReplaceAll(s, "\x00", "�") }
		now := a.now().UTC()
		a.spool(proto.Event{Kind: noNUL(c.Kind), JobID: noNUL(c.JobID), CommandID: noNUL(c.ID), Status: proto.StatusFailed,
			Started: now, Finished: now, Error: "refused by this host: " + err.Error()})
		return
	}
	b, _ := json.Marshal(c)
	if err := writeFileAtomic(p, b, 0o600); err != nil {
		a.log.Error("storing command", "err", err)
		return
	}
	a.toAck = append(a.toAck, c.ID) // acknowledged on the next poll, now that it is on disk
	nudge(a.wake)
}

/* ---------------- spool ---------------- */

// spool keeps an event on disk until the server acknowledges it.
func (a *Agent) spool(ev proto.Event) {
	if ev.ID == "" {
		ev.ID = newID()
	}
	b, _ := json.Marshal(ev)
	name := fmt.Sprintf("%d-%s.json", a.now().UnixNano(), ev.ID)
	if err := writeFileAtomic(filepath.Join(a.path("spool"), name), b, 0o600); err != nil {
		a.log.Error("spooling event", "err", err)
	}
	a.log.Info("run finished", "kind", ev.Kind, "job", ev.JobID, "status", ev.Status, "snapshot", ev.SnapshotID, "error", ev.Error)
	nudge(a.flushNow)
}

func (a *Agent) flushLoop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.flushNow:
		}
		if err := a.flush(ctx); err != nil && ctx.Err() == nil {
			a.log.Warn("delivering events failed; they stay in the spool", "err", err)
		}
	}
}

func (a *Agent) flush(ctx context.Context) error {
	dir := a.path("spool")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var names []string
	var events []proto.Event
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var ev proto.Event
		if json.Unmarshal(b, &ev) != nil {
			continue
		}
		names, events = append(names, e.Name()), append(events, ev)
		if len(events) == 200 {
			break
		}
	}
	if len(events) == 0 {
		return nil
	}
	body, _ := json.Marshal(proto.EventsRequest{Events: events})
	rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var resp proto.EventsResponse
	if err := a.call(rctx, "/events", "", body, &resp); err != nil {
		return err
	}
	acked := map[string]bool{}
	for _, id := range resp.Acked {
		acked[id] = true
	}
	for i, ev := range events {
		if acked[ev.ID] {
			_ = os.Remove(filepath.Join(dir, names[i]))
		}
	}
	return nil
}

/* ---------------- scheduling and runs ---------------- */

func scheduleSHA(s schedule.Schedule) string {
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func randomDelay(minutes int) int {
	if minutes <= 0 {
		return 0
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(minutes*60)))
	if err != nil {
		return 0
	}
	return int(n.Int64())
}

// plan makes sure a job's next slot and its spread are chosen. Caller holds a.mu.
func (a *Agent) plan(j proto.JobConfig, now time.Time) *jobState {
	st := a.sched[j.ID]
	sha := scheduleSHA(j.Schedule)
	if st == nil {
		// A job that never ran runs at once (first backup right after enrollment).
		st = &jobState{ScheduleSHA: sha}
		a.sched[j.ID] = st
		return st
	}
	if st.ScheduleSHA != sha {
		st.ScheduleSHA, st.NextSlot = sha, time.Time{} // re-plan from the last handled slot
	}
	if st.NextSlot.IsZero() && !st.LastSlot.IsZero() {
		loc, err := j.Schedule.Location(time.Local)
		if err != nil {
			loc = time.Local
		}
		if next, ok := j.Schedule.Next(st.LastSlot, loc); ok {
			st.NextSlot = next
			st.NextDelayS = 0
			if j.Schedule.Spread.Enabled {
				st.NextDelayS = randomDelay(j.Schedule.Spread.Minutes)
			}
		}
	}
	return st
}

// due returns the most overdue job, if any. A slot missed while the agent was down is due at once and runs
// once, however many slots were missed.
func (a *Agent) due(now time.Time) (proto.JobConfig, *jobState, bool) {
	j, st, _, ok := a.dueRun(now)
	return j, st, ok
}

// dueRun is due, and says whether the run is a retry of a failed slot.
func (a *Agent) dueRun(now time.Time) (proto.JobConfig, *jobState, bool, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.hc == nil {
		return proto.JobConfig{}, nil, false, false
	}
	type cand struct {
		j     proto.JobConfig
		st    *jobState
		at    time.Time
		retry bool
	}
	var cands []cand
	for _, j := range a.hc.Jobs {
		st := a.plan(j, now)
		if st.LastSlot.IsZero() {
			// Never completed a slot: the first backup, or a first backup that was interrupted.
			cands = append(cands, cand{j, st, time.Time{}, false})
			continue
		}
		if !st.NextSlot.IsZero() {
			if at := st.NextSlot.Add(time.Duration(st.NextDelayS) * time.Second); !now.Before(at) {
				cands = append(cands, cand{j, st, at, false})
				continue
			}
		}
		if !st.RetryAt.IsZero() && !now.Before(st.RetryAt) {
			cands = append(cands, cand{j, st, st.RetryAt, true})
		}
	}
	a.saveSchedule()
	if len(cands) == 0 {
		return proto.JobConfig{}, nil, false, false
	}
	sort.Slice(cands, func(i, k int) bool { return cands[i].at.Before(cands[k].at) })
	return cands[0].j, cands[0].st, cands[0].retry, true
}

// planRetry schedules the next retry of a job whose run just failed, if a retry can help and still starts
// before the job's next slot; otherwise it clears the retries. Caller holds a.mu.
func (a *Agent) planRetry(j proto.JobConfig, st *jobState, end time.Time) {
	if st.LastStatus != proto.StatusFailed || !st.retryable || st.Retries >= len(RetryAfter) {
		st.Retries, st.RetryAt = 0, time.Time{}
		return
	}
	at := end.Add(RetryAfter[st.Retries])
	loc, err := j.Schedule.Location(time.Local)
	if err != nil {
		loc = time.Local
	}
	if next, ok := j.Schedule.Next(st.LastSlot, loc); ok && !at.Before(next) {
		st.Retries, st.RetryAt = 0, time.Time{} // the next slot comes first, and runs the job anyway
		return
	}
	st.RetryAt = at
}

// runRetry retries a failed scheduled backup. The schedule is not advanced: the retry belongs to the slot
// that failed.
func (a *Agent) runRetry(ctx context.Context, j proto.JobConfig, st *jobState) {
	a.mu.Lock()
	st.Retries++
	n := st.Retries
	st.RetryAt = time.Time{}
	a.saveSchedule()
	a.mu.Unlock()
	if !a.runBackup(ctx, j, "", nil, 0, n) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.planRetry(j, st, a.now())
	a.saveSchedule()
}

func (a *Agent) workLoop(ctx context.Context) {
	t := time.NewTicker(a.cfg.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.wake:
		}
		// One restic process per host: commands first, then due jobs, one at a time. While paused,
		// only pause and resume run; due slots wait, and are caught up once it ends.
		for ctx.Err() == nil {
			paused := a.isPaused()
			if c, ok := a.nextCommand(paused); ok {
				a.execCommand(ctx, c)
				continue
			}
			if paused {
				break
			}
			j, st, retry, ok := a.dueRun(a.now())
			if !ok {
				break
			}
			if retry {
				a.runRetry(ctx, j, st)
			} else {
				a.runScheduled(ctx, j, st)
			}
			a.checkIfDue(ctx, st)
		}
	}
}

// nextCommand returns a stored command to run; only a pause or a resume when onlyControl.
func (a *Agent) nextCommand(onlyControl bool) (proto.Command, bool) {
	entries, err := os.ReadDir(a.path("commands"))
	if err != nil {
		return proto.Command{}, false
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		p := filepath.Join(a.path("commands"), e.Name())
		b, err := os.ReadFile(p)
		var c proto.Command
		// queueCommand names each file after its command's ID, which finishCommand removes it by.
		if err != nil || json.Unmarshal(b, &c) != nil || e.Name() != c.ID+".json" {
			_ = os.Remove(p)
			continue
		}
		if onlyControl && c.Kind != proto.CommandPause && c.Kind != proto.CommandResume {
			continue
		}
		return c, true
	}
	return proto.Command{}, false
}

func (a *Agent) finishCommand(id string) {
	if p, err := fileIn(a.path("commands"), id+".json"); err == nil {
		_ = os.Remove(p)
	}
	a.mu.Lock()
	a.done[id] = a.now()
	for k, t := range a.done { // remember a week of command IDs
		if a.now().Sub(t) > 7*24*time.Hour {
			delete(a.done, k)
		}
	}
	b, _ := json.Marshal(a.done)
	a.mu.Unlock()
	_ = writeFileAtomic(a.path("commands-done.json"), b, 0o600)
}

func (a *Agent) execCommand(ctx context.Context, c proto.Command) {
	defer a.finishCommand(c.ID)
	switch c.Kind {
	case proto.CommandBackupNow:
		a.mu.Lock()
		var job *proto.JobConfig
		if a.hc != nil {
			for i := range a.hc.Jobs {
				if a.hc.Jobs[i].ID == c.JobID {
					job = &a.hc.Jobs[i]
				}
			}
		}
		a.mu.Unlock()
		if job == nil {
			now := a.now().UTC()
			a.spool(proto.Event{Kind: proto.KindBackup, JobID: c.JobID, CommandID: c.ID, Status: proto.StatusFailed, Started: now, Finished: now, Error: "unknown job"})
			return
		}
		a.runBackup(ctx, *job, c.ID, nil, 0, 0)
	case proto.CommandCheckNow:
		a.runCheck(ctx, c.ID, false)
	case proto.CommandPGTest:
		a.runPGTest(ctx, c)
	case proto.CommandRestore:
		a.runRestore(ctx, c)
	case proto.CommandPause:
		a.pause(c.ID, c.Until)
	case proto.CommandResume:
		a.resume()
		nudge(a.wake)
	default:
		now := a.now().UTC()
		a.spool(proto.Event{Kind: c.Kind, CommandID: c.ID, Status: proto.StatusFailed, Started: now, Finished: now, Error: "unknown command kind"})
	}
}

// runScheduled runs a due job and then advances its schedule. Slots of this job that came due
// while it ran are skipped and reported.
func (a *Agent) runScheduled(ctx context.Context, j proto.JobConfig, st *jobState) {
	var slot *time.Time
	a.mu.Lock()
	if !st.NextSlot.IsZero() {
		s := st.NextSlot
		slot = &s
	}
	delay := st.NextDelayS
	a.mu.Unlock()
	start := a.now()
	if !a.runBackup(ctx, j, "", slot, delay, 0) {
		return // shutdown mid-run: the marker stays and the next start reports "interrupted"
	}
	end := a.now()
	loc, err := j.Schedule.Location(time.Local)
	if err != nil {
		loc = time.Local
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	from := start
	if slot != nil && slot.Before(start) {
		from = *slot
	}
	// Every slot up to now is handled: missed ones were caught up by this run (once), and ones that
	// came due during it are skipped.
	passed := j.Schedule.Slots(from, end, loc)
	for _, s := range passed {
		if s.After(start) {
			s := s
			a.spool(proto.Event{Kind: proto.KindBackup, JobID: j.ID, Status: proto.StatusSkipped, ScheduledFor: &s, Started: s, Finished: s,
				Revision: a.revision(), Error: "the previous run of this job was still going"})
		}
	}
	st.LastSlot = end
	if len(passed) > 0 {
		st.LastSlot = passed[len(passed)-1]
	} else if slot != nil {
		st.LastSlot = *slot
	}
	if st.LastSlot.Before(end) && slot == nil {
		st.LastSlot = end // first run: the schedule starts from now
	}
	st.NextSlot, st.NextDelayS = time.Time{}, 0
	st.Retries = 0 // a new slot starts its own retries
	a.planRetry(j, st, end)
	a.saveSchedule()
}

func (a *Agent) revision() int64 {
	if a.hc == nil {
		return 0
	}
	return a.hc.Revision
}

// runner is restic on the host's own repository, through the server's gateway (decision 041).
func (a *Agent) runner() restic.Runner {
	if err := a.savePinned(); err != nil {
		a.log.Warn("restic cannot reach the gateway without the pinned server certificate", "err", err)
	}
	r := a.gatewayRunner(a.cfg.FQDN, filepath.Join(a.cfg.CredentialsDir, "repo.pass"), a.path("cache"))
	// A lock that a restic left behind when it was killed blocks this host's checks, and an exclusive one its backups,
	// until it is removed: restic never removes a stale lock by itself. restic unlock removes stale ones only.
	r.UnlockStale = true
	r.OnUnlock = func(rep string) { a.log.Info("removed stale restic locks", "restic", rep) }
	return r
}

// gatewayRunner is restic on a repository at the server's gateway: the agent's own certificate says who it is, and
// the pinned server certificate is the only root restic trusts.
func (a *Agent) gatewayRunner(fqdn, passwordFile, cacheDir string) restic.Runner {
	r := restic.Runner{Bin: a.cfg.ResticBin, Repo: gateway.RepoURL(a.cfg.Server, fqdn), PasswordFile: passwordFile, CacheDir: cacheDir,
		RetryLock: a.cfg.RetryLock, TLSClientCert: a.path(identityFile)}
	if a.cfg.CASHA256 != "" {
		r.CACert = a.path(serverCAFile)
	}
	return r
}

// serverCAFile is the pinned server certificate, as PEM, for restic's --cacert.
const serverCAFile = "server-ca.pem"

// savePinned writes the pinned server certificate for restic, if the server is pinned and it is not there yet.
func (a *Agent) savePinned() error {
	if a.cfg.CASHA256 == "" {
		return nil
	}
	if _, err := os.Stat(a.path(serverCAFile)); err == nil {
		return nil
	}
	pem, err := pin.PinnedPEM(a.cfg.Server, a.cfg.CASHA256)
	if err != nil {
		return fmt.Errorf("fetching the pinned server certificate for restic: %w", err)
	}
	return writeFileAtomic(a.path(serverCAFile), pem, 0o644)
}

func (a *Agent) mark(m runMarker) {
	b, _ := json.Marshal(m)
	if err := writeFileAtomic(a.path("running.json"), b, 0o600); err != nil {
		a.log.Error("writing the run marker", "err", err)
	}
}

// runBackup runs one backup and spools its event. retry is which retry this is, 0 for none. It returns false
// if the agent is shutting down.
func (a *Agent) runBackup(ctx context.Context, j proto.JobConfig, commandID string, slot *time.Time, delay, retry int) bool {
	a.verifyCredentials()
	started := a.now().UTC()
	a.mu.Lock()
	rev := a.revision()
	r := a.runner()
	st := a.sched[j.ID]
	if st != nil {
		st.LastAttempt = started
	}
	a.running = &proto.Running{Kind: proto.KindBackup, JobID: j.ID, Since: started}
	a.saveSchedule()
	a.mu.Unlock()
	a.mark(runMarker{Kind: proto.KindBackup, JobID: j.ID, CommandID: commandID, Started: started, Revision: rev})

	// The agent's own state (restic cache, spool, its key) is never backed up.
	excludes := append(append([]string(nil), j.Excludes...), a.cfg.StateDir)
	opts := restic.BackupOptions{Paths: j.Paths, Excludes: excludes, Host: a.cfg.FQDN, Tags: []string{"job=" + j.ID},
		LimitUploadKiB: j.LimitUploadKiB}
	var res restic.BackupResult
	var err error
	if j.Dump != "" { // a job from before 0.6.0, which removed dump jobs: no command runs (decision 052)
		err = fmt.Errorf("the job names the dump %q, but Holdfast 0.6 runs no command on a host (decision 052): "+
			"replace it with a paths job that backs up what the command writes", j.Dump)
	}
	var detail map[string]string
	if j.PostgreSQL != nil { // pg_dump or pg_dumpall, streamed into restic: one file, one snapshot (decision 055)
		var argv []string
		var file string
		if argv, file, err = a.pgDumpCommand(j); err == nil {
			opts = restic.BackupOptions{Host: a.cfg.FQDN, Tags: []string{"job=" + j.ID}, LimitUploadKiB: j.LimitUploadKiB, StdinCommand: argv, StdinFilename: file}
		}
		detail = map[string]string{"connection": j.PostgreSQL.Connection, "database": j.PostgreSQL.Database, "file": file}
		if j.PostgreSQL.Globals {
			detail["globals"] = "true"
		}
		if pf := a.pgFacts(ctx); pf != nil {
			detail["pg_dump"] = pf.Client
		}
	}
	timeout := a.runTimeout(j.Schedule)
	rctx, cancel := context.WithTimeout(ctx, timeout)
	if err == nil {
		res, err = r.Backup(rctx, opts)
	}
	timedOut := errors.Is(rctx.Err(), context.DeadlineExceeded)
	cancel()
	if ctx.Err() != nil {
		return false
	}
	ev := proto.Event{Kind: proto.KindBackup, JobID: j.ID, CommandID: commandID, ScheduledFor: slot, SpreadDelayS: delay,
		Started: started, Finished: a.now().UTC(), Revision: rev, Detail: detail}
	if retry > 0 {
		if ev.Detail == nil {
			ev.Detail = map[string]string{}
		}
		ev.Detail["retry"] = fmt.Sprintf("%d of %d", retry, len(RetryAfter))
	}
	switch {
	case timedOut:
		ev.Status, ev.ResticExit = proto.StatusFailed, restic.ExitCode(err)
		ev.Error = fmt.Sprintf("the backup ran for %s, its schedule's longest gap, and was stopped so the host's other jobs can run", timeout)
		a.unlockStale(ctx)
	case err != nil:
		ev.Status, ev.Error, ev.ResticExit = proto.StatusFailed, err.Error(), restic.ExitCode(err)
	case res.Incomplete:
		ev.Status, ev.Error, ev.ResticExit = proto.StatusWarning, res.Warnings, restic.ExitIncomplete
	default:
		ev.Status = proto.StatusSuccess
	}
	if err == nil {
		ev.SnapshotID, ev.FilesNew, ev.FilesChanged, ev.BytesAdded = res.SnapshotID, res.FilesNew, res.FilesChanged, res.DataAdded
		ev.TotalFiles, ev.TotalBytes = res.TotalFilesProcessed, res.TotalBytesProcessed
	}
	a.mu.Lock()
	if st != nil {
		st.LastStatus = ev.Status
		st.retryable = !timedOut // a run stopped at its timeout already took the whole gap
	}
	a.running = nil
	a.saveSchedule()
	a.mu.Unlock()
	a.spool(ev)
	_ = os.Remove(a.path("running.json"))
	return true
}

// recoverInterrupted turns a leftover run marker (agent killed, host crashed) into an explicit
// "interrupted" event, then removes stale restic locks only.
func (a *Agent) recoverInterrupted(ctx context.Context) {
	b, err := os.ReadFile(a.path("running.json"))
	if err != nil {
		return
	}
	var m runMarker
	if json.Unmarshal(b, &m) == nil {
		a.spool(proto.Event{Kind: m.Kind, JobID: m.JobID, CommandID: m.CommandID, Status: proto.StatusInterrupted, Started: m.Started,
			Finished: a.now().UTC(), Revision: m.Revision, Error: "the agent stopped before the run finished (crash, reboot or kill)"})
		a.mu.Lock()
		if st := a.sched[m.JobID]; st != nil {
			st.LastStatus = proto.StatusInterrupted
			a.saveSchedule()
		}
		a.mu.Unlock()
	}
	_ = os.Remove(a.path("running.json"))
	a.unlockStale(ctx)
}

/* ---------------- the repository check (decision 030) ---------------- */

// checkState is check.json (decision 060): when the daily check last started, and what a check that did not pass
// left to do. Last moves only when a daily check starts, so a retry or a check on request never pushes the next daily
// check out.
type checkState struct {
	Last     time.Time `json:"last"`               // when the daily check last started: the next is due 23 hours later
	Part     string    `json:"part,omitempty"`     // the part of the data the next check reads, n/m; empty: the date's
	Failed   string    `json:"failed,omitempty"`   // why the newest check did not pass (checkReason); empty: it passed
	FailedAt time.Time `json:"failed_at,omitzero"` // when it ended
	Retries  int       `json:"retries,omitempty"`  // retries started since the last daily check
	RetryAt  time.Time `json:"retry_at,omitzero"`  // a retry runs after the first backup at or after it; zero: none is due
}

// part is the part of the data the next check reads, n/cycle: the one that has not passed yet, or the date's when there
// is none, or when the cycle changed under it (restic refuses 25/10).
func (c checkState) part(now time.Time, cycle int) string {
	var n, m int
	if _, err := fmt.Sscanf(c.Part, "%d/%d", &n, &m); err == nil && m == cycle && n >= 1 && n <= m {
		return c.Part
	}
	return fmt.Sprintf("%d/%d", now.YearDay()%cycle+1, cycle)
}

// nextPart is the part after n/m, which the next check reads once n/m has passed.
func nextPart(p string) string {
	var n, m int
	if _, err := fmt.Sscanf(p, "%d/%d", &n, &m); err != nil || m < 1 {
		return ""
	}
	return fmt.Sprintf("%d/%d", n%m+1, m)
}

// checkRetries is how many retries a check that did not pass gets, by why (decision 060). A lock that is still held
// goes away by itself, and a retry reads no data until it does. An error, or a check stopped with the agent, is tried
// once more, on the same part of the data: damage fails again and keeps alerting. A check that ran out of time or was
// killed would only cost as much again.
func checkRetries(reason string) int {
	switch reason {
	case "locked":
		return 3
	case "damaged", "error", "interrupted":
		return 1
	}
	return 0
}

// checkReason says why a check did not pass: locked (restic exit 11, a lock that is still held), killed (by a signal,
// such as the OOM killer), damaged (restic found errors in the repository), or error (anything else, such as the
// network).
func checkReason(err error) string {
	var re *restic.Error
	switch {
	case restic.ExitCode(err) == restic.ExitLocked:
		return "locked"
	case errors.As(err, &re) && re.Killed:
		return "killed"
	case strings.Contains(err.Error(), "repository contains errors"):
		return "damaged"
	}
	return "error"
}

// retryAt is when the next retry of a check that did not pass is due, or zero when it gets none: an hour after it
// ended (check_retry_after), then two, then four.
func (a *Agent) retryAt(c checkState, reason string, end time.Time) time.Time {
	if c.Retries >= checkRetries(reason) {
		return time.Time{}
	}
	wait := a.cfg.CheckRetryAfter
	if wait <= 0 {
		wait = time.Hour
	}
	return end.Add(wait << c.Retries)
}

// slotFrom is the first scheduled backup at or after t, after which a check due at t runs; zero without one.
func (a *Agent) slotFrom(t time.Time) time.Time {
	var first time.Time
	if a.hc == nil {
		return first
	}
	for _, j := range a.hc.Jobs {
		loc, err := j.Schedule.Location(time.Local)
		if err != nil {
			loc = time.Local
		}
		if s, ok := j.Schedule.Next(t.Add(-time.Nanosecond), loc); ok && (first.IsZero() || s.Before(first)) {
			first = s
		}
	}
	return first
}

func (a *Agent) saveCheck(c checkState) {
	b, _ := json.Marshal(c)
	if err := writeFileAtomic(a.path("check.json"), b, 0o600); err != nil {
		a.log.Error("writing check.json", "err", err)
	}
}

// checkIfDue runs a repository check after a backup that succeeded: the daily one, at most once in 23 hours, or the
// retry of one that did not pass, once it is due (decision 060). It runs in the agent's one-restic-at-a-time loop.
// restic check takes an exclusive lock, but here it can never meet this host's own backups.
func (a *Agent) checkIfDue(ctx context.Context, st *jobState) {
	a.mu.Lock()
	on := a.hc != nil && a.hc.Check != nil && a.hc.Check.CycleDays > 0
	ok := st != nil && (st.LastStatus == proto.StatusSuccess || st.LastStatus == proto.StatusWarning)
	c := a.check
	a.mu.Unlock()
	if !on || !ok {
		return
	}
	switch now := a.now(); {
	case now.Sub(c.Last) >= 23*time.Hour:
		a.runCheck(ctx, "", false)
	case !c.RetryAt.IsZero() && !now.Before(c.RetryAt):
		a.runCheck(ctx, "", true)
	}
}

// checkTimeout bounds a check: the shortest run timeout of the host's jobs, so a slow check delays the
// most frequent job by at most one of its gaps.
func (a *Agent) checkTimeout() time.Duration {
	t := 24 * time.Hour
	if a.hc != nil {
		for _, j := range a.hc.Jobs {
			t = min(t, a.runTimeout(j.Schedule))
		}
	}
	return t
}

// runCheck runs restic check --read-data-subset n/cycle and reports it: the daily check (commandID empty, retry
// false), the retry of one that did not pass, or a check on request. Every check reads the part of the data that has
// not passed yet, and only a check that passes moves on to the next part, so a damaged part keeps failing until it is
// repaired (decision 060). A check that fails is reported as failed: the repository may be damaged. It returns false
// on shutdown.
func (a *Agent) runCheck(ctx context.Context, commandID string, retry bool) bool {
	a.verifyCredentials()
	started := a.now().UTC()
	a.mu.Lock()
	cycle := 30 // a check on request reads a subset too, even with daily checks off
	daily := a.hc != nil && a.hc.Check != nil && a.hc.Check.CycleDays > 0
	if daily {
		cycle = a.hc.Check.CycleDays
	}
	r, rev, timeout := a.runner(), a.revision(), a.checkTimeout()
	c := a.check
	subset, retryOf := c.part(started, cycle), c.FailedAt
	switch {
	case retry:
		c.Retries++
	case commandID == "":
		c.Last, c.Retries = started, 0 // the daily check: the next is due 23 hours from now, with retries of its own
	}
	// Written before restic starts, as if the agent were stopped during the check: after a restart it neither checks
	// again at once nor forgets that a check is due, and a retry keeps the retries its failure has left.
	pending := c.Failed
	if pending == "" {
		pending = "interrupted"
	}
	c.RetryAt = a.retryAt(c, pending, started)
	a.check = c
	a.running = &proto.Running{Kind: proto.KindCheck, Since: started}
	a.mu.Unlock()
	a.saveCheck(c)
	a.mark(runMarker{Kind: proto.KindCheck, CommandID: commandID, Started: started, Revision: rev})

	rctx, cancel := context.WithTimeout(ctx, timeout)
	err := r.Check(rctx, subset)
	timedOut := errors.Is(rctx.Err(), context.DeadlineExceeded)
	cancel()
	if ctx.Err() != nil {
		return false
	}
	ev := proto.Event{Kind: proto.KindCheck, CommandID: commandID, Status: proto.StatusSuccess, Started: started, Finished: a.now().UTC(), Revision: rev,
		Detail: map[string]string{"read_data_subset": subset}}
	if retry {
		ev.Detail["retry"] = fmt.Sprint(c.Retries)
		if !retryOf.IsZero() {
			ev.Detail["retry_of"] = retryOf.UTC().Format(time.RFC3339)
		}
	}
	reason := ""
	switch {
	case timedOut:
		reason = "timeout"
		ev.Status, ev.ResticExit = proto.StatusFailed, restic.ExitCode(err)
		ev.Error = fmt.Sprintf("the check of subset %s ran for %s and was stopped", subset, timeout)
		a.unlockStale(ctx)
	case err != nil:
		reason = checkReason(err)
		ev.Status, ev.ResticExit, ev.Error = proto.StatusFailed, restic.ExitCode(err), "check of subset "+subset+": "+err.Error()
	}
	a.mu.Lock()
	if reason == "" {
		c.Part, c.Failed, c.FailedAt, c.Retries, c.RetryAt = nextPart(subset), "", time.Time{}, 0, time.Time{}
	} else {
		c.Part, c.Failed, c.FailedAt = subset, reason, ev.Finished
		c.RetryAt = a.retryAt(c, reason, ev.Finished)
		// What comes next, for the agent's recent runs: a retry, or the next daily check, after the first backup due.
		next, isRetry := c.RetryAt, true
		if next.IsZero() && daily {
			next, isRetry = c.Last.Add(23*time.Hour), false
		}
		ev.Detail["reason"] = reason
		if s := a.slotFrom(next); !next.IsZero() && !s.IsZero() {
			ev.Detail["next_check"], ev.Detail["next_is_retry"] = s.UTC().Format(time.RFC3339), fmt.Sprint(isRetry)
		}
	}
	a.check = c
	a.running = nil
	a.mu.Unlock()
	a.saveCheck(c)
	a.spool(ev)
	_ = os.Remove(a.path("running.json"))
	return true
}

// unlockStale removes stale restic locks only (never --remove-all), after a run that did not end
// normally.
func (a *Agent) unlockStale(ctx context.Context) {
	a.mu.Lock()
	r := a.runner()
	a.mu.Unlock()
	if r.Repo == "" {
		return
	}
	if out, err := r.Unlock(ctx); err != nil {
		a.log.Warn("removing stale locks failed", "err", err)
	} else {
		a.log.Info("removed stale locks after a run that did not finish", "restic", out)
	}
}

// RunTimeout is how long one backup may run: its schedule's longest gap, and at least an hour. A
// longer run would only skip its own next slots, and it would hold up the host's other jobs, since the
// agent runs one restic at a time (decision 030).
func RunTimeout(s schedule.Schedule) time.Duration {
	return max(s.LongestGap(), time.Hour)
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
