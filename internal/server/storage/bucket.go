package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/minio/minio-go/v7"
)

// Bucket is what the server does in the bucket itself, with the maintenance key, besides what restic does:
// measure a host's repository, write its escrow file, and delete a decommissioned prefix.

// Size is a host's repository as the bucket holds it.
type Size struct {
	Current    int64     `json:"current_bytes"`    // what restic sees
	Noncurrent int64     `json:"noncurrent_bytes"` // old versions, kept until the lifecycle rule expires them
	Objects    int       `json:"objects"`
	At         time.Time `json:"measured_at"`
	// OldVersions counts the old versions, delete markers aside: a decommissioned host can be deleted only once there
	// is none (decision 063).
	OldVersions int `json:"old_versions"`
}

// Empty says whether the prefix holds no data at all: no current object and no old version. Delete markers do not
// count: a lifecycle rule that expires only old versions leaves them for good, and they hold nothing. The bytes count
// too, for a size measured before the old versions were counted.
func (s Size) Empty() bool { return s.Objects == 0 && s.OldVersions == 0 && s.Noncurrent == 0 }

// Bucket does those things.
type Bucket interface {
	Size(ctx context.Context, fqdn string) (Size, error)
	PutEscrow(ctx context.Context, fqdn string, data []byte) error
	// DeleteRepository deletes every current object under the host's prefix, and its escrow file: S3 keeps
	// their old versions until the lifecycle rule expires them. It returns how many it deleted.
	DeleteRepository(ctx context.Context, fqdn string) (int, error)

	// For a rollback (decision 038): every version under the host's prefix, delete markers included; a
	// version made current again by copying it; and an object set aside by a delete marker. No version is
	// ever deleted.
	Versions(ctx context.Context, fqdn string) ([]ObjectVersion, error)
	CopyVersion(ctx context.Context, key, versionID string) error
	SetAside(ctx context.Context, key string) error
	// CanReadVersion reads one version's metadata: it needs s3:GetObjectVersion, which copying a version does.
	CanReadVersion(ctx context.Context, key, versionID string) error

	// The nightly exports, meta/<date>.age (decision 040): written, listed by name, oldest first, read and deleted.
	PutMeta(ctx context.Context, name string, data []byte) error
	ListMeta(ctx context.Context) ([]string, error)
	GetMeta(ctx context.Context, name string) ([]byte, error)
	DeleteMeta(ctx context.Context, name string) error
}

// metaName is an export's name under meta/: its UTC date.
var metaName = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}\.age$`)

// MetaName is the export's name for a time: its UTC date.
func MetaName(t time.Time) string { return t.UTC().Format("2006-01-02") + ".age" }

// MetaKey is where an export goes.
func MetaKey(name string) string { return "meta/" + name }

// ValidMetaName says whether name is one Holdfast gives an export.
func ValidMetaName(name string) bool { return metaName.MatchString(name) }

// ObjectVersion is one version of one object, or a delete marker.
type ObjectVersion struct {
	Key            string    `json:"key"`
	VersionID      string    `json:"version_id"`
	LastModified   time.Time `json:"last_modified"`
	Size           int64     `json:"size"`
	IsLatest       bool      `json:"is_latest"`
	IsDeleteMarker bool      `json:"is_delete_marker"`
}

// RollbackStep is one object a rollback changes.
type RollbackStep struct {
	Key       string `json:"key"`
	Kind      string `json:"kind"`                 // data, index, snapshots, keys, config, or other
	VersionID string `json:"version_id,omitempty"` // for one brought back: the version made current again
}

// RollbackPlan is what rolling a prefix back to To changes: what comes back, and what is set aside.
type RollbackPlan struct {
	To         time.Time      `json:"to"`
	BringBack  []RollbackStep `json:"bring_back"`
	SetAside   []RollbackStep `json:"set_aside"`
	Unchanged  int            `json:"unchanged"`
	Deletions  []time.Time    `json:"snapshot_deletions"` // when snapshot files were deleted: the delete markers under snapshots/
	NewestSeen time.Time      `json:"newest_change"`      // the newest version or marker: rolling back to after it changes nothing
}

// SnapshotIDs returns the snapshot IDs among steps: the file names under snapshots/.
func SnapshotIDs(steps []RollbackStep) []string {
	out := []string{}
	for _, s := range steps {
		if s.Kind == "snapshots" {
			out = append(out, path.Base(s.Key))
		}
	}
	sort.Strings(out)
	return out
}

// PlanRollback works out, from a prefix's versions, what rolling it back to to changes. For each object it takes
// the version current at that time, and compares it with today's: one there then and gone or different now comes
// back; one there now and not then is set aside. locks/ is left alone: restic's locks are not part of the
// repository's state, nor are the storage test's probes.
func PlanRollback(prefix string, versions []ObjectVersion, to time.Time) RollbackPlan {
	plan := RollbackPlan{To: to, BringBack: []RollbackStep{}, SetAside: []RollbackStep{}, Deletions: []time.Time{}}
	byKey := map[string][]ObjectVersion{}
	for _, v := range versions {
		rel := strings.TrimPrefix(v.Key, prefix)
		if notState(rel) {
			continue
		}
		byKey[v.Key] = append(byKey[v.Key], v)
		if v.LastModified.After(plan.NewestSeen) {
			plan.NewestSeen = v.LastModified
		}
		if v.IsDeleteMarker && strings.HasPrefix(rel, "snapshots/") {
			plan.Deletions = append(plan.Deletions, v.LastModified)
		}
	}
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		vs := byKey[k]
		var now, then *ObjectVersion
		for i := range vs {
			v := &vs[i]
			if v.IsLatest {
				now = v
			}
			if !v.LastModified.After(to) && (then == nil || v.LastModified.After(then.LastModified)) {
				then = v
			}
		}
		kind := kindOf(strings.TrimPrefix(k, prefix))
		existsNow := now != nil && !now.IsDeleteMarker
		existedThen := then != nil && !then.IsDeleteMarker
		switch {
		case existedThen && (!existsNow || now.VersionID != then.VersionID):
			plan.BringBack = append(plan.BringBack, RollbackStep{Key: k, Kind: kind, VersionID: then.VersionID})
		case !existedThen && existsNow:
			plan.SetAside = append(plan.SetAside, RollbackStep{Key: k, Kind: kind})
		default:
			plan.Unchanged++
		}
	}
	sort.Slice(plan.Deletions, func(i, j int) bool { return plan.Deletions[i].Before(plan.Deletions[j]) })
	return plan
}

// Change is one object deleted or overwritten in a prefix: what a rollback can undo, from the version before it.
type Change struct {
	Key         string    `json:"key"`
	Kind        string    `json:"kind"` // data, index, snapshots, keys, config, or other
	At          time.Time `json:"at"`
	Overwritten bool      `json:"overwritten,omitempty"` // a new version over one that was there; else deleted
}

// Changes lists, from a prefix's versions, each object deleted (a delete marker over a version) or overwritten (a
// version over another) after since, oldest first. A version over a delete marker is no loss, such as a rollback
// bringing an object back, and locks/ and the storage test's probes are left out, as in PlanRollback. restic never overwrites a file of its own, so
// an overwrite is never restic's.
func Changes(prefix string, versions []ObjectVersion, since time.Time) []Change {
	byKey := map[string][]ObjectVersion{}
	for _, v := range versions {
		if notState(strings.TrimPrefix(v.Key, prefix)) {
			continue
		}
		byKey[v.Key] = append(byKey[v.Key], v)
	}
	out := []Change{}
	for k, vs := range byKey {
		sort.Slice(vs, func(i, j int) bool { return vs[i].LastModified.Before(vs[j].LastModified) })
		kind := kindOf(strings.TrimPrefix(k, prefix))
		for i := 1; i < len(vs); i++ {
			if vs[i-1].IsDeleteMarker || !vs[i].LastModified.After(since) {
				continue
			}
			out = append(out, Change{Key: k, Kind: kind, At: vs[i].LastModified, Overwritten: !vs[i].IsDeleteMarker})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].At.Equal(out[j].At) {
			return out[i].At.Before(out[j].At)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// ProbePrefix begins the names of the storage test's probe objects, which it writes and deletes again: restic
// ignores them, as their names are not object IDs.
const ProbePrefix = "holdfast-probe-"

// notState says an object under a prefix is no part of the repository's state: restic's locks, and the storage
// test's probes.
func notState(rel string) bool {
	return strings.HasPrefix(rel, "locks/") || strings.HasPrefix(rel, ProbePrefix)
}

func kindOf(rel string) string {
	switch first, _, _ := strings.Cut(rel, "/"); first {
	case "data", "index", "snapshots", "keys":
		return first
	case "config":
		return "config"
	}
	return "other"
}

// EscrowKey is where a host's escrow file goes (decision 036).
func EscrowKey(fqdn string) string { return "escrow/" + fqdn + ".age" }

// S3Bucket is Bucket on the S3 server, with the maintenance key.
type S3Bucket struct {
	Location Location
	Maint    Key
}

func (b S3Bucket) client() (*minio.Client, error) {
	return S3Prober{Location: b.Location}.client(b.Maint, b.Location.Region)
}

// Size lists the prefix with its versions: one listing gives both what is current and what is old.
func (b S3Bucket) Size(ctx context.Context, fqdn string) (Size, error) {
	c, err := b.client()
	if err != nil {
		return Size{}, err
	}
	var s Size
	for o := range c.ListObjects(ctx, b.Location.Bucket, minio.ListObjectsOptions{Prefix: Prefix(fqdn) + "/", Recursive: true, WithVersions: true}) {
		if o.Err != nil {
			msg := s3err(o.Err)
			if msg == "AccessDenied" {
				msg += "; the maintenance key needs s3:ListBucketVersions on the bucket (docs/storage.md)"
			}
			return Size{}, fmt.Errorf("listing the versions under %s/: %s", Prefix(fqdn), msg)
		}
		switch {
		case o.IsDeleteMarker:
		case o.IsLatest:
			s.Current += o.Size
			s.Objects++
		default:
			s.Noncurrent += o.Size
			s.OldVersions++
		}
	}
	return s, nil
}

// PutEscrow writes the host's escrow file.
func (b S3Bucket) PutEscrow(ctx context.Context, fqdn string, data []byte) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, b.Location.Bucket, EscrowKey(fqdn), bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		return fmt.Errorf("writing %s: %s", EscrowKey(fqdn), s3err(err))
	}
	return nil
}

// ListEscrow lists the hosts that have an escrow file, for a rebuilt server to bring back the ones its export lacks.
// It needs s3:ListBucket.
func (b S3Bucket) ListEscrow(ctx context.Context) ([]string, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	var out []string
	for o := range c.ListObjects(ctx, b.Location.Bucket, minio.ListObjectsOptions{Prefix: "escrow/"}) {
		if o.Err != nil {
			return nil, fmt.Errorf("listing escrow/: %s", s3err(o.Err))
		}
		if fqdn, ok := strings.CutSuffix(strings.TrimPrefix(o.Key, "escrow/"), ".age"); ok && !strings.HasPrefix(fqdn, "holdfast-probe-") {
			out = append(out, fqdn)
		}
	}
	sort.Strings(out)
	return out, nil
}

// GetEscrow reads a host's escrow file, still encrypted: the maintenance key may read it (B012) but cannot open it.
func (b S3Bucket) GetEscrow(ctx context.Context, fqdn string) ([]byte, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	o, err := c.GetObject(ctx, b.Location.Bucket, EscrowKey(fqdn), minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", EscrowKey(fqdn), s3err(err))
	}
	defer o.Close()
	data, err := io.ReadAll(o)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s; the maintenance key needs s3:GetObject on escrow/* (docs/storage.md)", EscrowKey(fqdn), s3err(err))
	}
	return data, nil
}

// PutMeta writes an export.
func (b S3Bucket) PutMeta(ctx context.Context, name string, data []byte) error {
	if !ValidMetaName(name) {
		return fmt.Errorf("%q is not an export's name", name)
	}
	c, err := b.client()
	if err != nil {
		return err
	}
	_, err = c.PutObject(ctx, b.Location.Bucket, MetaKey(name), bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{ContentType: "application/octet-stream"})
	if err != nil {
		return fmt.Errorf("writing %s: %s; the maintenance key needs s3:PutObject on meta/* (docs/storage.md)", MetaKey(name), s3err(err))
	}
	return nil
}

// ListMeta lists the exports, oldest first.
func (b S3Bucket) ListMeta(ctx context.Context) ([]string, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	var out []string
	for o := range c.ListObjects(ctx, b.Location.Bucket, minio.ListObjectsOptions{Prefix: "meta/"}) {
		if o.Err != nil {
			return nil, fmt.Errorf("listing meta/: %s", s3err(o.Err))
		}
		if n := strings.TrimPrefix(o.Key, "meta/"); ValidMetaName(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// GetMeta reads an export.
func (b S3Bucket) GetMeta(ctx context.Context, name string) ([]byte, error) {
	if !ValidMetaName(name) {
		return nil, fmt.Errorf("%q is not an export's name", name)
	}
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	o, err := c.GetObject(ctx, b.Location.Bucket, MetaKey(name), minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", MetaKey(name), s3err(err))
	}
	defer o.Close()
	data, err := io.ReadAll(o)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %s", MetaKey(name), s3err(err))
	}
	return data, nil
}

// DeleteMeta deletes an export: versioning keeps its old version until the lifecycle rule expires it.
func (b S3Bucket) DeleteMeta(ctx context.Context, name string) error {
	if !ValidMetaName(name) {
		return fmt.Errorf("%q is not an export's name", name)
	}
	c, err := b.client()
	if err != nil {
		return err
	}
	if err := c.RemoveObject(ctx, b.Location.Bucket, MetaKey(name), minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("deleting %s: %s", MetaKey(name), s3err(err))
	}
	return nil
}

// DeleteRepository deletes the current objects, never a version: the maintenance key may not (B009).
func (b S3Bucket) DeleteRepository(ctx context.Context, fqdn string) (int, error) {
	c, err := b.client()
	if err != nil {
		return 0, err
	}
	objects := make(chan minio.ObjectInfo)
	go func() {
		defer close(objects)
		for o := range c.ListObjects(ctx, b.Location.Bucket, minio.ListObjectsOptions{Prefix: Prefix(fqdn) + "/", Recursive: true}) {
			if o.Err == nil {
				objects <- minio.ObjectInfo{Key: o.Key}
			}
		}
		objects <- minio.ObjectInfo{Key: EscrowKey(fqdn)}
	}()
	n := 0
	for r := range c.RemoveObjectsWithResult(ctx, b.Location.Bucket, objects, minio.RemoveObjectsOptions{}) {
		if r.Err != nil {
			return n, fmt.Errorf("deleting %s: %s", r.ObjectName, s3err(r.Err))
		}
		if r.ObjectName != EscrowKey(fqdn) {
			n++
		}
	}
	return n, nil
}

// Versions lists every version under the prefix, delete markers included.
func (b S3Bucket) Versions(ctx context.Context, fqdn string) ([]ObjectVersion, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	var out []ObjectVersion
	for o := range c.ListObjects(ctx, b.Location.Bucket, minio.ListObjectsOptions{Prefix: Prefix(fqdn) + "/", Recursive: true, WithVersions: true}) {
		if o.Err != nil {
			msg := s3err(o.Err)
			if msg == "AccessDenied" {
				msg += "; the maintenance key needs s3:ListBucketVersions on the bucket (docs/storage.md)"
			}
			return nil, fmt.Errorf("listing the versions under %s/: %s", Prefix(fqdn), msg)
		}
		out = append(out, ObjectVersion{Key: o.Key, VersionID: o.VersionID, LastModified: o.LastModified, Size: o.Size,
			IsLatest: o.IsLatest, IsDeleteMarker: o.IsDeleteMarker})
	}
	return out, nil
}

// CopyVersion copies a version of an object over its current one: that version's content is current again,
// and the version that was current stays, as an old version.
func (b S3Bucket) CopyVersion(ctx context.Context, key, versionID string) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	_, err = c.CopyObject(ctx, minio.CopyDestOptions{Bucket: b.Location.Bucket, Object: key},
		minio.CopySrcOptions{Bucket: b.Location.Bucket, Object: key, VersionID: versionID})
	if err != nil {
		return fmt.Errorf("copying %s's version %s: %s", key, versionID, s3err(err))
	}
	return nil
}

// SetAside puts a delete marker in front of an object; its versions stay.
func (b S3Bucket) SetAside(ctx context.Context, key string) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	if err := c.RemoveObject(ctx, b.Location.Bucket, key, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("setting %s aside: %s", key, s3err(err))
	}
	return nil
}

// CanReadVersion reads one version's metadata.
func (b S3Bucket) CanReadVersion(ctx context.Context, key, versionID string) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	if _, err := c.StatObject(ctx, b.Location.Bucket, key, minio.StatObjectOptions{VersionID: versionID}); err != nil {
		msg := s3err(err)
		if msg == "AccessDenied" || msg == "Forbidden" {
			msg += "; the maintenance key needs s3:GetObjectVersion under repos/ to bring old versions back (docs/storage.md)"
		}
		return fmt.Errorf("reading %s's version %s: %s", key, versionID, msg)
	}
	return nil
}

// MemBucket is a Bucket in memory, for the tests.
type MemBucket struct {
	mu      sync.Mutex
	Sizes   map[string]Size
	Escrow  map[string][]byte
	Deleted map[string]bool
	// Objects holds versions for rollbacks, oldest first per key; Copies and Markers record what was done.
	Objects map[string][]ObjectVersion
	Copies  []string
	Markers []string
	Clock   func() time.Time
	Meta    map[string][]byte // the exports, by name
	MetaErr error             // when set, every write under meta/ fails with it
}

func (m *MemBucket) PutMeta(_ context.Context, name string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.MetaErr != nil {
		return m.MetaErr
	}
	if !ValidMetaName(name) {
		return fmt.Errorf("%q is not an export's name", name)
	}
	if m.Meta == nil {
		m.Meta = map[string][]byte{}
	}
	m.Meta[name] = append([]byte(nil), data...)
	return nil
}

func (m *MemBucket) ListMeta(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []string{}
	for n := range m.Meta {
		out = append(out, n)
	}
	sort.Strings(out)
	return out, nil
}

func (m *MemBucket) GetMeta(_ context.Context, name string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.Meta[name]
	if !ok {
		return nil, fmt.Errorf("reading %s: NoSuchKey", MetaKey(name))
	}
	return append([]byte(nil), b...), nil
}

func (m *MemBucket) DeleteMeta(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.MetaErr != nil {
		return m.MetaErr
	}
	delete(m.Meta, name)
	return nil
}

func (m *MemBucket) Versions(_ context.Context, fqdn string) ([]ObjectVersion, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []ObjectVersion
	for k, vs := range m.Objects {
		if !strings.HasPrefix(k, Prefix(fqdn)+"/") {
			continue
		}
		for i, v := range vs {
			v.IsLatest = i == len(vs)-1
			out = append(out, v)
		}
	}
	return out, nil
}

func (m *MemBucket) add(key string, v ObjectVersion) {
	if m.Objects == nil {
		m.Objects = map[string][]ObjectVersion{}
	}
	v.Key = key
	if v.VersionID == "" {
		v.VersionID = fmt.Sprintf("v%d", len(m.Objects[key])+1)
	}
	if m.Clock != nil {
		v.LastModified = m.Clock()
	}
	m.Objects[key] = append(m.Objects[key], v)
}

// Put adds a version, as a write would.
func (m *MemBucket) Put(key string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(key, ObjectVersion{LastModified: at, Size: 1})
}

// Delete adds a delete marker, as a delete would.
func (m *MemBucket) Delete(key string, at time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.add(key, ObjectVersion{LastModified: at, IsDeleteMarker: true})
}

func (m *MemBucket) CopyVersion(_ context.Context, key, versionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Copies = append(m.Copies, key+"@"+versionID)
	m.add(key, ObjectVersion{Size: 1})
	return nil
}

func (m *MemBucket) SetAside(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Markers = append(m.Markers, key)
	m.add(key, ObjectVersion{IsDeleteMarker: true})
	return nil
}

func (m *MemBucket) CanReadVersion(context.Context, string, string) error { return nil }

func (m *MemBucket) Size(_ context.Context, fqdn string) (Size, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Sizes[fqdn], nil
}

func (m *MemBucket) PutEscrow(_ context.Context, fqdn string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Escrow == nil {
		m.Escrow = map[string][]byte{}
	}
	m.Escrow[fqdn] = append([]byte(nil), data...)
	return nil
}

func (m *MemBucket) DeleteRepository(_ context.Context, fqdn string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Deleted == nil {
		m.Deleted = map[string]bool{}
	}
	m.Deleted[fqdn] = true
	delete(m.Escrow, fqdn)
	return 1, nil
}
