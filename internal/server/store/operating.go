package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/kabsdk/holdfast/internal/server/storage"
)

// M5: the escrow file in the bucket, the repository's size, rotating a host's password, and
// decommission.

// HostEscrow is a host's escrow/<fqdn>.age (decision 036).
type HostEscrow struct {
	// Current says the file holds the host's current credentials version, so its password.
	Current bool       `json:"current"`
	Version *int       `json:"credentials_version,omitempty"` // the version the file holds; nil: none written
	At      *time.Time `json:"written_at,omitempty"`
	Error   string     `json:"error,omitempty"` // the last write's failure
	TriedAt *time.Time `json:"-"`
}

// Decommission is a host's decommission: asked for, then done after the wait.
type Decommission struct {
	RequestedAt time.Time  `json:"requested_at"`
	RequestedBy string     `json:"requested_by"`
	DueAt       time.Time  `json:"due_at"`
	Error       string     `json:"error,omitempty"` // the last attempt's failure
	TriedAt     *time.Time `json:"-"`
	DoneAt      *time.Time `json:"done_at,omitempty"`
	Objects     int        `json:"objects_deleted,omitempty"`
	// GoneAt is when S3's old versions are expired by the bucket's lifecycle rule: the data is really gone.
	GoneAt *time.Time `json:"really_gone_at,omitempty"`
}

// Rotation is a rotation whose agent certificate is revoked and whose new repository password is not set yet
// (decision 061). The server sets it by itself.
type Rotation struct {
	RequestedAt time.Time  `json:"requested_at"`
	RequestedBy string     `json:"requested_by"`
	Message     string     `json:"-"` // the reason, for the audit entry of the second step
	TriedAt     *time.Time `json:"tried_at,omitempty"`
	Error       string     `json:"error,omitempty"` // the last try's failure
}

// RecordEscrow keeps the outcome of writing a host's escrow file: the version written, or the failure.
func (q *Q) RecordEscrow(ctx context.Context, fqdn string, version int, now time.Time, failure string) error {
	if failure != "" {
		_, err := q.db.Exec(ctx, `UPDATE hosts SET escrow_tried_at = $2, escrow_error = $3 WHERE fqdn = $1`, fqdn, now, failure)
		return err
	}
	_, err := q.db.Exec(ctx, `UPDATE hosts SET escrowed_version = $2, escrowed_at = $3, escrow_tried_at = $3, escrow_error = '' WHERE fqdn = $1`,
		fqdn, version, now)
	return err
}

// RecordSize keeps a measurement of a host's repository, or its failure.
func (q *Q) RecordSize(ctx context.Context, fqdn string, s storage.Size, now time.Time, failure string) error {
	if failure != "" {
		_, err := q.db.Exec(ctx, `UPDATE hosts SET size_tried_at = $2, size_error = $3 WHERE fqdn = $1`, fqdn, now, failure)
		return err
	}
	_, err := q.db.Exec(ctx, `UPDATE hosts SET size_at = $2, size_tried_at = $2, size_error = '', size_current_bytes = $3,
		size_noncurrent_bytes = $4, size_objects = $5 WHERE fqdn = $1`, fqdn, now, s.Current, s.Noncurrent, s.Objects)
	return err
}

// JobSize is what one job's restore points take in the repository, from its last measurement.
type JobSize struct {
	FQDN       string
	JobID      string
	Bytes      int64
	MeasuredAt time.Time
}

// RecordJobSizes keeps one measurement of a host's jobs: sizes holds those restic measured, failed those it could not,
// which keep their last size. Every other job of the host, one without snapshots or one it no longer has, has none.
func (q *Q) RecordJobSizes(ctx context.Context, fqdn string, sizes map[string]int64, failed []string, now time.Time) error {
	keep := append([]string{}, failed...)
	for id, n := range sizes {
		keep = append(keep, id)
		if _, err := q.db.Exec(ctx, `INSERT INTO job_sizes (fqdn, job_id, bytes, measured_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (fqdn, job_id) DO UPDATE SET bytes = EXCLUDED.bytes, measured_at = EXCLUDED.measured_at`, fqdn, id, n, now); err != nil {
			return err
		}
	}
	_, err := q.db.Exec(ctx, `DELETE FROM job_sizes WHERE fqdn = $1 AND NOT (job_id = ANY($2))`, fqdn, keep)
	return err
}

// ListJobSizes returns every job's last measurement.
func (q *Q) ListJobSizes(ctx context.Context) ([]JobSize, error) {
	rows, err := q.db.Query(ctx, `SELECT fqdn, job_id, bytes, measured_at FROM job_sizes ORDER BY fqdn, job_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []JobSize
	for rows.Next() {
		var s JobSize
		if err := rows.Scan(&s.FQDN, &s.JobID, &s.Bytes, &s.MeasuredAt); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// StartRotation records a host's new repository key and the old one, which is still to be removed. It runs in
// the transaction that stores the new password, before the old key is removed, so a crash in between leaves
// the old key on record.
func (q *Q) StartRotation(ctx context.Context, fqdn, newKey, oldKey string) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET repo_key_retiring = $3,
		repo_keys_known = CASE WHEN $2 = ANY(repo_keys_known) THEN repo_keys_known ELSE array_append(repo_keys_known, $2) END,
		repo_keys_foreign = array_remove(repo_keys_foreign, $2)
		WHERE fqdn = $1`, fqdn, newKey, oldKey)
	return err
}

// FinishRotation records that the old key is gone from the repository.
func (q *Q) FinishRotation(ctx context.Context, fqdn, oldKey string) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET repo_key_retiring = CASE WHEN repo_key_retiring = $2 THEN '' ELSE repo_key_retiring END,
		repo_keys_known = array_remove(repo_keys_known, $2),
		repo_keys_foreign = array_remove(repo_keys_foreign, $2) WHERE fqdn = $1`, fqdn, oldKey)
	return err
}

// RequestRotation records that a host's certificate was revoked for a rotation whose new password is still to be set
// (decision 061). A rotation asked for again keeps the first time, takes the newest person and reason, and is tried
// again at once.
func (q *Q) RequestRotation(ctx context.Context, fqdn, by, message string, now time.Time) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET rotation_requested_at = COALESCE(rotation_requested_at, $4),
		rotation_requested_by = $2, rotation_message = $3, rotation_tried_at = NULL, rotation_error = '' WHERE fqdn = $1`, fqdn, by, message, now)
	return err
}

// RotationTried records a try at the rest of a rotation, and why it failed; "" when it did not.
func (q *Q) RotationTried(ctx context.Context, fqdn string, now time.Time, failure string) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET rotation_tried_at = $2, rotation_error = $3 WHERE fqdn = $1`, fqdn, now, failure)
	return err
}

// PasswordRotated records that a rotation's new password is set. It runs in the transaction that stores the password.
func (q *Q) PasswordRotated(ctx context.Context, fqdn string) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET rotation_requested_at = NULL, rotation_requested_by = '', rotation_message = '',
		rotation_tried_at = NULL, rotation_error = '' WHERE fqdn = $1`, fqdn)
	return err
}

// RevokeEnrollmentCodes revokes a host's open enrollment codes.
func (q *Q) RevokeEnrollmentCodes(ctx context.Context, fqdn string, now time.Time) error {
	_, err := q.db.Exec(ctx, `UPDATE enrollment_codes SET revoked_at = $2 WHERE fqdn = $1 AND used_at IS NULL AND revoked_at IS NULL`, fqdn, now)
	return err
}

// RevokeAgent unpins an enrolled agent's certificate: the host waits for a new enrollment, and only enrolled hosts'
// certificates work. replacement is stored instead of the certificate's sha256, and matches no certificate.
func (q *Q) RevokeAgent(ctx context.Context, fqdn, replacement string) error {
	if _, err := q.db.Exec(ctx, `UPDATE agents SET credential_sha256 = $2 WHERE fqdn = $1`, fqdn, replacement); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `UPDATE hosts SET state = 'awaiting_enrollment' WHERE fqdn = $1 AND state = 'enrolled'`, fqdn)
	return err
}

// RequestDecommission asks for a retired host's decommission, due at due. It refuses a host that is not
// retired, or whose decommission is asked for or done already.
func (q *Q) RequestDecommission(ctx context.Context, fqdn, by string, now, due time.Time) error {
	tag, err := q.db.Exec(ctx, `UPDATE hosts SET decommission_requested_at = $3, decommission_requested_by = $2, decommission_due_at = $4,
		decommission_tried_at = NULL, decommission_error = ''
		WHERE fqdn = $1 AND state = 'retired' AND decommission_requested_at IS NULL`, fqdn, by, now, due)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return err
}

// CancelDecommission cancels a decommission that has not run yet.
func (q *Q) CancelDecommission(ctx context.Context, fqdn string) error {
	tag, err := q.db.Exec(ctx, `UPDATE hosts SET decommission_requested_at = NULL, decommission_requested_by = '', decommission_due_at = NULL,
		decommission_tried_at = NULL, decommission_error = ''
		WHERE fqdn = $1 AND decommission_requested_at IS NOT NULL AND decommissioned_at IS NULL`, fqdn)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return err
}

// RecordDecommissionFailure keeps why a decommission could not be done yet.
func (q *Q) RecordDecommissionFailure(ctx context.Context, fqdn string, now time.Time, failure string) error {
	_, err := q.db.Exec(ctx, `UPDATE hosts SET decommission_tried_at = $2, decommission_error = $3 WHERE fqdn = $1`, fqdn, now, failure)
	return err
}

// MarkDecommissioned records that a host's repository and escrow file were deleted. Its snapshots get
// tombstones marked deleted by Holdfast, and what described the repository is cleared.
func (q *Q) MarkDecommissioned(ctx context.Context, fqdn string, now time.Time, objects int) error {
	if _, err := q.db.Exec(ctx, `UPDATE hosts SET decommissioned_at = $2, decommissioned_objects = $3, decommission_tried_at = $2,
		decommission_error = '', escrowed_version = NULL, escrowed_at = NULL, escrow_error = '', size_at = NULL, size_error = '',
		size_current_bytes = 0, size_noncurrent_bytes = 0, size_objects = 0, prune_needed = false, repo_key_retiring = '',
		repo_keys_known = '{}', repo_keys_foreign = '{}', rotation_requested_at = NULL, rotation_requested_by = '',
		rotation_message = '', rotation_tried_at = NULL, rotation_error = ''
		WHERE fqdn = $1`, fqdn, now, objects); err != nil {
		return err
	}
	if _, err := q.db.Exec(ctx, `UPDATE snapshots SET deleted_by_holdfast = true, gone_at = $2 WHERE fqdn = $1 AND gone_at IS NULL`, fqdn, now); err != nil {
		return err
	}
	if _, err := q.db.Exec(ctx, `DELETE FROM job_sizes WHERE fqdn = $1`, fqdn); err != nil {
		return err
	}
	_, err := q.db.Exec(ctx, `DELETE FROM pending_deletions WHERE fqdn = $1`, fqdn)
	return err
}

// hostRecords are the tables that hold rows of a host, children before hosts itself. DeleteDecommissionedHost empties
// each; audit_log keeps them, and host_desired is part of the config revisions, which stay too.
var hostRecords = []string{"gateway_grants", "enrollment_codes", "agents", "host_credentials", "events", "job_status",
	"run_counters", "commands", "m1_check_runs", "maintenance_runs", "snapshots", "pending_deletions", "rollbacks",
	"primary_deleted", "pg_passwords", "job_sizes", "hosts"}

// DeleteDecommissionedHost deletes every record of a host whose decommission is done, and returns the host as it was. A
// host that is not decommissioned, or was added again meanwhile, is left alone: ok is false.
func (q *Q) DeleteDecommissionedHost(ctx context.Context, fqdn string) (h Host, ok bool, err error) {
	h, err = scanHost(q.db.QueryRow(ctx, `SELECT `+hostCols+` FROM hosts
		WHERE fqdn = $1 AND state = 'retired' AND decommissioned_at IS NOT NULL FOR UPDATE`, fqdn))
	if errors.Is(err, ErrNotFound) {
		return h, false, nil
	}
	if err != nil {
		return h, false, err
	}
	for _, table := range hostRecords {
		where := `fqdn = $1`
		if table == "gateway_grants" {
			where = `reader = $1 OR repo = $1`
		}
		if _, err := q.db.Exec(ctx, `DELETE FROM `+table+` WHERE `+where, fqdn); err != nil {
			return h, false, fmt.Errorf("deleting %s's rows in %s: %w", fqdn, table, err)
		}
	}
	return h, true, nil
}

// AuditHosts are the hosts the audit log can be about: those that exist, and those deleted after their
// decommission, whose entries stay.
func (q *Q) AuditHosts(ctx context.Context) ([]string, error) {
	rows, err := q.db.Query(ctx, `SELECT fqdn FROM hosts UNION SELECT fqdn FROM audit_log WHERE action = 'host.deleted' ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
