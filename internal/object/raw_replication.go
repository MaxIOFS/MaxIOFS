package object

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"strconv"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
)

// RawObjectAccessor is implemented by objectManager and consumed by the HA
// fanout in internal/cluster (promoted through the HAObjectManager embedding).
type RawObjectAccessor interface {
	// GetObjectRaw returns the stored (possibly encrypted) bytes, the sidecar
	// metadata and the Pebble metadata entry, without decrypting.
	GetObjectRaw(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, map[string]string, *metadata.ObjectMetadata, error)
	// PutObjectRaw stores raw bytes + sidecar + Pebble entry on a replica.
	PutObjectRaw(ctx context.Context, bucket, key string, data io.Reader, sidecar map[string]string, metaObj *metadata.ObjectMetadata) error
	// CanReplicateRaw reports whether a sidecar describes an object that any
	// cluster node can decrypt (envelope + cluster-shared KEK version).
	CanReplicateRaw(sidecar map[string]string) bool
}

// CanReplicateRaw: the object must be envelope-encrypted and its wrapping KEK
func (om *objectManager) CanReplicateRaw(sidecar map[string]string) bool {
	// A customer key, not the KEK, wraps its DEK: every node stores it as is.
	if customerSidecar(sidecar) {
		return true
	}
	if sidecar["encrypted"] != "true" || sidecar["wrapped-dek"] == "" {
		return false
	}
	version, err := strconv.Atoi(sidecar["kek-version"])
	if err != nil {
		return false
	}
	return om.kekProvider.IsClusterShared(version)
}

// GetObjectRaw resolves the object path exactly like GetObject but returns
// the stored bytes without decrypting, plus the sidecar and Pebble metadata.
func (om *objectManager) GetObjectRaw(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, map[string]string, *metadata.ObjectMetadata, error) {
	defer om.lockKey(bucket, key)()
	var metaObj *metadata.ObjectMetadata
	var err error
	if versionID != "" {
		metaObj, err = om.metadataStore.GetObject(ctx, bucket, key, versionID)
	} else {
		metaObj, err = om.metadataStore.GetObject(ctx, bucket, key)
	}
	if err != nil {
		if err == metadata.ErrObjectNotFound {
			return nil, nil, nil, ErrObjectNotFound
		}
		return nil, nil, nil, fmt.Errorf("failed to get object metadata: %w", err)
	}
	if isMetadataDeleteMarker(metaObj) {
		return nil, nil, nil, ErrObjectNotFound
	}

	resolvedVersion := versionID
	if resolvedVersion == "" {
		resolvedVersion = metaObj.VersionID
	}
	objectRef := om.objectRef(bucket, key)
	if resolvedVersion != "" {
		objectRef = om.versionRef(bucket, key, resolvedVersion)
	}

	reader, sidecar, err := om.storage.Get(ctx, objectRef)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get object data: %w", err)
	}
	return reader, sidecar, metaObj, nil
}

// PutObjectRaw is the replica-side write of a raw ciphertext transfer.
func (om *objectManager) PutObjectRaw(ctx context.Context, bucket, key string, data io.Reader, sidecar map[string]string, metaObj *metadata.ObjectMetadata) (resultErr error) {
	if err := om.validateObjectName(key); err != nil {
		return err
	}
	if metaObj == nil {
		return fmt.Errorf("raw replication requires object metadata")
	}
	if err := om.checkDiskSpace(); err != nil {
		return err
	}
	ref := om.versionRef(bucket, key, metaObj.VersionID)
	sidecarCopy := make(map[string]string, len(sidecar))
	maps.Copy(sidecarCopy, sidecar)
	// The entry's Object Lock state is the one the copy keeps.
	setLockFieldsOf(sidecarCopy, metaObj)

	defer om.lockKey(bucket, key)()
	existing, err := om.currentEntry(ctx, bucket, key)
	if err != nil {
		return fmt.Errorf("failed to read replica destination metadata: %w", err)
	}
	entry, err := om.rawEntry(ctx, bucket, key, metaObj, existing)
	if entry == nil {
		return err
	}
	previous, err := om.keepRawPrevious(ctx, ref, entry, existing)
	if err != nil {
		return err
	}
	defer previous.settle(&resultErr)
	if err := om.storage.Put(ctx, ref, data, sidecarCopy); err != nil {
		return fmt.Errorf("failed to store raw replica: %w", err)
	}
	landing, err := om.saveRawEntry(ctx, ref, entry, existing)
	if err != nil {
		return err
	}
	previous.committed = true
	om.settleRawUsage(ctx, entry, landing, existing)
	return nil
}

// rawEntry is the entry a raw copy of metaObj lands with here: nil when it
// lands no data here, older than the write here or with its data on other
// nodes. A copy keeps the newest locations of its write, those it carries or
// those here.
func (om *objectManager) rawEntry(ctx context.Context, bucket, key string, metaObj, existing *metadata.ObjectMetadata) (*metadata.ObjectMetadata, error) {
	if metaObj.VersionID == "" && laterWriteHere(existing, metaObj.LastModified, metaObj.WrittenAt) {
		return nil, nil
	}
	// Normalise ownership fields the primary set for its own store.
	entry := *metaObj
	entry.Bucket, entry.Key = bucket, key
	here, err := om.writeHere(ctx, bucket, key, entry.VersionID, existing,
		entry.ETag, entry.LastModified.Unix(), entry.WrittenAt)
	if err != nil {
		return nil, err
	}
	if here != nil && compareLocations(entry.LocationsGen, entry.Locations, here.LocationsGen, here.Locations) < 0 {
		takePlacement(&entry, here)
	}
	if !om.holdsData(&entry) {
		return nil, nil
	}
	return &entry, nil
}

// keepRawPrevious backs up the file a raw copy lands on, where there is one.
// The entry it is of decides, at the next start, whether to put it back.
func (om *objectManager) keepRawPrevious(ctx context.Context, ref storage.ObjectRef, entry, existing *metadata.ObjectMetadata) (*overwrite, error) {
	exists, err := om.storage.Exists(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("failed to check replica destination: %w", err)
	}
	if !exists {
		return &overwrite{}, nil
	}
	previous := existing
	if entry.VersionID != "" {
		previous, err = om.metadataStore.GetObject(ctx, entry.Bucket, entry.Key, entry.VersionID)
		if err != nil && !errors.Is(err, metadata.ErrObjectNotFound) && !errors.Is(err, metadata.ErrVersionNotFound) {
			return nil, fmt.Errorf("failed to read replica version metadata: %w", err)
		}
	}
	restore, cleanup, err := om.backupStorageObject(ctx, ref, previous)
	if err != nil {
		return nil, fmt.Errorf("failed to back up replica destination: %w", err)
	}
	return &overwrite{restore: restore, cleanup: cleanup}, nil
}

// saveRawEntry commits the entry of a raw copy, and returns where a version
// landed; nothing for an object without one.
func (om *objectManager) saveRawEntry(ctx context.Context, ref storage.ObjectRef, entry, existing *metadata.ObjectMetadata) (versionLanding, error) {
	if entry.VersionID == "" {
		if err := om.metadataStore.PutObject(ctx, entry); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": entry.Bucket, "key": entry.Key}).
				Error("Raw replica: failed to save object metadata")
			return versionLanding{}, fmt.Errorf("failed to save replica metadata: %w", err)
		}
		if !sameWrite(existing, entry) {
			om.dropStaleShards(ctx, entry, ref)
		}
		return versionLanding{}, nil
	}
	landing, err := om.landReplicatedVersion(ctx, entry.Bucket, entry.Key, entry.VersionID, entry.LastModified, entry.WrittenAt, existing)
	if err != nil {
		return landing, err
	}
	entry.IsLatest = landing.latest
	version := &metadata.ObjectVersion{
		VersionID:    entry.VersionID,
		IsLatest:     landing.latest,
		Key:          entry.Key,
		Size:         entry.Size,
		ETag:         entry.ETag,
		LastModified: entry.LastModified,
		StorageClass: entry.StorageClass,
	}
	if err := om.metadataStore.PutObjectVersion(ctx, entry, version); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"bucket": entry.Bucket, "key": entry.Key}).
			Error("Raw replica: failed to save object version metadata")
		return landing, fmt.Errorf("failed to save replica metadata: %w", err)
	}
	return landing, nil
}

// settleRawUsage counts what a raw copy added to its bucket and its tenant.
func (om *objectManager) settleRawUsage(ctx context.Context, entry *metadata.ObjectMetadata, landing versionLanding, existing *metadata.ObjectMetadata) {
	if entry.VersionID != "" {
		om.updateUsageAfterReplicatedVersion(ctx, entry.Bucket, entry.Key, entry.Size, landing, existing)
		return
	}
	tenantID, bucketName := om.parseBucketPath(entry.Bucket)
	om.updateBucketMetricsAfterPut(ctx, tenantID, bucketName, entry.Bucket, entry.Key, entry.Size, false, existing)
	om.updateTenantQuotaAfterPut(ctx, tenantID, entry.Key, entry.Size, false, existing)
}
