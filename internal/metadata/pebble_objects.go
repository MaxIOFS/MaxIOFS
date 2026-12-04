package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/sirupsen/logrus"
)

// ==================== Object Operations ====================

// PutObject stores or updates object metadata and its tag indices atomically.
func (s *PebbleStore) PutObject(ctx context.Context, obj *ObjectMetadata) (err error) {
	if obj == nil {
		return fmt.Errorf("object metadata cannot be nil")
	}
	if obj.Bucket == "" || obj.Key == "" {
		return ErrInvalidKey
	}

	mu := s.getBucketMutationMutex(obj.Bucket)
	mu.Lock()
	defer func() {
		mu.Unlock()
		if err == nil {
			err = s.waitForWAL()
		}
	}()
	if err := s.rejectWriteToDeletedBucket(obj.Bucket); err != nil {
		return err
	}

	now := time.Now()
	if obj.CreatedAt.IsZero() {
		obj.CreatedAt = now
	}
	obj.UpdatedAt = now
	if obj.LastModified.IsZero() || obj.LastModified.Unix() <= 0 {
		obj.LastModified = now
	}

	data, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("failed to marshal object: %w", err)
	}

	batch := s.db.NewBatch()
	defer batch.Close() //nolint:errcheck

	if existingData, err := s.pebbleGet(objectKey(obj.Bucket, obj.Key)); err == nil {
		var existing ObjectMetadata
		if err := json.Unmarshal(existingData, &existing); err == nil {
			for tagKey, tagValue := range existing.Tags {
				idxKey := tagIndexKey(obj.Bucket, tagKey, tagValue, obj.Key)
				if err := batch.Delete(idxKey, nil); err != nil {
					return fmt.Errorf("failed to delete old tag index: %w", err)
				}
			}
			if obj.VersionID == "" || obj.IsLatest {
				if err := replaceCurrent(batch, obj.Bucket, obj.Key, obj.VersionID, &existing); err != nil {
					return err
				}
			}
		}
	} else if err != pebble.ErrNotFound {
		return fmt.Errorf("failed to get existing object: %w", err)
	}

	if obj.VersionID != "" {
		vKey := objectVersionKey(obj.Bucket, obj.Key, obj.VersionID)
		if err := batch.Set(vKey, data, nil); err != nil {
			return fmt.Errorf("failed to set versioned object in batch: %w", err)
		}
	}
	if obj.VersionID == "" || obj.IsLatest {
		key := objectKey(obj.Bucket, obj.Key)
		if err := batch.Set(key, data, nil); err != nil {
			return fmt.Errorf("failed to set object in batch: %w", err)
		}
	}

	for tagKey, tagValue := range obj.Tags {
		idxKey := tagIndexKey(obj.Bucket, tagKey, tagValue, obj.Key)
		if err := batch.Set(idxKey, []byte{}, nil); err != nil {
			return fmt.Errorf("failed to set tag index in batch: %w", err)
		}
	}

	// Publish under the bucket lock; wait for durability after releasing it.
	if err := s.commitNoSync(batch); err != nil {
		return fmt.Errorf("failed to commit object: %w", err)
	}

	s.logger.WithFields(logrus.Fields{
		"bucket": obj.Bucket,
		"key":    obj.Key,
		"size":   obj.Size,
	}).Debug("Object metadata stored in Pebble")

	return nil
}

// replaceCurrent adds to batch what replacing current, the current entry of
// key, with a write of versionID does to its versions, as S3 keeps them: a
// null object a version replaces is kept as the null version; a null write
// replaces the null version, and the version it replaces is no longer the
// latest.
func replaceCurrent(batch *pebble.Batch, bucket, key, versionID string, current *ObjectMetadata) error {
	nullKey := objectVersionKey(bucket, key, NullVersionID)
	switch {
	case versionID != "" && versionID != NullVersionID && current.VersionID == "":
		kept := *current
		kept.VersionID, kept.IsLatest = NullVersionID, false
		data, err := json.Marshal(&kept)
		if err != nil {
			return fmt.Errorf("failed to marshal the null version: %w", err)
		}
		if err := batch.Set(nullKey, data, nil); err != nil {
			return fmt.Errorf("failed to keep the null version: %w", err)
		}
	case versionID == "" && current.VersionID != "":
		if err := batch.Delete(nullKey, nil); err != nil {
			return fmt.Errorf("failed to replace the null version: %w", err)
		}
		if current.VersionID == NullVersionID {
			return nil
		}
		previous := *current
		previous.IsLatest = false
		data, err := json.Marshal(&previous)
		if err != nil {
			return fmt.Errorf("failed to marshal the previous version: %w", err)
		}
		if err := batch.Set(objectVersionKey(bucket, key, current.VersionID), data, nil); err != nil {
			return fmt.Errorf("failed to mark the previous version: %w", err)
		}
	}
	return nil
}

// GetObject retrieves object metadata; optionally retrieves a specific version.
// The null version is the current entry while it has no version ID.
func (s *PebbleStore) GetObject(ctx context.Context, bucket, key string, versionID ...string) (*ObjectMetadata, error) {
	if bucket == "" || key == "" {
		return nil, ErrInvalidKey
	}
	if len(versionID) > 0 && versionID[0] == NullVersionID {
		current, err := s.GetObject(ctx, bucket, key)
		if err == nil && current.VersionID == "" {
			return current, nil
		}
		if err != nil && err != ErrObjectNotFound {
			return nil, err
		}
		return s.getObjectEntry(objectVersionKey(bucket, key, NullVersionID), bucket, key)
	}

	var objKey []byte
	if len(versionID) > 0 && versionID[0] != "" {
		objKey = objectVersionKey(bucket, key, versionID[0])
	} else {
		objKey = objectKey(bucket, key)
	}

	data, err := s.pebbleGet(objKey)
	if err == pebble.ErrNotFound {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get object: %w", err)
	}

	var obj ObjectMetadata
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("failed to unmarshal object: %w", err)
	}

	// Ensure bucket/key are always populated (version entries may omit them)
	if obj.Bucket == "" {
		obj.Bucket = bucket
	}
	if obj.Key == "" {
		obj.Key = key
	}
	return &obj, nil
}

// DeleteObject removes object metadata and its tag indices atomically.
func (s *PebbleStore) DeleteObject(ctx context.Context, bucket, key string, versionID ...string) error {
	if bucket == "" || key == "" {
		return ErrInvalidKey
	}

	var objKey []byte
	if len(versionID) > 0 && versionID[0] != "" {
		objKey = objectVersionKey(bucket, key, versionID[0])
	} else {
		objKey = objectKey(bucket, key)
	}

	// Read current value to find tag indices to remove
	data, err := s.pebbleGet(objKey)
	if err == pebble.ErrNotFound {
		return ErrObjectNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to get object: %w", err)
	}

	var obj ObjectMetadata
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("failed to unmarshal object: %w", err)
	}

	batch := s.db.NewBatch()
	defer batch.Close() //nolint:errcheck

	for tagKey, tagValue := range obj.Tags {
		idxKey := tagIndexKey(bucket, tagKey, tagValue, key)
		if err := batch.Delete(idxKey, nil); err != nil {
			s.logger.WithError(err).Warn("Failed to delete tag index in batch")
		}
	}

	if err := batch.Delete(objKey, nil); err != nil {
		return fmt.Errorf("failed to delete object in batch: %w", err)
	}

	if err := batch.Commit(pebble.Sync); err != nil {
		return fmt.Errorf("failed to commit delete: %w", err)
	}

	s.logger.WithFields(logrus.Fields{
		"bucket": bucket,
		"key":    key,
	}).Debug("Object metadata deleted from Pebble")

	return nil
}

// ListObjects lists objects in a bucket with optional prefix and marker-based pagination.
func (s *PebbleStore) ListObjects(ctx context.Context, bucket, prefix, marker string, maxKeys int) ([]*ObjectMetadata, string, error) {
	if bucket == "" {
		return nil, "", fmt.Errorf("bucket name is required")
	}
	if maxKeys <= 0 {
		maxKeys = 1000
	}

	var lower []byte
	if prefix != "" {
		lower = objectPrefixKey(bucket, prefix)
	} else {
		lower = objectListPrefix(bucket)
	}

	iter, err := s.pebbleIter(lower)
	if err != nil {
		return nil, "", err
	}
	defer iter.Close() //nolint:errcheck

	var objects []*ObjectMetadata
	var nextMarker string
	count := 0
	started := marker == ""

	var valid bool
	if marker != "" {
		valid = iter.SeekGE(objectKey(bucket, marker))
	} else {
		valid = iter.First()
	}

	// lastKey tracks the last key consumed by this page.
	var lastKey string
	for ; valid; valid = iter.Next() {
		objKeyStr := extractObjectKeyFromKey(string(iter.Key()))

		if !started {
			if objKeyStr == marker {
				// Found the marker key — skip it (exclusive lower bound).
				started = true
				continue
			}
			started = true
		}

		if count >= maxKeys {
			nextMarker = lastKey
			break
		}

		val := iter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)

		var obj ObjectMetadata
		if err := json.Unmarshal(valCopy, &obj); err != nil {
			s.logger.WithError(err).Warn("Failed to unmarshal object metadata")
			continue
		}
		objects = append(objects, &obj)
		lastKey = objKeyStr
		count++
	}

	if err := iter.Error(); err != nil {
		return nil, "", fmt.Errorf("failed during object list: %w", err)
	}
	return objects, nextMarker, nil
}

// isCommonPrefix reports whether a marker can be a common prefix of a listing by
// prefix and delimiter, so the listing resumes after its whole group. A common
// prefix is longer than the prefix: a marker equal to it, as the key of a folder
// object "dir/" listed by "dir/", or shorter, is a key.
func isCommonPrefix(marker, prefix, delimiter string) bool {
	return delimiter != "" && len(marker) > len(prefix) &&
		strings.HasPrefix(marker, prefix) && strings.HasSuffix(marker, delimiter)
}

// ListObjectsDelimited lists objects with delimiter support using SeekGE to skip
func (s *PebbleStore) ListObjectsDelimited(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int) (*DelimitedListResult, error) {
	if bucket == "" {
		return nil, fmt.Errorf("bucket name is required")
	}
	if maxKeys <= 0 {
		maxKeys = 1000
	}

	var lower []byte
	if prefix != "" {
		lower = objectPrefixKey(bucket, prefix)
	} else {
		lower = objectListPrefix(bucket)
	}

	iter, err := s.pebbleIter(lower)
	if err != nil {
		return nil, err
	}
	defer iter.Close() //nolint:errcheck

	result := &DelimitedListResult{}
	seenPrefixes := make(map[string]bool)
	count := 0 // objects + common prefixes counted together

	// lastItem tracks the last object key or common prefix RETURNED in this
	var lastItem string

	var valid bool
	started := marker == ""
	if marker != "" {
		if isCommonPrefix(marker, prefix, delimiter) {
			// The marker is a common prefix returned by a previous page:
			// resume after the entire prefix group.
			skipTarget := prefixEnd(objectPrefixKey(bucket, marker))
			if skipTarget != nil {
				valid = iter.SeekGE(skipTarget)
			}
			started = true
		} else {
			valid = iter.SeekGE(objectKey(bucket, marker))
		}
	} else {
		valid = iter.First()
	}

	for ; valid; valid = iter.Next() {
		objKeyStr := extractObjectKeyFromKey(string(iter.Key()))

		if !started {
			if objKeyStr == marker {
				started = true
				continue
			}
			started = true
		}

		// Check if this key forms a common prefix (is inside a "folder")
		if delimiter != "" && len(objKeyStr) > len(prefix) {
			remaining := objKeyStr[len(prefix):]
			delimIdx := strings.Index(remaining, delimiter)
			if delimIdx >= 0 {
				// Found delimiter — this is inside a folder.
				commonPrefix := prefix + remaining[:delimIdx+len(delimiter)]
				if !seenPrefixes[commonPrefix] {
					if count >= maxKeys {
						result.IsTruncated = true
						result.NextMarker = lastItem
						break
					}
					seenPrefixes[commonPrefix] = true
					result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix)
					lastItem = commonPrefix
					count++
				}
				// Skip past all keys under this common prefix using SeekGE.
				// Build the key that comes immediately after all keys with this prefix.
				skipTo := objectPrefixKey(bucket, commonPrefix)
				skipTarget := prefixEnd(skipTo)
				if skipTarget != nil {
					valid = iter.SeekGE(skipTarget)
					if !valid {
						break
					}
					// iter.Next() will be called by the loop, but SeekGE already
					// positioned us at the right key, so re-process this key.
					goto processKey
				}
				continue
			}
		}

	processKey:
		// Re-extract key after potential SeekGE
		objKeyStr = extractObjectKeyFromKey(string(iter.Key()))

		// Re-check delimiter after SeekGE repositioned us
		if delimiter != "" && len(objKeyStr) > len(prefix) {
			remaining := objKeyStr[len(prefix):]
			delimIdx := strings.Index(remaining, delimiter)
			if delimIdx >= 0 {
				commonPrefix := prefix + remaining[:delimIdx+len(delimiter)]
				if !seenPrefixes[commonPrefix] {
					if count >= maxKeys {
						result.IsTruncated = true
						result.NextMarker = lastItem
						break
					}
					seenPrefixes[commonPrefix] = true
					result.CommonPrefixes = append(result.CommonPrefixes, commonPrefix)
					lastItem = commonPrefix
					count++
				}
				skipTo := objectPrefixKey(bucket, commonPrefix)
				skipTarget := prefixEnd(skipTo)
				if skipTarget != nil {
					valid = iter.SeekGE(skipTarget)
					if !valid {
						break
					}
					goto processKey
				}
				continue
			}
		}

		if count >= maxKeys {
			result.IsTruncated = true
			result.NextMarker = lastItem
			break
		}

		val := iter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)

		var obj ObjectMetadata
		if err := json.Unmarshal(valCopy, &obj); err != nil {
			s.logger.WithError(err).Warn("Failed to unmarshal object metadata")
			continue
		}
		result.Objects = append(result.Objects, &obj)
		lastItem = objKeyStr
		count++
	}

	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("failed during delimited object list: %w", err)
	}
	return result, nil
}

// ObjectExists checks if an object exists in the store.
func (s *PebbleStore) ObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if bucket == "" || key == "" {
		return false, ErrInvalidKey
	}

	objKey := objectKey(bucket, key)
	if _, closer, err := s.db.Get(objKey); err == pebble.ErrNotFound {
		return false, nil
	} else if err != nil {
		return false, err
	} else {
		_ = closer.Close()
		return true, nil
	}
}

// ==================== Object Versioning ====================

// PutObjectVersion stores a new object version, marking previous versions as not-latest.
func (s *PebbleStore) PutObjectVersion(ctx context.Context, obj *ObjectMetadata, version *ObjectVersion) (err error) {
	if obj == nil || version == nil {
		return fmt.Errorf("object and version metadata cannot be nil")
	}

	mu := s.getBucketMutationMutex(obj.Bucket)
	mu.Lock()
	defer func() {
		mu.Unlock()
		if err == nil {
			err = s.waitForWAL()
		}
	}()
	if err := s.rejectWriteToDeletedBucket(obj.Bucket); err != nil {
		return err
	}

	batch := s.db.NewBatch()
	defer batch.Close() //nolint:errcheck

	if version.IsLatest {
		if currentData, err := s.pebbleGet(objectKey(obj.Bucket, obj.Key)); err == nil {
			var current ObjectMetadata
			if err := json.Unmarshal(currentData, &current); err == nil {
				if err := replaceCurrent(batch, obj.Bucket, obj.Key, version.VersionID, &current); err != nil {
					return err
				}
			}
		} else if err != pebble.ErrNotFound {
			return fmt.Errorf("failed to get the current object: %w", err)
		}
		// Read existing versions and mark them as not-latest
		prefix := []byte(fmt.Sprintf("version:%s:%s:", obj.Bucket, obj.Key))
		iter, err := s.pebbleIter(prefix)
		if err != nil {
			return err
		}

		type versionUpdate struct {
			key  []byte
			data []byte
		}
		var updates []versionUpdate

		for iter.First(); iter.Valid(); iter.Next() {
			// Version entries are stored as ObjectMetadata (may be legacy ObjectVersion
			// for older data — both formats share is_latest so unmarshal works for both).
			var existing ObjectMetadata
			if err := json.Unmarshal(iter.Value(), &existing); err != nil {
				continue
			}
			if existing.Key != obj.Key {
				continue
			}
			if existing.IsLatest {
				existing.IsLatest = false
				updatedData, err := json.Marshal(&existing)
				if err != nil {
					continue
				}
				keyCopy := make([]byte, len(iter.Key()))
				copy(keyCopy, iter.Key())
				updates = append(updates, versionUpdate{key: keyCopy, data: updatedData})
			}
		}
		iterErr := iter.Error()
		_ = iter.Close()
		if iterErr != nil {
			return fmt.Errorf("failed iterating versions: %w", iterErr)
		}

		for _, u := range updates {
			if err := batch.Set(u.key, u.data, nil); err != nil {
				s.logger.WithError(err).Warn("Failed to update existing version in batch")
			}
		}
	}

	obj.VersionID = version.VersionID
	obj.IsLatest = version.IsLatest
	versionKey := objectVersionKey(obj.Bucket, obj.Key, version.VersionID)
	versionData, err := json.Marshal(obj)
	if err != nil {
		return fmt.Errorf("failed to marshal version: %w", err)
	}
	if err := batch.Set(versionKey, versionData, nil); err != nil {
		return fmt.Errorf("failed to set version in batch: %w", err)
	}

	// Update main object entry if this is the latest version
	if version.IsLatest {
		objKey := objectKey(obj.Bucket, obj.Key)
		if err := batch.Set(objKey, versionData, nil); err != nil {
			return fmt.Errorf("failed to set object in batch: %w", err)
		}
	}

	return s.commitNoSync(batch)
}

// GetObjectVersions retrieves all versions of an object sorted newest-first.
func (s *PebbleStore) GetObjectVersions(ctx context.Context, bucket, key string) ([]*ObjectVersion, error) {
	prefix := []byte(fmt.Sprintf("version:%s:%s:", bucket, key))
	iter, err := s.pebbleIter(prefix)
	if err != nil {
		return nil, err
	}
	defer iter.Close() //nolint:errcheck

	var versions []*ObjectVersion
	for iter.First(); iter.Valid(); iter.Next() {
		val := iter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)

		// Version entries are stored as ObjectMetadata (with a subset of fields
		// matching ObjectVersion).  Older entries may be plain ObjectVersion JSON
		// — both formats share the same JSON field names for these fields.
		var obj ObjectMetadata
		if err := json.Unmarshal(valCopy, &obj); err != nil {
			s.logger.WithError(err).Warn("Failed to unmarshal version metadata")
			continue
		}
		if obj.Key != key {
			continue
		}
		versions = append(versions, &ObjectVersion{
			VersionID:    obj.VersionID,
			IsLatest:     obj.IsLatest,
			Key:          obj.Key,
			Size:         obj.Size,
			ETag:         obj.ETag,
			LastModified: obj.LastModified,
			WrittenAt:    obj.WrittenAt,
			StorageClass: obj.StorageClass,
		})
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("failed during version list: %w", err)
	}
	// While a null object is current no version is the latest, whatever an
	// entry written before that was kept says.
	if current, err := s.getObjectEntry(objectKey(bucket, key), bucket, key); err == nil && current.VersionID == "" {
		for _, v := range versions {
			v.IsLatest = false
		}
	}

	sort.Slice(versions, func(i, j int) bool {
		return versions[i].LastModified.After(versions[j].LastModified)
	})
	return versions, nil
}

// ListObjectVersionsPage reads one page of the versions of a bucket, as S3 lists
// them. It walks the current entries, which order keys as S3 does, and reads
// the versions of each key, so a page costs what it returns whatever the bucket
// holds. Every key with versions has a current entry: DeleteObjectVersion
// removes it with the last one.
//
// keyMarker and versionIDMarker are the last entry returned: the page starts
// after them. keyMarker alone starts after that key, or after that common prefix.
func (s *PebbleStore) ListObjectVersionsPage(ctx context.Context, bucket, prefix, delimiter, keyMarker, versionIDMarker string, maxKeys int) (*VersionsPage, error) {
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	current, err := s.pebbleIter(objectPrefixKey(bucket, prefix))
	if err != nil {
		return nil, err
	}
	defer current.Close() //nolint:errcheck
	versions, err := s.pebbleIter([]byte(fmt.Sprintf("version:%s:", bucket)))
	if err != nil {
		return nil, err
	}
	defer versions.Close() //nolint:errcheck

	var start []byte
	switch {
	case keyMarker == "":
		start = objectPrefixKey(bucket, prefix)
	case versionIDMarker != "":
		start = objectKey(bucket, keyMarker)
	case isCommonPrefix(keyMarker, prefix, delimiter):
		start = prefixEnd(objectKey(bucket, keyMarker))
	default:
		start = append(objectKey(bucket, keyMarker), 0)
	}

	page := &VersionsPage{}
	returned := 0
	full := func() bool {
		if returned < maxKeys {
			returned++
			return false
		}
		page.IsTruncated = true
		return true
	}
	listPrefix := len(objectListPrefix(bucket))
	for valid := current.SeekGE(start); valid; {
		key := string(current.Key()[listPrefix:])
		if delimiter != "" {
			if at := strings.Index(key[len(prefix):], delimiter); at >= 0 {
				common := key[:len(prefix)+at+len(delimiter)]
				if full() {
					return page, nil
				}
				page.CommonPrefixes = append(page.CommonPrefixes, common)
				page.NextKeyMarker, page.NextVersionIDMarker = common, ""
				valid = current.SeekGE(prefixEnd(objectKey(bucket, common)))
				continue
			}
		}
		var head ObjectMetadata
		if err := json.Unmarshal(current.Value(), &head); err != nil {
			s.logger.WithError(err).WithField("key", key).Warn("Failed to unmarshal object")
			valid = current.Next()
			continue
		}
		entries, err := s.versionsOfKey(versions, bucket, key, &head)
		if err != nil {
			return nil, err
		}
		if key == keyMarker && versionIDMarker != "" {
			entries = versionsAfter(entries, versionIDMarker)
		}
		for _, entry := range entries {
			if full() {
				return page, nil
			}
			page.Versions = append(page.Versions, entry)
			page.NextKeyMarker, page.NextVersionIDMarker = key, versionLabel(entry)
		}
		valid = current.Next()
	}
	if err := current.Error(); err != nil {
		return nil, fmt.Errorf("failed iterating objects: %w", err)
	}
	return page, nil
}

// versionsOfKey is every version of key, newest first, read with iter, an
// iterator over the versions of the bucket: head is the key's current entry.
func (s *PebbleStore) versionsOfKey(iter *pebble.Iterator, bucket, key string, head *ObjectMetadata) ([]*ObjectVersion, error) {
	var found []*ObjectVersion
	prefix := objectVersionKey(bucket, key, "")
	for valid := iter.SeekGE(prefix); valid && bytes.HasPrefix(iter.Key(), prefix); valid = iter.Next() {
		var entry ObjectMetadata
		if err := json.Unmarshal(iter.Value(), &entry); err != nil {
			s.logger.WithError(err).WithField("key", key).Warn("Failed to unmarshal version")
			continue
		}
		// A key that goes on after a colon shares the prefix.
		if entry.Key == key {
			found = append(found, versionEntry(&entry))
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("failed iterating versions: %w", err)
	}
	switch {
	case head.VersionID == "":
		// While a null object is current, it is the latest and no entry says so.
		for _, entry := range found {
			entry.IsLatest = false
		}
		null := versionEntry(head)
		null.IsLatest = true
		found = append(found, null)
	case len(found) == 0:
		found = append(found, versionEntry(head))
	}
	sort.Slice(found, func(i, j int) bool {
		a, b := found[i], found[j]
		if !a.LastModified.Equal(b.LastModified) {
			return a.LastModified.After(b.LastModified)
		}
		if a.WrittenAt != b.WrittenAt {
			return a.WrittenAt > b.WrittenAt
		}
		return a.VersionID > b.VersionID
	})
	return found, nil
}

func versionEntry(obj *ObjectMetadata) *ObjectVersion {
	return &ObjectVersion{
		VersionID:    obj.VersionID,
		IsLatest:     obj.IsLatest,
		Key:          obj.Key,
		Size:         obj.Size,
		ETag:         obj.ETag,
		LastModified: obj.LastModified,
		WrittenAt:    obj.WrittenAt,
		StorageClass: obj.StorageClass,
	}
}

// versionLabel is how S3 names a version: the null version has no ID here.
func versionLabel(v *ObjectVersion) string {
	if v.VersionID == "" {
		return NullVersionID
	}
	return v.VersionID
}

// versionsAfter is the part of entries after the version marker names. A marker
// deleted since is placed by its ID, which grows with time.
func versionsAfter(entries []*ObjectVersion, marker string) []*ObjectVersion {
	for i, entry := range entries {
		if versionLabel(entry) == marker {
			return entries[i+1:]
		}
	}
	for i, entry := range entries {
		if versionLabel(entry) < marker {
			return entries[i:]
		}
	}
	return nil
}

// ListAllObjectVersions lists all versions of all objects in a bucket. It holds
// them all in memory: a client's listing goes through ListObjectVersionsPage.
func (s *PebbleStore) ListAllObjectVersions(ctx context.Context, bucket, prefix string, maxKeys int) ([]*ObjectVersion, error) {
	var allVersions []*ObjectVersion
	keysWithVersions := make(map[string]bool)

	// First pass: collect versioned entries
	versionPrefix := []byte(fmt.Sprintf("version:%s:%s", bucket, prefix))
	vIter, err := s.pebbleIter(versionPrefix)
	if err != nil {
		return nil, err
	}
	for vIter.First(); vIter.Valid(); vIter.Next() {
		val := vIter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)

		// Version entries stored as ObjectMetadata; older entries may be plain
		// ObjectVersion JSON — both share the same JSON field names here.
		var obj ObjectMetadata
		if err := json.Unmarshal(valCopy, &obj); err != nil {
			s.logger.WithError(err).Warn("Failed to unmarshal version")
			continue
		}
		if prefix != "" && !strings.HasPrefix(obj.Key, prefix) {
			continue
		}
		allVersions = append(allVersions, &ObjectVersion{
			VersionID:    obj.VersionID,
			IsLatest:     obj.IsLatest,
			Key:          obj.Key,
			Size:         obj.Size,
			ETag:         obj.ETag,
			LastModified: obj.LastModified,
			WrittenAt:    obj.WrittenAt,
			StorageClass: obj.StorageClass,
		})
		keysWithVersions[obj.Key] = true
		if maxKeys > 0 && len(allVersions) >= maxKeys {
			break
		}
	}
	vIterErr := vIter.Error()
	_ = vIter.Close()
	if vIterErr != nil {
		return nil, fmt.Errorf("failed iterating versions: %w", vIterErr)
	}

	// Second pass: non-versioned objects (no version entry, just an obj: entry)
	if maxKeys <= 0 || len(allVersions) < maxKeys {
		oIter, err := s.pebbleIter(objectPrefixKey(bucket, prefix))
		if err != nil {
			return nil, err
		}
		for oIter.First(); oIter.Valid(); oIter.Next() {
			val := oIter.Value()
			valCopy := make([]byte, len(val))
			copy(valCopy, val)

			var obj ObjectMetadata
			if err := json.Unmarshal(valCopy, &obj); err != nil {
				s.logger.WithError(err).Warn("Failed to unmarshal object")
				continue
			}
			// A key with versions is listed by them, but for a current null
			// object, which is no version entry.
			if keysWithVersions[obj.Key] && obj.VersionID != "" {
				continue
			}
			if prefix != "" && !strings.HasPrefix(obj.Key, prefix) {
				continue
			}
			allVersions = append(allVersions, &ObjectVersion{
				Key:          obj.Key,
				VersionID:    "",
				IsLatest:     true,
				LastModified: obj.LastModified,
				WrittenAt:    obj.WrittenAt,
				ETag:         obj.ETag,
				Size:         obj.Size,
				StorageClass: obj.StorageClass,
			})
			if maxKeys > 0 && len(allVersions) >= maxKeys {
				break
			}
		}
		oIterErr := oIter.Error()
		_ = oIter.Close()
		if oIterErr != nil {
			return nil, fmt.Errorf("failed iterating objects: %w", oIterErr)
		}
	}

	// While a null object is current no version of its key is the latest.
	nullCurrent := make(map[string]bool)
	for _, v := range allVersions {
		if v.VersionID == "" {
			nullCurrent[v.Key] = true
		}
	}
	for _, v := range allVersions {
		if v.VersionID != "" && nullCurrent[v.Key] {
			v.IsLatest = false
		}
	}

	sort.Slice(allVersions, func(i, j int) bool {
		if allVersions[i].Key != allVersions[j].Key {
			return allVersions[i].Key < allVersions[j].Key
		}
		return allVersions[i].LastModified.After(allVersions[j].LastModified)
	})
	return allVersions, nil
}

// HasActiveComplianceRetention returns true if any object or version in the bucket
// has COMPLIANCE-mode retention that has not yet expired, or has a legal hold applied.
func (s *PebbleStore) HasActiveComplianceRetention(ctx context.Context, bucket string) (bool, error) {
	now := time.Now()

	// Check versioned objects (stored under "version:{bucket}:..." keys, full ObjectMetadata JSON)
	versionPrefix := []byte(fmt.Sprintf("version:%s:", bucket))
	vIter, err := s.pebbleIter(versionPrefix)
	if err != nil {
		return false, err
	}
	found := false
	for vIter.First(); vIter.Valid(); vIter.Next() {
		val := vIter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)
		var obj ObjectMetadata
		if jsonErr := json.Unmarshal(valCopy, &obj); jsonErr != nil {
			continue
		}
		if obj.LegalHold {
			found = true
			break
		}
		if obj.Retention != nil && obj.Retention.Mode == "COMPLIANCE" && obj.Retention.RetainUntilDate.After(now) {
			found = true
			break
		}
	}
	vIterErr := vIter.Error()
	_ = vIter.Close()
	if vIterErr != nil {
		return false, fmt.Errorf("failed iterating versions: %w", vIterErr)
	}
	if found {
		return true, nil
	}

	// Check current-version (non-versioned) objects (stored under "obj:{bucket}:..." keys)
	objectPrefix := []byte(fmt.Sprintf("obj:%s:", bucket))
	oIter, err := s.pebbleIter(objectPrefix)
	if err != nil {
		return false, err
	}
	for oIter.First(); oIter.Valid(); oIter.Next() {
		val := oIter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)
		var obj ObjectMetadata
		if jsonErr := json.Unmarshal(valCopy, &obj); jsonErr != nil {
			continue
		}
		if obj.LegalHold {
			found = true
			break
		}
		if obj.Retention != nil && obj.Retention.Mode == "COMPLIANCE" && obj.Retention.RetainUntilDate.After(now) {
			found = true
			break
		}
	}
	oIterErr := oIter.Error()
	_ = oIter.Close()
	if oIterErr != nil {
		return false, fmt.Errorf("failed iterating objects: %w", oIterErr)
	}
	return found, nil
}

// DeleteObjectVersion removes a specific version of an object, and promotes the
func (s *PebbleStore) DeleteObjectVersion(ctx context.Context, bucket, key, versionID string) (err error) {
	mu := s.getBucketMutationMutex(bucket)
	mu.Lock()
	// Sync: a delete that is not durable resurrects the object on the next boot.
	// The wait comes after the bucket lock, so concurrent deletes and writes of
	// the bucket share one fsync instead of queueing for it.
	defer func() {
		mu.Unlock()
		if err == nil {
			err = s.waitForWAL()
		}
	}()

	versionKey := objectVersionKey(bucket, key, versionID)
	objKey := objectKey(bucket, key)
	mainData, mainErr := s.pebbleGet(objKey)
	if mainErr != nil && mainErr != pebble.ErrNotFound {
		return fmt.Errorf("failed to read the main object entry: %w", mainErr)
	}
	var main ObjectMetadata
	mainFound := mainErr == nil && json.Unmarshal(mainData, &main) == nil
	// The null version while it is current is the main entry alone.
	nullCurrent := versionID == NullVersionID && mainFound && main.VersionID == ""

	if !nullCurrent {
		if _, err := s.pebbleGet(versionKey); err == pebble.ErrNotFound {
			return ErrVersionNotFound
		} else if err != nil {
			return fmt.Errorf("failed to get version: %w", err)
		}
	}

	batch := s.db.NewBatch()
	defer batch.Close()

	if err := batch.Delete(versionKey, nil); err != nil {
		return fmt.Errorf("failed to delete version in batch: %w", err)
	}
	if nullCurrent {
		for tagKey, tagValue := range main.Tags {
			if err := batch.Delete(tagIndexKey(bucket, tagKey, tagValue, key), nil); err != nil {
				return fmt.Errorf("failed to delete tag index: %w", err)
			}
		}
	}

	// Does the main entry describe the version being removed? If it describes a
	// different one, it is already correct and must not be touched.
	mainPointsAtDeleted := nullCurrent || (mainFound && main.VersionID == versionID)

	if mainPointsAtDeleted {
		next, err := s.newestRemainingVersion(bucket, key, versionID)
		if err != nil {
			return err
		}
		if next == nil {
			// Nothing left to describe.
			if err := batch.Delete(objKey, nil); err != nil {
				return fmt.Errorf("failed to delete the main object entry: %w", err)
			}
		} else {
			next.IsLatest = true
			promoted, err := json.Marshal(next)
			if err != nil {
				return fmt.Errorf("failed to marshal the promoted version: %w", err)
			}
			if err := batch.Set(objKey, promoted, nil); err != nil {
				return fmt.Errorf("failed to promote the next version: %w", err)
			}
			// The version's own record has to agree that it is now the latest,
			// or the two copies disagree the moment anything reads the list.
			if err := batch.Set(objectVersionKey(bucket, key, next.VersionID), promoted, nil); err != nil {
				return fmt.Errorf("failed to mark the promoted version as latest: %w", err)
			}
		}
	}

	return s.commitNoSync(batch)
}

// newerVersion orders two versions of a key as writes are ordered: by the
// second of their Last-Modified, which is all a write keeps, then by when each
// was written, then by ID. A delete marker's fraction of a second counts for
// nothing.
func newerVersion(a, b *ObjectMetadata) bool {
	if as, bs := a.LastModified.Unix(), b.LastModified.Unix(); as != bs {
		return as > bs
	}
	if a.WrittenAt != b.WrittenAt {
		return a.WrittenAt > b.WrittenAt
	}
	return a.VersionID > b.VersionID
}

// newestRemainingVersion returns the newest version of an object other than the
// one being removed, or nil when none is left.
func (s *PebbleStore) newestRemainingVersion(bucket, key, excludingVersionID string) (*ObjectMetadata, error) {
	prefix := []byte(fmt.Sprintf("version:%s:%s:", bucket, key))
	iter, err := s.pebbleIter(prefix)
	if err != nil {
		return nil, err
	}
	defer iter.Close()

	var newest *ObjectMetadata
	for iter.First(); iter.Valid(); iter.Next() {
		valCopy := append([]byte(nil), iter.Value()...)
		var candidate ObjectMetadata
		if err := json.Unmarshal(valCopy, &candidate); err != nil {
			continue
		}
		// A key that goes on after a colon shares the prefix.
		if candidate.VersionID == excludingVersionID || candidate.Key != key {
			continue
		}
		if newest == nil || newerVersion(&candidate, newest) {
			c := candidate
			newest = &c
		}
	}
	if err := iter.Error(); err != nil {
		return nil, fmt.Errorf("failed while looking for the next version: %w", err)
	}
	return newest, nil
}

// ==================== Tags ====================

// PutObjectTags replaces all tags on an object, updating the tag index atomically.
func (s *PebbleStore) PutObjectTags(ctx context.Context, bucket, key string, tags map[string]string) error {
	mu := s.getBucketMutationMutex(bucket)
	mu.Lock()
	defer mu.Unlock()

	objKey := objectKey(bucket, key)
	data, err := s.pebbleGet(objKey)
	if err == pebble.ErrNotFound {
		return ErrObjectNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to get object: %w", err)
	}

	var obj ObjectMetadata
	if err := json.Unmarshal(data, &obj); err != nil {
		return fmt.Errorf("failed to unmarshal object: %w", err)
	}

	batch := s.db.NewBatch()
	defer batch.Close() //nolint:errcheck

	// Remove old tag indices
	for tagKey, tagValue := range obj.Tags {
		idxKey := tagIndexKey(bucket, tagKey, tagValue, key)
		if err := batch.Delete(idxKey, nil); err != nil {
			return fmt.Errorf("failed to delete tag index %s=%s: %w", tagKey, tagValue, err)
		}
	}

	obj.Tags = tags
	obj.UpdatedAt = time.Now()

	// Create new tag indices
	for tagKey, tagValue := range tags {
		idxKey := tagIndexKey(bucket, tagKey, tagValue, key)
		if err := batch.Set(idxKey, []byte{}, nil); err != nil {
			return fmt.Errorf("failed to set tag index: %w", err)
		}
	}

	newData, err := json.Marshal(&obj)
	if err != nil {
		return fmt.Errorf("failed to marshal object: %w", err)
	}
	if err := batch.Set(objKey, newData, nil); err != nil {
		return fmt.Errorf("failed to set object in batch: %w", err)
	}

	return s.commitNoSync(batch)
}

// GetObjectTags retrieves the tags for an object.
func (s *PebbleStore) GetObjectTags(ctx context.Context, bucket, key string) (map[string]string, error) {
	obj, err := s.GetObject(ctx, bucket, key)
	if err != nil {
		return nil, err
	}
	if obj.Tags == nil {
		return make(map[string]string), nil
	}
	return obj.Tags, nil
}

// DeleteObjectTags removes all tags from an object.
func (s *PebbleStore) DeleteObjectTags(ctx context.Context, bucket, key string) error {
	return s.PutObjectTags(ctx, bucket, key, nil)
}

// ListObjectsByTags returns objects that have all the specified tags.
func (s *PebbleStore) ListObjectsByTags(ctx context.Context, bucket string, tags map[string]string) ([]*ObjectMetadata, error) {
	if len(tags) == 0 {
		return nil, fmt.Errorf("at least one tag is required")
	}

	// Use first tag to get candidates from tag index, then filter
	var firstTagKey, firstTagValue string
	for k, v := range tags {
		firstTagKey = k
		firstTagValue = v
		break
	}

	idxPrefix := tagIndexPrefix(bucket, firstTagKey, firstTagValue)
	idxPrefixStr := string(idxPrefix)
	iter, err := s.pebbleIter(idxPrefix)
	if err != nil {
		return nil, err
	}

	var candidateKeys []string
	for iter.First(); iter.Valid(); iter.Next() {
		k := string(iter.Key())
		if strings.HasPrefix(k, idxPrefixStr) {
			candidateKeys = append(candidateKeys, strings.TrimPrefix(k, idxPrefixStr))
		}
	}
	iterErr := iter.Error()
	_ = iter.Close()
	if iterErr != nil {
		return nil, fmt.Errorf("failed iterating tag index: %w", iterErr)
	}

	var objects []*ObjectMetadata
	for _, objKey := range candidateKeys {
		obj, err := s.GetObject(ctx, bucket, objKey)
		if err != nil {
			continue
		}
		if matchesTags(obj.Tags, tags) {
			objects = append(objects, obj)
		}
	}
	return objects, nil
}

// ==================== Search ====================

// SearchObjects searches objects with filters, using the tag index when tags are specified.
func (s *PebbleStore) SearchObjects(ctx context.Context, bucket, prefix, marker string, maxKeys int, filter *ObjectFilter) ([]*ObjectMetadata, string, error) {
	if bucket == "" {
		return nil, "", fmt.Errorf("bucket name is required")
	}
	if maxKeys <= 0 {
		maxKeys = 1000
	}

	if filter != nil && len(filter.Tags) > 0 {
		return s.searchObjectsWithTags(ctx, bucket, prefix, marker, maxKeys, filter)
	}
	return s.searchObjectsByScan(ctx, bucket, prefix, marker, maxKeys, filter)
}

func (s *PebbleStore) searchObjectsByScan(ctx context.Context, bucket, prefix, marker string, maxKeys int, filter *ObjectFilter) ([]*ObjectMetadata, string, error) {
	if maxKeys <= 0 {
		maxKeys = 1000
	}
	var lower []byte
	if prefix != "" {
		lower = objectPrefixKey(bucket, prefix)
	} else {
		lower = objectListPrefix(bucket)
	}

	iter, err := s.pebbleIter(lower)
	if err != nil {
		return nil, "", err
	}
	defer iter.Close() //nolint:errcheck

	var objects []*ObjectMetadata
	var nextMarker string
	count := 0
	scanned := 0
	scanLimit := 100000
	started := marker == ""

	var valid bool
	if marker != "" {
		valid = iter.SeekGE(objectKey(bucket, marker))
	} else {
		valid = iter.First()
	}

	// lastKey tracks the last key fully consumed by the scan. NextMarker must
	// point at it (S3 semantics: resume strictly after the marker) so the key
	// where the scan stopped is not silently skipped on the next page.
	var lastKey string
	for ; valid; valid = iter.Next() {
		if scanned >= scanLimit {
			nextMarker = lastKey
			break
		}
		scanned++

		objKeyStr := extractObjectKeyFromKey(string(iter.Key()))

		if !started {
			if objKeyStr == marker {
				started = true
				continue
			}
			// objKeyStr > marker (SeekGE guarantee): marker not in store, start here.
			started = true
		}

		if count >= maxKeys {
			nextMarker = lastKey
			break
		}

		val := iter.Value()
		valCopy := make([]byte, len(val))
		copy(valCopy, val)

		var obj ObjectMetadata
		if err := json.Unmarshal(valCopy, &obj); err != nil {
			s.logger.WithError(err).Warn("Failed to unmarshal object during search")
			continue
		}
		if matchesFilter(&obj, filter) {
			objects = append(objects, &obj)
			count++
		}
		lastKey = objKeyStr
	}

	if err := iter.Error(); err != nil {
		return nil, "", fmt.Errorf("failed during object search: %w", err)
	}
	return objects, nextMarker, nil
}

func (s *PebbleStore) searchObjectsWithTags(ctx context.Context, bucket, prefix, marker string, maxKeys int, filter *ObjectFilter) ([]*ObjectMetadata, string, error) {
	var firstTagKey, firstTagValue string
	for k, v := range filter.Tags {
		firstTagKey = k
		firstTagValue = v
		break
	}

	idxPrefix := tagIndexPrefix(bucket, firstTagKey, firstTagValue)
	idxPrefixStr := string(idxPrefix)
	iter, err := s.pebbleIter(idxPrefix)
	if err != nil {
		return nil, "", err
	}

	var candidateKeys []string
	for iter.First(); iter.Valid(); iter.Next() {
		k := string(iter.Key())
		if strings.HasPrefix(k, idxPrefixStr) {
			objKey := strings.TrimPrefix(k, idxPrefixStr)
			if prefix != "" && !strings.HasPrefix(objKey, prefix) {
				continue
			}
			if marker != "" && objKey <= marker {
				continue
			}
			candidateKeys = append(candidateKeys, objKey)
		}
	}
	iterErr := iter.Error()
	_ = iter.Close()
	if iterErr != nil {
		return nil, "", fmt.Errorf("failed iterating tag index: %w", iterErr)
	}

	sort.Strings(candidateKeys)

	var objects []*ObjectMetadata
	page := newPager(maxKeys)
	for _, objKey := range candidateKeys {
		if page.full() {
			break
		}
		obj, err := s.GetObject(ctx, bucket, objKey)
		if err != nil {
			continue
		}
		if matchesFilter(obj, filter) {
			objects = append(objects, obj)
			page.took(objKey)
		}
	}
	return objects, page.nextMarker(), nil
}

// getObjectEntry reads the entry stored at entryKey.
func (s *PebbleStore) getObjectEntry(entryKey []byte, bucket, key string) (*ObjectMetadata, error) {
	data, err := s.pebbleGet(entryKey)
	if err == pebble.ErrNotFound {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get object: %w", err)
	}
	var obj ObjectMetadata
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, fmt.Errorf("failed to unmarshal object: %w", err)
	}
	if obj.Bucket == "" {
		obj.Bucket = bucket
	}
	if obj.Key == "" {
		obj.Key = key
	}
	return &obj, nil
}
