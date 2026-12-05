package server

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"filippo.io/age"

	"github.com/kabsdk/holdfast/internal/config"
	"github.com/kabsdk/holdfast/internal/restic"
	"github.com/kabsdk/holdfast/internal/server/creds"
	"github.com/kabsdk/holdfast/internal/server/storage"
	"github.com/kabsdk/holdfast/internal/server/store"
)

// Operating Holdfast:
//   - escrow: each host's repository password, encrypted to an offline age key, in escrow/<fqdn>.age in the
//     bucket (decision 036);
//   - size: once a day, each host's prefix is listed with its versions;
//   - rotate: after a compromise, the agent's certificate revoked at once, then a new repository password and a new
//     enrollment code, which the server finishes by itself when it cannot at once (decision 061);
//   - decommission: a removed host's repository is deleted, 7 days after an admin asked for it.

const (
	escrowRetry         = 15 * time.Minute // a failed escrow write is tried again after this
	sizeEach            = 24 * time.Hour
	sizeRetry           = time.Hour
	decommissionRetry   = time.Hour
	DecommissionWait    = 7 * 24 * time.Hour // like every other deletion (CLAUDE.md)
	rotateLockWait      = 10 * time.Minute   // how long restic waits for a backup's lock when the old key is removed
	EscrowFormatVersion = "holdfast-escrow-1"
)

// operating is the state of the background work here.
type operating struct {
	escrowMu    sync.Mutex  // one escrow write at a time, so an older password never lands after a newer one
	measuring   atomic.Bool // a size listing is under way
	decommiting atomic.Bool // a decommission is under way
	rotationMu  sync.Mutex
	rotationAt  map[string]time.Time // when rotationDue last tried what a host's rotation left
}

func (o *operating) rotationDue(fqdn string, now time.Time) bool {
	o.rotationMu.Lock()
	defer o.rotationMu.Unlock()
	t, ok := o.rotationAt[fqdn]
	return !ok || now.Sub(t) >= rotationRetry
}

func (o *operating) rotationTried(fqdn string, now time.Time) {
	o.rotationMu.Lock()
	defer o.rotationMu.Unlock()
	if o.rotationAt == nil {
		o.rotationAt = map[string]time.Time{}
	}
	o.rotationAt[fqdn] = now
}

func (o *operating) rotationAsked(fqdn string) {
	o.rotationMu.Lock()
	defer o.rotationMu.Unlock()
	delete(o.rotationAt, fqdn)
}

/* ---------------- escrow ---------------- */

// EscrowFile is what escrow/<fqdn>.age holds once decrypted with the offline key:
//
//	age -d -i key.txt web01.example.com.age
//
// The S3 key is not in it: the admin made it, and can make a new one (decision 036).
type EscrowFile struct {
	Format             string    `json:"format"`
	FQDN               string    `json:"fqdn"`
	Repository         string    `json:"repository"`
	RepoPassword       string    `json:"repo_password"`
	CredentialsVersion int       `json:"credentials_version"`
	WrittenAt          time.Time `json:"written_at"`
}

// escrowOn says whether server.yaml names an age recipient.
func (s *Server) escrowOn() bool { return s.set.Escrow.AgeRecipient != "" }

// writeEscrow writes a host's escrow file with its current password, and records the outcome. Without a
// recipient it does nothing. A failure is kept for the host's page, and tried again later.
func (s *Server) writeEscrow(ctx context.Context, fqdn string) error {
	if !s.escrowOn() {
		return nil
	}
	s.op.escrowMu.Lock()
	defer s.op.escrowMu.Unlock()
	q := s.st.Q()
	h, err := q.GetHost(ctx, fqdn)
	if err != nil {
		return err
	}
	c, err := q.GetCredentials(ctx, fqdn)
	if err != nil {
		return err
	}
	now := s.now()
	data, err := s.sealEscrow(c, now)
	if err == nil {
		err = s.bucket.PutEscrow(ctx, fqdn, data)
	}
	failure := ""
	if err != nil {
		failure = err.Error()
	}
	if rerr := q.RecordEscrow(ctx, fqdn, c.Version, now, failure); rerr != nil {
		return errors.Join(err, rerr)
	}
	switch {
	case err == nil:
		_ = q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "escrow.written", FQDN: fqdn,
			Detail: map[string]any{"credentials_version": c.Version, "object": storage.EscrowKey(fqdn)}})
	case h.Escrow.Error == "": // the first failure is audited; the host's page shows the rest
		s.log.Warn("writing the escrow file failed", "host", fqdn, "err", err)
		_ = q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "escrow.write_failed", FQDN: fqdn,
			Detail: map[string]any{"credentials_version": c.Version, "error": failure}})
	}
	return err
}

// sealEscrow encrypts a host's escrow file to the recipient. The server can encrypt, never decrypt.
func (s *Server) sealEscrow(c store.SealedCredentials, now time.Time) ([]byte, error) {
	rcpt, err := age.ParseX25519Recipient(s.set.Escrow.AgeRecipient)
	if err != nil {
		return nil, err
	}
	pw, err := s.seal.Open(c.RepoPassword, c.FQDN)
	if err != nil {
		return nil, err
	}
	plain, err := json.MarshalIndent(EscrowFile{Format: EscrowFormatVersion, FQDN: c.FQDN, Repository: c.Repository, RepoPassword: pw,
		CredentialsVersion: c.Version, WrittenAt: now.UTC()}, "", "  ")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, rcpt)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(append(plain, '\n')); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// escrowDue writes the escrow file of every host whose file does not hold its current password: a new host
// whose first write failed, a rotated password, or every host when a recipient is first set.
func (s *Server) escrowDue(ctx context.Context) {
	if !s.escrowOn() {
		return
	}
	hosts, err := s.st.Q().ListHosts(ctx)
	if err != nil {
		return
	}
	now := s.now()
	for _, h := range hosts {
		if h.Escrow.Current || decommissioned(h) || (h.Escrow.TriedAt != nil && now.Sub(*h.Escrow.TriedAt) < escrowRetry) {
			continue
		}
		_ = s.writeEscrow(ctx, h.FQDN)
	}
}

func decommissioned(h store.Host) bool { return h.Decommission != nil && h.Decommission.DoneAt != nil }

/* ---------------- size ---------------- */

// measureDue lists each host's prefix with its versions once a day, in the background.
func (s *Server) measureDue(ctx context.Context) {
	if !s.op.measuring.CompareAndSwap(false, true) {
		return
	}
	hosts, err := s.st.Q().ListHosts(ctx)
	if err != nil {
		s.op.measuring.Store(false)
		return
	}
	now := s.now()
	var due []string
	for _, h := range hosts {
		wait := sizeEach - storageCheckSkew
		if h.SizeError != "" {
			wait = sizeRetry
		}
		// A decommissioned host whose old versions are past their date is listed every hour, so that it can be deleted
		// soon after S3 expires them (decision 063).
		if d := h.Decommission; decommissioned(h) && d.GoneAt != nil && !now.Before(*d.GoneAt) && (h.Size == nil || !h.Size.Empty()) {
			wait = sizeRetry
		}
		// Once more as soon as the first backup is there, so a new host's size and its jobs' show the same day; and as
		// soon as a decommission is done, so the host's page shows what S3 still keeps of it.
		if h.SizeTriedAt == nil || now.Sub(*h.SizeTriedAt) >= wait || (h.FirstBackupAt != nil && h.SizeTriedAt.Before(*h.FirstBackupAt)) ||
			(decommissioned(h) && h.SizeTriedAt.Before(*h.Decommission.DoneAt)) {
			due = append(due, h.FQDN)
		}
	}
	go func() {
		defer s.op.measuring.Store(false)
		for _, fqdn := range due {
			s.measure(ctx, fqdn)
		}
	}()
}

// measure lists one host's prefix and keeps the result. A decommissioned host has no repository, so no jobs to
// measure; its size only says what S3 still keeps, which an admin waits for before deleting it (decision 063).
func (s *Server) measure(ctx context.Context, fqdn string) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	sz, err := s.bucket.Size(ctx, fqdn)
	failure := ""
	if err != nil {
		failure = err.Error()
		s.log.Warn("measuring the repository failed", "host", fqdn, "err", err)
	}
	if err := s.st.Q().RecordSize(ctx, fqdn, sz, s.now(), failure); err != nil {
		s.log.Error("recording the repository's size", "host", fqdn, "err", err)
	}
	if h, err := s.st.Q().GetHost(ctx, fqdn); err == nil && decommissioned(h) {
		return
	}
	s.measureJobs(ctx, fqdn)
}

// measureJobs asks restic what each of a host's jobs takes in its repository: restic stats --mode raw-data of the
// job's snapshots, each piece of data once, as stored. Jobs share data, so together they can take more than the
// repository holds. A job without snapshots has no size; one restic could not measure keeps its last, and the next
// day's measurement tries again.
func (s *Server) measureJobs(ctx context.Context, fqdn string) {
	q := s.st.Q()
	head, err := s.head(ctx, q)
	if err != nil {
		s.log.Warn("measuring the jobs: reading the config failed", "host", fqdn, "err", err)
		return
	}
	jobs := make([]string, 0, len(head.Config.Hosts[fqdn].Jobs))
	for id := range head.Config.Hosts[fqdn].Jobs {
		jobs = append(jobs, id)
	}
	sort.Strings(jobs)
	sizes, failed := map[string]int64{}, []string{}
	if len(jobs) > 0 {
		r, cleanup, err := s.readRunner(ctx, fqdn)
		if err != nil {
			s.log.Warn("measuring the jobs: opening the repository failed", "host", fqdn, "err", err)
			return
		}
		defer cleanup()
		for _, id := range jobs {
			st, err := r.Stored(ctx, "job="+id)
			if err != nil {
				s.log.Warn("measuring a job failed", "host", fqdn, "job", id, "err", err)
				failed = append(failed, id)
				continue
			}
			if st.SnapshotsCount > 0 {
				sizes[id] = st.TotalSize
			}
		}
	}
	if err := q.RecordJobSizes(ctx, fqdn, sizes, failed, s.now()); err != nil {
		s.log.Error("recording the jobs' sizes", "host", fqdn, "err", err)
	}
}

/* ---------------- rotate ---------------- */

const (
	rotationRetry   = 15 * time.Minute // what a rotation left is tried again after this (rotationDue)
	rotationTimeout = 30 * time.Minute // one try at it: two restic key commands, each waiting up to rotateLockWait
)

// RotateInput is why the password is rotated, for the audit log.
type RotateInput struct {
	Message string `json:"message"`
}

// RotateResult is the outcome of RotateHost.
type RotateResult struct {
	// Revoked is always true: the agent's certificate is revoked first, whatever else runs (decision 061).
	Revoked bool `json:"revoked"`
	// Pending is true while the new password is not set yet: Holdfast sets it by itself, and the host can enroll
	// again only once it is.
	Pending            bool        `json:"pending"`
	CredentialsVersion int         `json:"credentials_version,omitempty"`
	NewKey             string      `json:"new_key,omitempty"` // the repository key of the new password
	RemovedKeys        []string    `json:"removed_keys"`      // the old password's key, and any left by an unfinished rotation
	Enrollment         *Enrollment `json:"enrollment,omitempty"`
	Escrowed           bool        `json:"escrowed"` // the escrow file holds the new password
	// Warning says, in a few words, what is not done yet, such as the new password while a prune runs, or an old key
	// that could not be removed. Holdfast finishes both by itself. Error is why the new password could not be set, as
	// restic said it.
	Warning string `json:"warning,omitempty"`
	Error   string `json:"error,omitempty"`
}

// RotateHost is what to do when a host is compromised (decision 061):
//  1. at once, the agent's certificate is revoked, with the host's open enrollment codes: the host gets nothing
//     more, not even its own repository, whatever else runs;
//  2. a new repository password is added to the repository and opens it, and the server stores it;
//  3. the old password's key is removed from the repository;
//  4. the escrow file is written again, and a new enrollment code issued.
//
// Steps 2 to 4 need the repository to themselves. While a forget or prune runs on the host, or when step 2 fails, the
// host stays cut off and the server does them by itself (rotationDue). No enrollment code is issued until the new
// password is stored, so the host never gets the old one again; then `holdfast agent enroll-code` gives one. The new
// password is stored before the old key is removed, so a crash in between never leaves the repository without a
// password the server has. An old key that could not be removed stays on record, and the server removes it by itself.
func (s *Server) RotateHost(ctx context.Context, a Actor, fqdn string, in RotateInput) (RotateResult, error) {
	if s.set.IsVault() {
		return RotateResult{}, fmt.Errorf("a compromised host is rotated on the server's pages; its off-site copies have a password of their own, which the host never had: %w", ErrConflict)
	}
	h, err := s.st.Q().GetHost(ctx, fqdn)
	if err != nil {
		return RotateResult{}, fmt.Errorf("host %s: %w", fqdn, err)
	}
	if h.State == "retired" {
		return RotateResult{}, fmt.Errorf("host %s is removed; add it again before rotating its password: %w", fqdn, ErrConflict)
	}
	now := s.now()
	err = s.st.InTx(ctx, func(q *store.Q) error {
		if err := q.RevokeAgent(ctx, fqdn, "revoked:"+hex.EncodeToString(creds.Random(16))); err != nil {
			return err
		}
		if err := q.RevokeEnrollmentCodes(ctx, fqdn, now); err != nil {
			return err
		}
		if err := q.RequestRotation(ctx, fqdn, a.Name, in.Message, now); err != nil {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "agent.revoked", FQDN: fqdn,
			Detail: map[string]any{"agent_certificate": "unpinned", "for": "rotation", "message": in.Message}})
	})
	if err != nil {
		return RotateResult{}, err
	}
	s.op.rotationAsked(fqdn)
	res := RotateResult{Revoked: true, Pending: true, RemovedKeys: []string{}}
	if !s.maintBusy.acquire(fqdn) {
		res.Warning = "a forget or prune runs on the repository: Holdfast sets the new password by itself once it is done"
		return res, nil
	}
	defer s.maintBusy.release(fqdn)
	if err := s.rotatePassword(ctx, a, fqdn, a.Name, in.Message, true, &res); err != nil {
		if rerr := s.st.Q().RotationTried(ctx, fqdn, s.now(), err.Error()); rerr != nil {
			s.log.Error("recording a rotation's try", "host", fqdn, "err", rerr)
		}
		res.Warning, res.Error = "the new password could not be set yet: Holdfast tries again by itself", err.Error()
	}
	return res, nil
}

// rotatePassword is a rotation's steps 2 to 4 (RotateHost), for a host whose certificate is revoked. The caller holds
// the host's maintenance slot. issue is whether to issue the enrollment code: only when a person waits for it.
func (s *Server) rotatePassword(ctx context.Context, a Actor, fqdn, requestedBy, message string, issue bool, res *RotateResult) error {
	h, err := s.st.Q().GetHost(ctx, fqdn)
	if err != nil {
		return err
	}
	old, cleanup, err := s.maintRunner(ctx, fqdn)
	if err != nil {
		return err
	}
	defer cleanup()
	old.RetryLock = rotateLockWait
	// An earlier rotation's old key that could not be removed goes first, with the current password.
	if h.RepoKeyRetiring != "" {
		if err := s.removeOldKey(ctx, a, old, fqdn, h.RepoKeyRetiring); err != nil {
			return fmt.Errorf("an earlier rotation left key %s, which the old password opens, and it cannot be removed: %w", h.RepoKeyRetiring, err)
		}
		res.RemovedKeys = append(res.RemovedKeys, h.RepoKeyRetiring)
	}
	keys, err := old.Keys(ctx)
	if err != nil {
		return fmt.Errorf("listing the repository's keys: %w", err)
	}
	oldKey := ""
	for _, k := range keys {
		if k.Current {
			oldKey = k.ID
		}
	}
	if oldKey == "" {
		return errors.New("restic key list shows no key for the current password")
	}

	pw := creds.NewPassword()
	pf, pfCleanup, err := s.passwordFile(fqdn, pw)
	if err != nil {
		return err
	}
	defer pfCleanup()
	newKey, err := old.AddKey(ctx, pf)
	if err != nil {
		return fmt.Errorf("adding the new password: %w", err)
	}
	next := old
	next.PasswordFile = pf
	if nk, err := next.Keys(ctx); err != nil || !slices.ContainsFunc(nk, func(k restic.RepoKey) bool { return k.ID == newKey && k.Current }) {
		return fmt.Errorf("the new password does not open the repository (%v); nothing was changed, and key %s may be removed", err, newKey)
	}

	now := s.now()
	code := creds.NewEnrollmentCode()
	expires := now.Add(EnrollmentTTL)
	detail := map[string]any{"new_key": newKey, "old_key": oldKey, "agent_certificate": "unpinned", "message": message}
	if requestedBy != a.Name {
		detail["requested_by"] = requestedBy
	}
	err = s.st.InTx(ctx, func(q *store.Q) error {
		c, err := q.GetCredentials(ctx, fqdn)
		if err != nil {
			return err
		}
		c.Version++
		c.RepoPassword, c.CreatedAt = s.seal.Seal(pw, fqdn), now
		if err := q.PutCredentials(ctx, c); err != nil {
			return err
		}
		res.CredentialsVersion = c.Version
		detail["credentials_version"] = c.Version
		if err := q.StartRotation(ctx, fqdn, newKey, oldKey); err != nil {
			return err
		}
		if err := q.PasswordRotated(ctx, fqdn); err != nil {
			return err
		}
		if err := q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "host.rotated", FQDN: fqdn, Detail: detail}); err != nil {
			return err
		}
		if !issue {
			return nil
		}
		if err := q.CreateEnrollmentCode(ctx, newID(), fqdn, creds.HashToken(creds.NormaliseCode(code)), now, expires, a.Name); err != nil {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "enrollment.code_issued", FQDN: fqdn, Detail: map[string]any{"expires_at": expires}})
	})
	if err != nil {
		return fmt.Errorf("storing the new password (key %s was added to the repository and may be removed): %w", newKey, err)
	}
	res.Pending, res.NewKey = false, newKey
	if issue {
		e := s.enrollment(fqdn, code, expires)
		res.Enrollment = &e
	}

	// The old key goes, with the new password: restic refuses to remove the key that opened the repository.
	var warnings []string
	if err := s.removeOldKey(ctx, a, next, fqdn, oldKey); err != nil {
		warnings = append(warnings, fmt.Sprintf("the old password still opens the repository: key %s could not be removed (%v); Holdfast removes it by itself", oldKey, err))
	} else {
		res.RemovedKeys = append(res.RemovedKeys, oldKey)
	}
	if err := s.writeEscrow(ctx, fqdn); err != nil {
		warnings = append(warnings, "the escrow file could not be written: "+err.Error()+"; it is tried again")
	}
	if h2, err := s.st.Q().GetHost(ctx, fqdn); err == nil {
		res.Escrowed = h2.Escrow.Current
	}
	res.Warning = strings.Join(warnings, "; ")
	return nil
}

// rotationDue finishes, by itself, what a rotation left (decision 061): the new password of a host whose certificate
// was revoked while a forget or prune ran, or whose password step failed; and an old key that could not be removed.
// Each is tried in the background, never while a forget or prune runs on the host, and again after rotationRetry.
func (s *Server) rotationDue(ctx context.Context) {
	if !s.isLeader() || s.set.IsVault() {
		return
	}
	hosts, err := s.st.Q().ListHosts(ctx)
	if err != nil {
		return
	}
	now := s.now()
	for _, h := range hosts {
		if h.State == "retired" || (h.Rotation == nil && h.RepoKeyRetiring == "") || !s.op.rotationDue(h.FQDN, now) ||
			(h.Rotation != nil && h.Rotation.TriedAt != nil && now.Sub(*h.Rotation.TriedAt) < rotationRetry) {
			continue
		}
		if !s.maintBusy.acquire(h.FQDN) {
			continue // the run's end lets the next pass try
		}
		s.op.rotationTried(h.FQDN, now)
		go func(h store.Host) {
			defer s.maintBusy.release(h.FQDN)
			ctx, cancel := context.WithTimeout(s.background(), rotationTimeout)
			defer cancel()
			if h.Rotation == nil {
				r, cleanup, err := s.maintRunner(ctx, h.FQDN)
				if err == nil {
					r.RetryLock = rotateLockWait
					err = s.removeOldKey(ctx, systemActor, r, h.FQDN, h.RepoKeyRetiring)
					cleanup()
				}
				if err != nil {
					s.log.Warn("removing a rotated-out key failed; it is tried again", "host", h.FQDN, "key", h.RepoKeyRetiring, "err", err)
				}
				return
			}
			res := RotateResult{RemovedKeys: []string{}}
			err := s.rotatePassword(ctx, systemActor, h.FQDN, h.Rotation.RequestedBy, h.Rotation.Message, false, &res)
			failure := ""
			if err != nil {
				failure = err.Error()
				s.log.Warn("setting a rotated host's new password failed; it is tried again", "host", h.FQDN, "err", err)
				if rerr := s.st.Q().RotationTried(context.Background(), h.FQDN, s.now(), failure); rerr != nil {
					s.log.Error("recording a rotation's try", "host", h.FQDN, "err", rerr)
				}
				return
			}
			s.log.Info("a rotated host has its new password", "host", h.FQDN, "key", res.NewKey, "warning", res.Warning)
		}(h)
	}
}

// removeOldKey removes a rotated-out key from the repository, unless it is gone already, and records that.
func (s *Server) removeOldKey(ctx context.Context, a Actor, r restic.Runner, fqdn, key string) error {
	keys, err := r.Keys(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(keys, func(k restic.RepoKey) bool { return k.ID == key }) {
		if err := r.RemoveKey(ctx, key); err != nil {
			return err
		}
	}
	return s.st.InTx(ctx, func(q *store.Q) error {
		if err := q.FinishRotation(ctx, fqdn, key); err != nil {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "repository.key_removed", FQDN: fqdn,
			Detail: map[string]any{"key": key, "reason": "its password was rotated"}})
	})
}

/* ---------------- decommission ---------------- */

// DecommissionInput confirms a decommission.
type DecommissionInput struct {
	Confirm string `json:"confirm"` // the host's FQDN, typed out
	Message string `json:"message"`
}

// Decommission asks for a removed host's repository to be deleted, after DecommissionWait. Only a retired
// host can be decommissioned, and only by an admin who types its FQDN.
func (s *Server) Decommission(ctx context.Context, a Actor, fqdn string, in DecommissionInput) (store.Decommission, error) {
	if strings.TrimSpace(in.Confirm) != fqdn {
		return store.Decommission{}, &ValidationError{config.Problems{{Path: "confirm", Message: "type the host's FQDN, " + fqdn + ", to confirm"}}}
	}
	h, err := s.st.Q().GetHost(ctx, fqdn)
	if err != nil {
		return store.Decommission{}, fmt.Errorf("host %s: %w", fqdn, err)
	}
	switch {
	case h.State != "retired":
		return store.Decommission{}, fmt.Errorf("only a removed host can be decommissioned; remove %s first (holdfast agent remove): %w", fqdn, ErrConflict)
	case decommissioned(h):
		return store.Decommission{}, fmt.Errorf("host %s was decommissioned on %s: %w", fqdn, h.Decommission.DoneAt.Format(time.DateOnly), ErrConflict)
	case h.Decommission != nil:
		return store.Decommission{}, fmt.Errorf("the decommission of %s is waiting already, until %s: %w", fqdn, h.Decommission.DueAt.Format(time.DateTime), ErrConflict)
	}
	now := s.now()
	due := now.Add(DecommissionWait)
	err = s.st.InTx(ctx, func(q *store.Q) error {
		if err := q.RequestDecommission(ctx, fqdn, a.Name, now, due); err != nil {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "host.decommission_requested", FQDN: fqdn,
			Detail: map[string]any{"due_at": due, "message": in.Message}})
	})
	if err != nil {
		return store.Decommission{}, err
	}
	h, err = s.st.Q().GetHost(ctx, fqdn)
	if err != nil || h.Decommission == nil {
		return store.Decommission{}, err
	}
	return *h.Decommission, nil
}

// CancelDecommission cancels a decommission that is still waiting.
func (s *Server) CancelDecommission(ctx context.Context, a Actor, fqdn string, in RemoveInput) error {
	return s.st.InTx(ctx, func(q *store.Q) error {
		if err := q.CancelDecommission(ctx, fqdn); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("no decommission of %s is waiting: %w", fqdn, ErrConflict)
			}
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "host.decommission_cancelled", FQDN: fqdn,
			Detail: map[string]any{"message": in.Message}})
	})
}

// DeleteInput confirms the deletion of a host.
type DeleteInput struct {
	Confirm string `json:"confirm"` // the host's FQDN, typed out
	Message string `json:"message"`
}

// DeleteHost deletes a host's records: only a decommissioned host's, once S3 keeps none of its data as the server last
// measured it, and only when an admin asks, typing its FQDN. Nothing deletes a host by itself (decision 063). Its
// entries in the audit log stay, with one more, host.deleted.
func (s *Server) DeleteHost(ctx context.Context, a Actor, fqdn string, in DeleteInput) error {
	if strings.TrimSpace(in.Confirm) != fqdn {
		return &ValidationError{config.Problems{{Path: "confirm", Message: "type the host's FQDN, " + fqdn + ", to confirm"}}}
	}
	if !s.maintBusy.acquire(fqdn) {
		return fmt.Errorf("Holdfast is working on %s's repository; try again in a minute: %w", fqdn, ErrConflict)
	}
	defer s.maintBusy.release(fqdn)
	return s.st.InTx(ctx, func(q *store.Q) error {
		h, err := q.LockHost(ctx, fqdn)
		if err != nil {
			return fmt.Errorf("host %s: %w", fqdn, err)
		}
		if why := deleteBlocked(h, s.set.IsVault()); why != "" {
			return fmt.Errorf("%s cannot be deleted yet: %s: %w", fqdn, why, ErrConflict)
		}
		if err := q.DeleteHostRecords(ctx, fqdn); err != nil {
			return err
		}
		d := h.Decommission
		return q.Audit(ctx, store.AuditEntry{Actor: a.Name, Source: a.Source, Action: "host.deleted", FQDN: fqdn,
			Detail: map[string]any{"message": in.Message, "requested_by": d.RequestedBy, "requested_at": d.RequestedAt,
				"decommissioned_at": d.DoneAt, "objects_deleted": d.Objects, "found_empty_at": h.Size.At}})
	})
}

// deleteBlocked says, in a sentence, why a host cannot be deleted yet, or nothing once it can: the steps before it, in
// order, then what S3 still keeps. The API's view of a host carries it, and DeleteHost refuses with it.
func deleteBlocked(h store.Host, vault bool) string {
	day := func(t time.Time) string { return t.UTC().Format("2006-01-02") }
	at := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04 UTC") }
	d := h.Decommission
	switch {
	case h.RemovedAt == nil && vault:
		return "remove it first, once the server has removed all its jobs; then decommission it, which deletes its copies' repository after 7 days"
	case h.RemovedAt == nil:
		return "remove it first, then decommission it, which deletes its repository after 7 days"
	case h.State != "retired":
		return "it is removed, and waits for its agent to take the empty config; then decommission it, which deletes its repository after 7 days"
	case d == nil:
		return "decommission it first, which deletes its repository after 7 days"
	case d.DoneAt == nil && d.Error != "":
		return "the decommission could not delete its repository yet (" + d.Error + "); it is tried again"
	case d.DoneAt == nil:
		return "the decommission deletes its repository on " + at(d.DueAt) + "; it can be deleted once S3 keeps none of its data"
	case h.Size == nil || h.Size.At.Before(*d.DoneAt):
		return "S3 has not been listed since the decommission; that takes a minute"
	case h.SizeError != "":
		return "S3 could not be listed (" + h.SizeError + "); it is tried again within the hour"
	case h.Size.Objects > 0:
		return fmt.Sprintf("S3 still keeps %d objects under repos/%s/ (listed %s)", h.Size.Objects, h.FQDN, at(h.Size.At))
	case !h.Size.Empty():
		why := "S3 still keeps " + sizeText(h.Size.Noncurrent) + " of its old versions (listed " + at(h.Size.At) + ")"
		if d.GoneAt != nil {
			why += ", until its lifecycle rule expires them on " + day(*d.GoneAt)
		}
		return why + "; it can be deleted once none is left"
	}
	return ""
}

// sizeText prints bytes in binary units, as restic does.
func sizeText(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// decommissionDue decommissions, in the background, each host whose wait is over.
func (s *Server) decommissionDue(ctx context.Context) {
	if !s.op.decommiting.CompareAndSwap(false, true) {
		return
	}
	hosts, err := s.st.Q().ListHosts(ctx)
	if err != nil {
		s.op.decommiting.Store(false)
		return
	}
	now := s.now()
	var due []store.Host
	for _, h := range hosts {
		d := h.Decommission
		if h.State == "retired" && d != nil && d.DoneAt == nil && !now.Before(d.DueAt) && (d.TriedAt == nil || now.Sub(*d.TriedAt) >= decommissionRetry) {
			due = append(due, h)
		}
	}
	go func() {
		defer s.op.decommiting.Store(false)
		for _, h := range due {
			s.decommission(ctx, h)
		}
	}()
}

// decommission deletes a host's repository and escrow file with the maintenance key. S3 keeps their old
// versions until the bucket's lifecycle rule expires them; that date is when the data is really gone.
func (s *Server) decommission(ctx context.Context, h store.Host) {
	if !s.maintBusy.acquire(h.FQDN) {
		return // a forget or prune; the next tick tries again
	}
	defer s.maintBusy.release(h.FQDN)
	q := s.st.Q()
	n, err := s.bucket.DeleteRepository(ctx, h.FQDN)
	now := s.now()
	if err != nil {
		s.log.Warn("decommission failed; it is tried again", "host", h.FQDN, "err", err)
		_ = q.RecordDecommissionFailure(ctx, h.FQDN, now, err.Error())
		if h.Decommission.Error == "" {
			_ = q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "host.decommission_failed", FQDN: h.FQDN,
				Detail: map[string]any{"error": err.Error(), "objects_deleted": n}})
		}
		return
	}
	detail := map[string]any{"objects_deleted": n, "requested_by": h.Decommission.RequestedBy, "requested_at": h.Decommission.RequestedAt}
	if h.Storage != nil && h.Storage.NoncurrentDays > 0 {
		detail["really_gone_at"] = now.AddDate(0, 0, h.Storage.NoncurrentDays)
	}
	if err := s.st.InTx(ctx, func(q *store.Q) error {
		if err := q.MarkDecommissioned(ctx, h.FQDN, now, n); err != nil {
			return err
		}
		return q.Audit(ctx, store.AuditEntry{Actor: systemActor.Name, Source: systemActor.Source, Action: "host.decommissioned", FQDN: h.FQDN, Detail: detail})
	}); err != nil {
		s.log.Error("recording a decommission", "host", h.FQDN, "err", err)
	}
}

/* ---------------- API ---------------- */

func (s *Server) apiRotate(w http.ResponseWriter, r *http.Request) {
	var in RotateInput
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	res, err := s.RotateHost(r.Context(), actorOf(r), r.PathValue("fqdn"), in)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) apiDeleteHost(w http.ResponseWriter, r *http.Request) {
	var in DeleteInput
	if !decode(w, r, &in) {
		return
	}
	if err := s.DeleteHost(r.Context(), actorOf(r), r.PathValue("fqdn"), in); err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": r.PathValue("fqdn")})
}

func (s *Server) apiDecommission(w http.ResponseWriter, r *http.Request) {
	var in DecommissionInput
	if !decode(w, r, &in) {
		return
	}
	d, err := s.Decommission(r.Context(), actorOf(r), r.PathValue("fqdn"), in)
	if err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) apiCancelDecommission(w http.ResponseWriter, r *http.Request) {
	var in RemoveInput
	if r.ContentLength != 0 && !decode(w, r, &in) {
		return
	}
	if err := s.CancelDecommission(r.Context(), actorOf(r), r.PathValue("fqdn"), in); err != nil {
		apiError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}
