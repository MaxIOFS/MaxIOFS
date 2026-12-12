package recovery

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
)

// ReconcileReport summarises one reconciliation pass.
type ReconcileReport struct {
	Buckets          int
	FilesScanned     int
	EntriesRestored  int // data on disk, Pebble entry rebuilt
	VersionsRestored int
	EntriesRepaired  int // entry present but describing different bytes
	Failures         []string
}

// Changed reports whether the pass modified anything.
func (r *ReconcileReport) Changed() bool {
	return r.EntriesRestored > 0 || r.VersionsRestored > 0 || r.EntriesRepaired > 0
}

// reconcileThrottle: yield briefly every N files so a post-crash boot does
// not monopolise disk IO on large deployments (same pacing as the integrity
// scrubber).
const (
	reconcileBatchSize = 500
	reconcileBatchRest = 10 * time.Millisecond
)

// Reconcile repairs a live metadata store against the on-disk object tree.
// Safe to run while the node serves traffic; ctx cancellation stops between
// files and returns the partial report.
func Reconcile(ctx context.Context, dataDir string, store metadata.Store, logger *logrus.Logger) (*ReconcileReport, error) {
	return ReconcileRoot(ctx, filepath.Join(dataDir, "objects"), store, logger)
}

// ReconcileRoot scans the configured object storage root.
func ReconcileRoot(ctx context.Context, objectsRoot string, store metadata.Store, logger *logrus.Logger) (*ReconcileReport, error) {
	if logger == nil {
		logger = logrus.StandardLogger()
	}
	report := &ReconcileReport{}

	if info, err := os.Stat(objectsRoot); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("objects directory not found at %s", objectsRoot)
	}

	layoutVersion, _, err := storage.ReadLayoutVersion(objectsRoot)
	if err != nil {
		return nil, err
	}
	buckets, err := discoverBuckets(objectsRoot)
	if err != nil {
		return nil, err
	}
	report.Buckets = len(buckets)

	for _, bkt := range buckets {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if _, err := store.GetBucket(ctx, bkt.tenantID, bkt.name); err != nil {
			report.Failures = append(report.Failures,
				fmt.Sprintf("bucket %s: not in metadata store — skipped (use `maxiofs recover` if this bucket should exist)", bkt.bucketPath))
			continue
		}

		changed, err := reconcileBucket(ctx, objectsRoot, layoutVersion > 1, bkt, store, report, logger)
		if err != nil {
			report.Failures = append(report.Failures, fmt.Sprintf("bucket %s: %v", bkt.bucketPath, err))
			continue
		}
		if changed {
			if err := store.RecalculateBucketStats(ctx, bkt.tenantID, bkt.name); err != nil {
				report.Failures = append(report.Failures, fmt.Sprintf("recalculate stats %s: %v", bkt.bucketPath, err))
			}
		}
	}

	return report, nil
}

// repairEntryAgainstSidecar corrects an index entry that no longer describes
// the object on disk — an overwrite interrupted between publishing the bytes
// and committing the entry, which otherwise leaves a GET announcing the old
// size and ETag over the new content.
//
// It rewrites size, ETag and last-modified only, on the live path only, and
// only when the sidecar states an identity of its own. It never deletes an
// entry and never touches a file.
func repairEntryAgainstSidecar(ctx context.Context, store metadata.Store, entry *metadata.ObjectMetadata,
	bucketPath, key, versionID string, sidecar map[string]string, report *ReconcileReport, logger *logrus.Logger) bool {
	comparable, err := sidecarComparable(entry, versionID, sidecar)
	if err != nil {
		report.Failures = append(report.Failures, fmt.Sprintf("invalid stored size for %s/%s", bucketPath, key))
	}
	if !comparable {
		return false
	}

	size, etag := storage.SidecarIdentity(sidecar)
	storedAt := time.Time{}
	if lm, err := strconv.ParseInt(sidecar["last_modified"], 10, 64); err == nil && lm > 0 {
		storedAt = time.Unix(lm, 0)
	}

	switch {
	case entry.Size != size:
		// The entry cannot describe these bytes at all: a GET would announce
		// one length and deliver another.
	case etagsDisagree(entry.ETag, etag) && !storedAt.Before(entry.LastModified.Truncate(time.Second)):
		// The key lock excludes a writer; second-resolution timestamps cannot
		// distinguish consecutive overwrites of the same size.
	default:
		return false
	}

	repaired := *entry
	repaired.Size = size
	if etag != "" {
		repaired.ETag = etag
	}
	if !storedAt.IsZero() {
		repaired.LastModified = storedAt
	}
	if err := store.PutObject(ctx, &repaired); err != nil {
		report.Failures = append(report.Failures, fmt.Sprintf("repair %s/%s: %v", bucketPath, key, err))
		return false
	}

	report.EntriesRepaired++
	logger.WithFields(logrus.Fields{
		"bucket": bucketPath, "key": key,
		"entry_size": entry.Size, "stored_size": size,
		"entry_etag": entry.ETag, "stored_etag": etag,
	}).Warn("Reconcile: entry did not describe the stored object — corrected from the sidecar")
	return true
}

// sidecarComparable reports whether an entry can be checked against its
// sidecar: an unversioned object, not a delete marker, whose sidecar stores
// its size. A stored size that does not read is an error.
func sidecarComparable(entry *metadata.ObjectMetadata, versionID string, sidecar map[string]string) (bool, error) {
	if entry == nil || sidecar == nil || versionID != "" || entry.VersionID != "" {
		// A version is written to its own path and never overwritten in place;
		// without a sidecar there is nothing trustworthy to compare against.
		return false, nil
	}
	if entry.Size == 0 && entry.ETag == "" {
		return false, nil // delete marker: no bytes of its own to describe
	}
	sizeKey := "size"
	if sidecar["encrypted"] == "true" {
		sizeKey = "original-size"
	}
	stored, ok := sidecar[sizeKey]
	if !ok {
		return false, nil // sidecar predates stored sizes — nothing to compare
	}
	if size, err := strconv.ParseInt(stored, 10, 64); err != nil || size < 0 {
		return false, fmt.Errorf("invalid stored size %q", stored)
	}
	return true, nil
}

// etagsDisagree reports a real disagreement between two ETags. A multipart ETag
// ("<md5>-<parts>") and a whole-object MD5 describe the same bytes in different
// ways — objects stored before the multipart ETag was written to the sidecar
// carry exactly that mix — so a shape difference alone proves nothing.
func etagsDisagree(entryETag, sidecarETag string) bool {
	if entryETag == "" || sidecarETag == "" {
		return false
	}
	entryETag = strings.Trim(entryETag, "\"")
	sidecarETag = strings.Trim(sidecarETag, "\"")
	if metadata.IsMultipartETag(entryETag) != metadata.IsMultipartETag(sidecarETag) {
		return false
	}
	return !strings.EqualFold(entryETag, sidecarETag)
}

// reconcileBucket walks one bucket root in the disk→store direction only.
// It never prunes store metadata or sidecars based on filesystem absence.
func reconcileBucket(ctx context.Context, objectsRoot string, hashedKeys bool, bkt *bucketEntry, store metadata.Store, report *ReconcileReport, logger *logrus.Logger) (bool, error) {
	b := &bucketPass{ctx: ctx, objectsRoot: objectsRoot, hashedKeys: hashedKeys, bkt: bkt, store: store, report: report, logger: logger}
	err := filepath.WalkDir(bkt.dirPath, b.visit)
	return b.changed, err
}

// bucketPass is one reconciliation of a bucket root; changed says it wrote.
type bucketPass struct {
	ctx         context.Context
	objectsRoot string
	hashedKeys  bool
	bkt         *bucketEntry
	store       metadata.Store
	report      *ReconcileReport
	logger      *logrus.Logger
	changed     bool
}

func (b *bucketPass) fail(format string, args ...any) {
	b.report.Failures = append(b.report.Failures, fmt.Sprintf(format, args...))
}

// visit reconciles one file of the walk, under the lock of its object.
func (b *bucketPass) visit(path string, d fs.DirEntry, err error) error {
	if err != nil {
		b.fail("%s: %v", path, err)
		return nil
	}
	if cErr := b.ctx.Err(); cErr != nil {
		return cErr
	}
	if d.IsDir() {
		return nil
	}
	b.report.FilesScanned++
	if b.report.FilesScanned%reconcileBatchSize == 0 {
		time.Sleep(reconcileBatchRest)
	}
	if isInternalObjectName(d.Name()) {
		return nil
	}
	bucketPath, key, versionID, ok := b.identity(path)
	if !ok {
		return nil
	}
	defer storage.LockObject(b.objectsRoot, bucketPath, key)()
	b.reconcileFile(path, bucketPath, key, versionID)
	return nil
}

// identity is the object a file holds; ok is false for a file that names none.
func (b *bucketPass) identity(path string) (bucketPath, key, versionID string, ok bool) {
	sidecar, _ := readSidecar(path)
	bucketPath, key, versionID, problem := identityOf(path, sidecar, b.bkt, b.hashedKeys)
	if problem != "" {
		b.fail("%s: %s", path, problem)
	}
	return bucketPath, key, versionID, key != ""
}

// reconcileFile corrects the entry of the object at path, or restores it when
// the store has lost it.
func (b *bucketPass) reconcileFile(path, bucketPath, key, versionID string) {
	if !b.present(path) {
		return
	}
	entry, gErr := b.store.GetObject(b.ctx, bucketPath, key, versionID)
	sidecar, _ := readSidecar(path)
	switch {
	case gErr == nil:
		// Entry present: authoritative for everything the disk does not
		// know, but it cannot outvote the bytes a GET actually serves.
		if repairEntryAgainstSidecar(b.ctx, b.store, entry, bucketPath, key, versionID, sidecar, b.report, b.logger) {
			b.changed = true
		}
	case gErr == metadata.ErrObjectNotFound || gErr == metadata.ErrVersionNotFound:
		b.restoreLost(path, bucketPath, key, versionID, sidecar)
	default:
		b.fail("%s/%s: %v", bucketPath, key, gErr)
	}
}

// present reports whether the file at path is still there, once its object is
// locked; a file it cannot tell about is a failure.
func (b *bucketPass) present(path string) bool {
	_, err := os.Stat(path)
	if err != nil && !os.IsNotExist(err) {
		b.fail("%s: %v", path, err)
	}
	return err == nil
}

// restoreLost restores the entry the store lost of the object at path.
func (b *bucketPass) restoreLost(path, bucketPath, key, versionID string, sidecar map[string]string) {
	// Re-stat before restoring: a concurrent DELETE may have removed the file
	// between the walk seeing it and now.
	if _, err := os.Stat(path); err != nil {
		return
	}
	obj, _, oErr := objectFromSidecar(path, bucketPath, key, versionID, sidecar, nil, nil)
	if obj == nil {
		b.fail("%s/%s: %v", bucketPath, key, oErr)
		return
	}
	if b.restore(obj) {
		b.changed = true
		b.logger.WithFields(logrus.Fields{
			"bucket": bucketPath, "key": key, "version": versionID,
		}).Info("Reconcile: restored metadata entry lost in unclean shutdown")
	}
}

// restore writes the lost entry of obj; a version is the latest when it is
// newer than every version the store has.
func (b *bucketPass) restore(obj *metadata.ObjectMetadata) bool {
	if obj.VersionID == "" {
		if err := b.store.PutObject(b.ctx, obj); err != nil {
			b.fail("restore %s/%s: %v", obj.Bucket, obj.Key, err)
			return false
		}
		b.report.EntriesRestored++
		return true
	}
	existing, err := b.store.GetObjectVersions(b.ctx, obj.Bucket, obj.Key)
	if err != nil && err != metadata.ErrObjectNotFound {
		b.fail("%s/%s@%s: %v", obj.Bucket, obj.Key, obj.VersionID, err)
		return false
	}
	// Newest-first listing: index 0 is the newest the store has.
	latest := len(existing) == 0 ||
		newerVersion(obj.LastModified, obj.VersionID, existing[0].LastModified, existing[0].VersionID)
	if err := b.store.PutObjectVersion(b.ctx, obj, versionOf(obj, latest)); err != nil {
		b.fail("restore version %s/%s@%s: %v", obj.Bucket, obj.Key, obj.VersionID, err)
		return false
	}
	b.report.VersionsRestored++
	return true
}

// newerVersion reports whether the version written at at with id is newer than
// the one written at than with thanID, as the store orders versions: by time,
// not by the text of the IDs, "null" or a replicated one. A sidecar keeps the
// time to the second, so within a second the IDs decide: this server's are the
// time to the nanosecond.
func newerVersion(at time.Time, id string, than time.Time, thanID string) bool {
	a, b := at.Truncate(time.Second), than.Truncate(time.Second)
	if !a.Equal(b) {
		return a.After(b)
	}
	return id > thanID
}

// identityOf is the object the data file at path of bkt holds, as its sidecar
// names it or, in the layout where the key is the path, as its path does; key
// is "" for a file that names none. In the layout where file names are digests
// such a file cannot be indexed, and problem says so, but for a write still
// under way, its staging sidecar beside it.
func identityOf(path string, sidecar map[string]string, bkt *bucketEntry, hashedKeys bool) (bucketPath, key, versionID, problem string) {
	bucketPath, key, versionID = identityFromSidecar(sidecar, bkt.bucketPath)
	if key != "" {
		return bucketPath, key, versionID, ""
	}
	if hashedKeys {
		if _, err := os.Stat(path + ".metadata-staging"); err != nil {
			return "", "", "", "missing sidecar identity; hashed object cannot be indexed"
		}
		return "", "", "", ""
	}
	key, versionID, _ = keyFromRelPath(bkt.dirPath, path)
	return bucketPath, key, versionID, ""
}

// keyFromRelPath converts an absolute file path under a bucket root into an
// object key (and version ID for files under .versions/).
func keyFromRelPath(bucketDir, path string) (key, versionID string, ok bool) {
	rel, err := filepath.Rel(bucketDir, path)
	if err != nil {
		return "", "", false
	}
	rel = filepath.ToSlash(rel)
	if strings.HasPrefix(rel, ".versions/") {
		trimmed := strings.TrimPrefix(rel, ".versions/")
		slash := strings.LastIndex(trimmed, "/")
		if slash <= 0 {
			return "", "", false
		}
		return trimmed[:slash], trimmed[slash+1:], true
	}
	return rel, "", true
}
