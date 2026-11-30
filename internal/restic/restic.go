// Package restic is a thin, explicit wrapper around the restic CLI.
//
// Holdfast never re-implements the repository format: every byte goes through restic, so a
// repository stays restorable with the plain restic binary if Holdfast is gone (decision 001).
//
// Rules this package enforces (CLAUDE.md):
//   - passwords are passed by file, never in argv;
//   - restic never inherits RESTIC_* or AWS_* variables from the parent process;
//   - unlock only ever removes stale locks (never --remove-all);
//   - forget takes exact snapshot IDs only, never a policy: what to forget is decided by the server's
//     retention, behind the 7-day protection (M3, decision 015). ForgetPlan asks restic, with --dry-run,
//     what a policy would keep, and changes nothing. Only the server's maintenance calls Forget and Prune;
//     agents never do (decision 007).
package restic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// PinnedVersion is the restic that Holdfast is tested with. The agent's package ships it
// (decision 032), and the server warns about a host that reports another version. Keep it equal to
// RESTIC_VERSION in the Makefile.
const PinnedVersion = "0.19.1"

// DefaultBin is where the agent's and the server's packages put that restic (decision 032). It is the
// default of restic_bin in agent.yaml and server.yaml.
const DefaultBin = "/usr/libexec/holdfast/restic"

// Exit codes documented by restic.
const (
	ExitOK         = 0
	ExitFatal      = 1
	ExitIncomplete = 3 // snapshot written, but some source files could not be read
	ExitNoRepo     = 10
	ExitLocked     = 11
	ExitBadPass    = 12
)

// Runner runs restic against exactly one repository.
type Runner struct {
	Bin          string        // path to restic; "restic" on PATH when empty
	Repo         string        // RESTIC_REPOSITORY
	PasswordFile string        // RESTIC_PASSWORD_FILE
	CacheDir     string        // RESTIC_CACHE_DIR; restic's default when empty
	Env          []string      // extra variables, e.g. AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY
	RetryLock    time.Duration // --retry-lock; 0 means fail at once when locked
	// NoLock reads without creating a lock (--no-lock). The server's reads (snapshot lists, files,
	// changes, find) use it, so they never wait for an agent's check or delay a backup.
	NoLock bool
	// Options are restic's extended options (-o key=value), such as rclone.program for the vault's source.
	Options []string
	// From is a source repository, for init --copy-chunker-params and copy (the vault, decision 039).
	From *Source
	// CACert is a PEM file of the only certificate trusted for a rest: repository (--cacert), and TLSClientCert a PEM
	// file of the certificate and key restic connects with (--tls-client-cert): the agent's, at the gateway
	// (decision 041). Paths, not secrets.
	CACert, TLSClientCert string
	// UnlockStale removes stale locks with restic unlock, after a command that met one (exit 11), which then runs once
	// more, and after a restic killed by a signal (staleLocks). OnUnlock, if set, gets restic's report of each unlock
	// that removed a lock.
	UnlockStale bool
	OnUnlock    func(report string)
}

// Source is the repository a copy reads: its location and its password file. Its credentials go in Env
// (for an rclone: repository, rclone's RCLONE_CONFIG_* variables).
type Source struct {
	Repo         string
	PasswordFile string
}

// Error carries restic's exit code and the tail of its stderr.
type Error struct {
	Code   int
	Stderr string
	Killed bool // restic was killed by a signal, so it had no time to remove its lock (Code is -1)
}

func (e *Error) Error() string {
	return fmt.Sprintf("restic exit %d: %s", e.Code, strings.TrimSpace(e.Stderr))
}

// ExitCode returns restic's exit code for err, or -1 if err is not a restic exit.
func ExitCode(err error) int {
	var re *Error
	if errors.As(err, &re) {
		return re.Code
	}
	return -1
}

func (r Runner) bin() string {
	if r.Bin != "" {
		return r.Bin
	}
	return "restic"
}

func (r Runner) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "RESTIC_") || strings.HasPrefix(kv, "AWS_") {
			continue // never inherit credentials from the parent process
		}
		env = append(env, kv)
	}
	env = append(env, "RESTIC_REPOSITORY="+r.Repo, "RESTIC_PASSWORD_FILE="+r.PasswordFile, "RESTIC_PROGRESS_FPS=0.2")
	if r.CacheDir != "" {
		env = append(env, "RESTIC_CACHE_DIR="+r.CacheDir)
	}
	if r.From != nil {
		env = append(env, "RESTIC_FROM_REPOSITORY="+r.From.Repo, "RESTIC_FROM_PASSWORD_FILE="+r.From.PasswordFile)
	}
	return append(env, r.Env...)
}

// run executes restic and returns stdout; the last 8 KiB of stderr go into the error. With UnlockStale, a command that
// met a stale lock runs once more after restic unlock removed it (staleLocks).
func (r Runner) run(ctx context.Context, args ...string) ([]byte, error) {
	var stdout bytes.Buffer
	err := r.exec(ctx, &stdout, args...)
	if r.staleLocks(ctx, args, err) {
		stdout.Reset()
		err = r.exec(ctx, &stdout, args...)
	}
	return stdout.Bytes(), err
}

// exec runs restic once, with its stdout going to w.
func (r Runner) exec(ctx context.Context, w io.Writer, args ...string) error {
	// Global flags go before the subcommand: after "--" restic would read them as paths.
	for _, o := range r.Options {
		args = append([]string{"-o", o}, args...)
	}
	if r.CACert != "" {
		args = append([]string{"--cacert", r.CACert}, args...)
	}
	if r.TLSClientCert != "" {
		args = append([]string{"--tls-client-cert", r.TLSClientCert}, args...)
	}
	if r.NoLock {
		args = append([]string{"--no-lock"}, args...)
	} else if r.RetryLock > 0 {
		args = append([]string{"--retry-lock", r.RetryLock.String()}, args...)
	}
	cmd := exec.CommandContext(ctx, r.bin(), args...)
	cmd.Env = r.env()
	// When ctx ends, restic gets SIGINT first, so it removes its own lock. It is killed if it has not
	// exited within a minute.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = time.Minute
	stderr := &tailBuffer{max: 8192}
	cmd.Stdout, cmd.Stderr = w, stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		ws, _ := ee.Sys().(syscall.WaitStatus)
		return &Error{Code: ee.ExitCode(), Stderr: stderr.String(), Killed: ws.Signaled()}
	}
	return err
}

// removedLocks is restic unlock's report, "successfully removed 2 locks". It prints nothing when no lock was stale.
var removedLocks = regexp.MustCompile(`successfully removed (\d+) lock`)

// staleLocks deals, with UnlockStale, with the locks a failed command met or left, and says whether to run it once
// more. restic never removes a stale lock by itself: a command that meets one fails with exit 11 every time, until
// restic unlock removes it. So:
//   - after exit 11, it runs restic unlock, and says yes if that removed a lock;
//   - after a restic killed by a signal (SIGKILL, the OOM killer, a broken pipe), which had no time to remove its own
//     lock, it runs restic unlock, and says no.
//
// restic unlock removes stale locks only (never --remove-all): one older than 30 minutes, while a running restic
// renews its own every 5, or one made on this host by a process that is gone. A live lock stays, and the command
// fails as before. On shutdown (ctx done) it does nothing: the agent removes stale locks when it starts again.
func (r Runner) staleLocks(ctx context.Context, args []string, err error) bool {
	var re *Error
	if !r.UnlockStale || r.NoLock || len(args) == 0 || args[0] == "unlock" || ctx.Err() != nil || !errors.As(err, &re) {
		return false
	}
	switch {
	case re.Code == ExitLocked:
		n, _ := r.RemoveStaleLocks(ctx)
		return n > 0
	case re.Killed:
		_, _ = r.RemoveStaleLocks(ctx)
	}
	return false
}

// RemoveStaleLocks runs restic unlock, which removes stale locks only, and gives its report to OnUnlock when it removed
// one. It returns how many it removed.
func (r Runner) RemoveStaleLocks(ctx context.Context) (int, error) {
	out, err := r.Unlock(ctx)
	if err != nil {
		return 0, err
	}
	n := 0
	if m := removedLocks.FindStringSubmatch(out); m != nil {
		n, _ = strconv.Atoi(m[1])
	}
	if n > 0 && r.OnUnlock != nil {
		r.OnUnlock(out)
	}
	return n, nil
}

// Version returns restic's version, such as "0.19.1".
func (r Runner) Version(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, r.bin(), "version")
	cmd.Env = r.env()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("restic version: %w", err)
	}
	f := strings.Fields(string(out)) // "restic 0.19.1 compiled with go1.24 on linux/amd64"
	if len(f) < 2 || f[0] != "restic" {
		return "", fmt.Errorf("restic version: unexpected output %q", strings.TrimSpace(string(out)))
	}
	return f[1], nil
}

// Init creates the repository unless it exists already, and says whether it created it.
func (r Runner) Init(ctx context.Context) (created bool, err error) {
	if _, err := r.run(ctx, "cat", "config"); err == nil {
		return false, nil
	}
	if _, err := r.run(ctx, "init"); err != nil {
		return false, err
	}
	return true, nil
}

// InitFrom creates the repository, unless it exists, with the chunker parameters of r.From, so copies from it
// deduplicate (decision 039). It says whether it created it. before, unless nil, runs first when the repository is to
// be made, and stops it with its error: restic init makes a missing bucket itself, owned by the key it runs with, so
// the server tests the storage there, as it does before every init.
func (r Runner) InitFrom(ctx context.Context, before func() error) (created bool, err error) {
	if r.From == nil {
		return false, errors.New("InitFrom needs a source repository")
	}
	if _, err := r.run(ctx, "cat", "config"); err == nil {
		return false, nil
	}
	if before != nil {
		if err := before(); err != nil {
			return false, err
		}
	}
	if _, err := r.run(ctx, "init", "--copy-chunker-params"); err != nil {
		return false, err
	}
	return true, nil
}

// Copy copies snapshots of r.From into the repository: restic copy, which skips those copied already. The
// vault runs it with NoLock, since its key may only read the source (decision 039).
func (r Runner) Copy(ctx context.Context, ids []string) error {
	if r.From == nil {
		return errors.New("Copy needs a source repository")
	}
	_, err := r.run(ctx, append([]string{"copy", "--"}, ids...)...)
	return err
}

// BackupOptions describes one backup run.
type BackupOptions struct {
	Paths    []string
	Excludes []string
	Tags     []string
	Host     string
	Time     *time.Time // restic --time; the e2e tests use it to inject a clock
	// LimitUploadKiB is restic's --limit-upload in KiB/s; 0: none.
	LimitUploadKiB int
	// StdinCommand, for a PostgreSQL job (decision 055), is run by restic, and what it prints is stored as one file,
	// StdinFilename: --stdin-from-command. A command that fails makes no snapshot. Paths and Excludes are then unused.
	StdinCommand  []string
	StdinFilename string
}

// BackupResult is restic's JSON summary.
type BackupResult struct {
	SnapshotID          string `json:"snapshot_id"`
	FilesNew            int64  `json:"files_new"`
	FilesChanged        int64  `json:"files_changed"`
	FilesUnmodified     int64  `json:"files_unmodified"`
	DataAdded           int64  `json:"data_added"`
	TotalFilesProcessed int64  `json:"total_files_processed"`
	TotalBytesProcessed int64  `json:"total_bytes_processed"`
	Incomplete          bool   `json:"-"` // exit 3: some files could not be read
	Warnings            string `json:"-"`
}

// Backup runs restic backup. Exit 3 returns a result with Incomplete set: never a silent success.
func (r Runner) Backup(ctx context.Context, o BackupOptions) (BackupResult, error) {
	args := []string{"backup", "--json"}
	if o.Host != "" {
		args = append(args, "--host", o.Host)
	}
	for _, t := range o.Tags {
		args = append(args, "--tag", t)
	}
	for _, e := range o.Excludes {
		args = append(args, "--exclude", e)
	}
	if o.Time != nil {
		args = append(args, "--time", o.Time.Format("2006-01-02 15:04:05"))
	}
	if o.LimitUploadKiB > 0 {
		args = append(args, "--limit-upload", strconv.Itoa(o.LimitUploadKiB))
	}
	if len(o.StdinCommand) > 0 {
		args = append(args, "--stdin-from-command", "--stdin-filename", o.StdinFilename, "--")
		args = append(args, o.StdinCommand...)
	} else {
		args = append(args, "--")
		args = append(args, o.Paths...)
	}

	out, err := r.run(ctx, args...)
	res, perr := parseSummary(out)
	if err != nil {
		if ExitCode(err) == ExitIncomplete && perr == nil {
			res.Incomplete, res.Warnings = true, err.Error()
			return res, nil
		}
		return res, err
	}
	if perr != nil {
		return res, fmt.Errorf("restic backup succeeded but its summary was unreadable: %w", perr)
	}
	return res, nil
}

func parseSummary(out []byte) (BackupResult, error) {
	var res BackupResult
	found := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var probe struct {
			MessageType string `json:"message_type"`
		}
		if json.Unmarshal(sc.Bytes(), &probe) != nil || probe.MessageType != "summary" {
			continue
		}
		if err := json.Unmarshal(sc.Bytes(), &res); err != nil {
			return res, err
		}
		found = true
	}
	if !found || res.SnapshotID == "" {
		return res, errors.New("no summary with snapshot_id in restic output")
	}
	return res, nil
}

// Snapshot is one entry of restic snapshots --json.
type Snapshot struct {
	ID       string           `json:"id"`
	ShortID  string           `json:"short_id"`
	Time     time.Time        `json:"time"`
	Hostname string           `json:"hostname"`
	Tags     []string         `json:"tags"`
	Paths    []string         `json:"paths"`
	Parent   string           `json:"parent"`
	Original string           `json:"original,omitempty"` // a copy's source snapshot (restic copy)
	Summary  *SnapshotSummary `json:"summary"`            // restic 0.17 and later
	// KeptBy is why a forget plan keeps the snapshot, in restic's words, such as "daily snapshot". Only
	// ForgetPlan fills it in.
	KeptBy []string `json:"-"`
}

// SnapshotSummary is what restic recorded about the backup that made a snapshot.
type SnapshotSummary struct {
	BackupStart         time.Time `json:"backup_start"`
	BackupEnd           time.Time `json:"backup_end"`
	DataAdded           int64     `json:"data_added"`
	DataAddedPacked     int64     `json:"data_added_packed"` // as stored: compressed
	TotalFilesProcessed int64     `json:"total_files_processed"`
	TotalBytesProcessed int64     `json:"total_bytes_processed"`
}

// Node is one file system entry in a snapshot: names and metadata, never contents.
type Node struct {
	Name        string    `json:"name"`
	Type        string    `json:"type"` // file, dir, symlink, dev, chardev, fifo, socket
	Path        string    `json:"path"`
	UID         uint32    `json:"uid"`
	GID         uint32    `json:"gid"`
	User        string    `json:"user,omitempty"`
	Group       string    `json:"group,omitempty"`
	Size        uint64    `json:"size"`
	Mode        uint32    `json:"mode"`
	Permissions string    `json:"permissions"`
	MTime       time.Time `json:"mtime"`
	LinkTarget  string    `json:"link_target,omitempty"` // restic ls does not print it in 0.19
}

// Ls lists one directory of a snapshot: its direct children, not the directory itself and not deeper.
func (r Runner) Ls(ctx context.Context, snapshot, dir string) ([]Node, error) {
	out, err := r.run(ctx, "ls", "--json", "--long", "--", snapshot, dir)
	if err != nil {
		return nil, err
	}
	nodes := []Node{}
	err = eachJSONLine(out, func(line []byte) error {
		var probe struct {
			StructType string `json:"struct_type"`
			Path       string `json:"path"`
		}
		if json.Unmarshal(line, &probe) != nil || probe.StructType != "node" || probe.Path == dir {
			return nil
		}
		var n Node
		if err := json.Unmarshal(line, &n); err != nil {
			return err
		}
		nodes = append(nodes, n)
		return nil
	})
	return nodes, err
}

// Change is one path in restic diff: "+" added, "-" removed, "M" content changed, "U" metadata changed,
// "T" type changed, "?" bitrot.
type Change struct {
	Path     string `json:"path"`
	Modifier string `json:"modifier"`
}

// DiffStats are restic diff's totals.
type DiffStats struct {
	ChangedFiles int `json:"changed_files"`
	Added        struct {
		Files int   `json:"files"`
		Dirs  int   `json:"dirs"`
		Bytes int64 `json:"bytes"`
	} `json:"added"`
	Removed struct {
		Files int   `json:"files"`
		Dirs  int   `json:"dirs"`
		Bytes int64 `json:"bytes"`
	} `json:"removed"`
}

// Diff compares two snapshots, metadata changes included (spec §5.3).
func (r Runner) Diff(ctx context.Context, from, to string) ([]Change, DiffStats, error) {
	out, err := r.run(ctx, "diff", "--json", "--metadata", "--", from, to)
	if err != nil {
		return nil, DiffStats{}, err
	}
	changes := []Change{}
	var stats DiffStats
	err = eachJSONLine(out, func(line []byte) error {
		var probe struct {
			MessageType string `json:"message_type"`
		}
		if json.Unmarshal(line, &probe) != nil {
			return nil
		}
		switch probe.MessageType {
		case "change":
			var c Change
			if err := json.Unmarshal(line, &c); err != nil {
				return err
			}
			changes = append(changes, c)
		case "statistics":
			return json.Unmarshal(line, &stats)
		}
		return nil
	})
	return changes, stats, err
}

// Found is one snapshot's matches in restic find.
type Found struct {
	Snapshot string `json:"snapshot"`
	Matches  []Node `json:"matches"`
}

// FindOptions are restic find's options Holdfast offers: --ignore-case, and the modification times --oldest and
// --newest, zero for no bound.
type FindOptions struct {
	IgnoreCase     bool
	Oldest, Newest time.Time
}

// Find looks for a name pattern in every snapshot. restic reads --oldest and --newest in its own time zone, which is
// this process's: it inherits the environment.
func (r Runner) Find(ctx context.Context, pattern string, o FindOptions, snapshots ...string) ([]Found, error) {
	args := []string{"find", "--json"}
	if o.IgnoreCase {
		args = append(args, "--ignore-case")
	}
	if !o.Oldest.IsZero() {
		args = append(args, "--oldest", o.Oldest.Local().Format(time.DateTime))
	}
	if !o.Newest.IsZero() {
		args = append(args, "--newest", o.Newest.Local().Format(time.DateTime))
	}
	for _, id := range snapshots {
		args = append(args, "--snapshot", id)
	}
	out, err := r.run(ctx, append(args, "--", pattern)...)
	if err != nil {
		return nil, err
	}
	found := []Found{}
	if len(bytes.TrimSpace(out)) == 0 {
		return found, nil
	}
	return found, json.Unmarshal(out, &found)
}

// RepoKey is one password (key) of the repository, from restic key list.
type RepoKey struct {
	ID       string `json:"id"`
	Current  bool   `json:"current"`
	UserName string `json:"userName"`
	HostName string `json:"hostName"`
	Created  string `json:"created"`
}

// Keys lists the repository's keys (decision 032: a key added outside Holdfast is reported).
func (r Runner) Keys(ctx context.Context) ([]RepoKey, error) {
	out, err := r.run(ctx, "key", "list", "--json")
	if err != nil {
		return nil, err
	}
	var keys []RepoKey
	return keys, json.Unmarshal(out, &keys)
}

// AddKey adds a password to the repository, read from a file: never from argv. It returns the new key's
// ID. Only the server's rotation uses it.
func (r Runner) AddKey(ctx context.Context, newPasswordFile string) (string, error) {
	before, err := r.Keys(ctx)
	if err != nil {
		return "", err
	}
	if _, err := r.run(ctx, "key", "add", "--new-password-file", newPasswordFile); err != nil {
		return "", err
	}
	after, err := r.Keys(ctx)
	if err != nil {
		return "", err
	}
	known := map[string]bool{}
	for _, k := range before {
		known[k.ID] = true
	}
	for _, k := range after {
		if !known[k.ID] {
			return k.ID, nil
		}
	}
	return "", errors.New("restic key add: no new key in the repository")
}

// RemoveKey removes one password from the repository. restic refuses to remove the key that opened it.
func (r Runner) RemoveKey(ctx context.Context, id string) error {
	_, err := r.run(ctx, "key", "remove", "--", id)
	return err
}

func eachJSONLine(out []byte, fn func([]byte) error) error {
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		if err := fn(sc.Bytes()); err != nil {
			return err
		}
	}
	return sc.Err()
}

// Snapshots lists snapshots that carry all the given tags.
func (r Runner) Snapshots(ctx context.Context, tags ...string) ([]Snapshot, error) {
	args := []string{"snapshots", "--json"}
	if len(tags) > 0 {
		args = append(args, "--tag", strings.Join(tags, ","))
	}
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var s []Snapshot
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, err
	}
	return s, nil
}

// StoredSize is restic stats --mode raw-data: the data a set of snapshots uses, each piece once.
type StoredSize struct {
	TotalSize             int64 `json:"total_size"` // as it is stored: compressed
	TotalUncompressedSize int64 `json:"total_uncompressed_size"`
	SnapshotsCount        int64 `json:"snapshots_count"`
}

// Stored returns what the snapshots with a tag take in the repository, each piece of data counted once (restic
// stats --mode raw-data). With no such snapshot it is zero.
func (r Runner) Stored(ctx context.Context, tag string) (StoredSize, error) {
	out, err := r.run(ctx, "stats", "--mode", "raw-data", "--json", "--tag", tag)
	if err != nil {
		return StoredSize{}, err
	}
	var s StoredSize
	if err := json.Unmarshal(out, &s); err != nil {
		return StoredSize{}, err
	}
	return s, nil
}

// Check verifies the repository structure and re-reads a subset of the pack data. subset uses
// restic's syntax, such as "3/30" for day 3 of a 30-day cycle; empty checks structure only.
func (r Runner) Check(ctx context.Context, subset string) error {
	args := []string{"check"}
	if subset != "" {
		args = append(args, "--read-data-subset", subset)
	}
	_, err := r.run(ctx, args...)
	return err
}

// Unlock removes stale locks only, and returns restic's report of what it removed. It never passes
// --remove-all. A lock is stale when it is older than 30 minutes, or when it was made on this host by a
// process that no longer exists.
func (r Runner) Unlock(ctx context.Context) (string, error) {
	out, err := r.run(ctx, "unlock")
	return strings.TrimSpace(string(out)), err
}

// Restore restores a snapshot into target, keeping metadata. --sparse keeps holes in sparse files and
// --verify re-reads what was restored. M1 uses it only in tests; restores through the agent are M2.
func (r Runner) Restore(ctx context.Context, snapshot, target string, include []string) error {
	args := []string{"restore", "--target", target, "--sparse", "--verify"}
	for _, inc := range include {
		args = append(args, "--include", inc)
	}
	_, err := r.run(ctx, append(args, "--", snapshot)...)
	return err
}

// ForgetPlan asks restic what a retention policy keeps among the snapshots with the tag, grouped by host
// only, without changing anything (--dry-run). It returns the snapshots it would keep and the
// ones it would remove. It runs with --no-lock: without it, restic takes an exclusive lock even for a dry run.
func (r Runner) ForgetPlan(ctx context.Context, tag string, policy []string) (keep, remove []Snapshot, err error) {
	r.NoLock = true
	args := append([]string{"forget", "--dry-run", "--json", "--tag", tag, "--group-by", "host"}, policy...)
	out, err := r.run(ctx, args...)
	if err != nil {
		return nil, nil, err
	}
	var groups []struct {
		Keep    []Snapshot `json:"keep"`
		Remove  []Snapshot `json:"remove"`
		Reasons []struct {
			Snapshot Snapshot `json:"snapshot"`
			Matches  []string `json:"matches"`
		} `json:"reasons"`
	}
	if len(bytes.TrimSpace(out)) > 0 {
		if err := json.Unmarshal(out, &groups); err != nil {
			return nil, nil, fmt.Errorf("restic forget --dry-run: %w", err)
		}
	}
	keep, remove = []Snapshot{}, []Snapshot{}
	for _, g := range groups {
		why := map[string][]string{}
		for _, r := range g.Reasons {
			why[r.Snapshot.ID] = r.Matches
		}
		for _, sn := range g.Keep {
			sn.KeptBy = why[sn.ID]
			keep = append(keep, sn)
		}
		remove = append(remove, g.Remove...)
	}
	return keep, remove, nil
}

// IDs returns the snapshots' IDs.
func IDs(snaps []Snapshot) []string {
	out := make([]string, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, s.ID)
	}
	return out
}

// Forget removes exactly these snapshots. Their data is freed by the next Prune.
func (r Runner) Forget(ctx context.Context, ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	_, err := r.run(ctx, append([]string{"forget", "--"}, ids...)...)
	return err
}

// PruneReport is what restic said a prune freed. restic 0.19.1 has no JSON output for prune, so Freed is
// read from its "total prune:" line, as restic prints it (such as "2.164 KiB"). It is empty if restic did
// not print that line.
type PruneReport struct {
	Freed     string `json:"freed"`
	Remaining string `json:"remaining"`
}

// Prune frees the data no snapshot uses any more.
func (r Runner) Prune(ctx context.Context) (PruneReport, error) {
	out, err := r.run(ctx, "prune")
	return parsePrune(string(out)), err
}

func parsePrune(out string) PruneReport {
	var p PruneReport
	size := func(line string) string {
		if i := strings.LastIndex(line, "/"); i >= 0 {
			return strings.TrimSpace(line[i+1:])
		}
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		switch line = strings.TrimSpace(line); {
		case strings.HasPrefix(line, "total prune:"):
			p.Freed = size(line)
		case strings.HasPrefix(line, "remaining:"):
			p.Remaining = size(line)
		}
	}
	return p
}

// RestoreOptions describe one restore through the agent.
type RestoreOptions struct {
	Target    string
	Include   []string // restore only these
	Exclude   []string // leave these out
	DryRun    bool
	Overwrite string // restic's --overwrite: always, if-changed, if-newer or never; empty: restic's default
	// ExcludeXattr are extended attributes restic neither restores nor removes (--exclude-xattr). A file with no
	// SELinux label in the snapshot (a dump, or another host's file) keeps the one it gets: SELinux refuses its
	// removal, and restic would fail.
	ExcludeXattr []string
}

// OverwriteModes are restic's own choices for a file that exists already.
var OverwriteModes = []string{"always", "if-changed", "if-newer", "never"}

// RestoreSummary is restic restore's JSON summary.
type RestoreSummary struct {
	TotalFiles    int64 `json:"total_files"`
	FilesRestored int64 `json:"files_restored"`
	FilesSkipped  int64 `json:"files_skipped"`
	TotalBytes    int64 `json:"total_bytes"`
	BytesRestored int64 `json:"bytes_restored"`
}

// RestoreWith restores a snapshot, keeping metadata: --sparse keeps holes, and --verify re-reads what was
// written. A dry run writes nothing and reports what would be restored.
func (r Runner) RestoreWith(ctx context.Context, snapshot string, o RestoreOptions) (RestoreSummary, error) {
	args := []string{"restore", "--target", o.Target, "--json"}
	if o.DryRun {
		args = append(args, "--dry-run")
	} else {
		args = append(args, "--sparse", "--verify")
	}
	for _, p := range o.Include {
		args = append(args, "--include", p)
	}
	for _, p := range o.Exclude {
		args = append(args, "--exclude", p)
	}
	if o.Overwrite != "" {
		args = append(args, "--overwrite", o.Overwrite)
	}
	for _, x := range o.ExcludeXattr {
		args = append(args, "--exclude-xattr", x)
	}
	out, err := r.run(ctx, append(args, "--", snapshot)...)
	var sum RestoreSummary
	found := false
	_ = eachJSONLine(out, func(line []byte) error {
		var probe struct {
			MessageType string `json:"message_type"`
		}
		if json.Unmarshal(line, &probe) == nil && probe.MessageType == "summary" && json.Unmarshal(line, &sum) == nil {
			found = true
		}
		return nil
	})
	if err != nil {
		return sum, err
	}
	if !found {
		return sum, errors.New("restic restore printed no summary")
	}
	return sum, nil
}

// Dump writes one file of a snapshot to w, as restic dump does: a PostgreSQL dump on its way into pg_restore
// (decision 055). Nothing is written to disk. A dump that meets a stale lock runs once more after restic unlock removed
// it (staleLocks): restic takes its lock before it writes anything, so w has had nothing yet.
func (r Runner) Dump(ctx context.Context, snapshot, path string, w io.Writer) error {
	args := []string{"dump", "--", snapshot, path}
	err := r.exec(ctx, w, args...)
	if r.staleLocks(ctx, args, err) {
		err = r.exec(ctx, w, args...)
	}
	return err
}

// SnapshotInfo returns one snapshot.
func (r Runner) SnapshotInfo(ctx context.Context, id string) (Snapshot, error) {
	out, err := r.run(ctx, "snapshots", "--json", "--", id)
	if err != nil {
		return Snapshot{}, err
	}
	var s []Snapshot
	if err := json.Unmarshal(out, &s); err != nil {
		return Snapshot{}, err
	}
	if len(s) != 1 {
		return Snapshot{}, fmt.Errorf("snapshot %s not found", id)
	}
	return s[0], nil
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.buf) }
