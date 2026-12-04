package object

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putPlaintextObject writes an object directly to storage the way a key-less
// pre-envelope deployment did: raw bytes + sidecar without encryption fields,
// plus the Pebble metadata entry.
func putPlaintextObject(t *testing.T, om *objectManager, metaStore metadata.Store, bucket, key string, content []byte) {
	t.Helper()
	ctx := context.Background()
	md5sum := putPlaintextFile(t, om, bucket, key, content)
	require.NoError(t, metaStore.PutObject(ctx, &metadata.ObjectMetadata{
		Bucket:      bucket,
		Key:         key,
		Size:        int64(len(content)),
		ETag:        hex.EncodeToString(md5sum[:]),
		ContentType: "text/plain",
	}))
}

func TestEncryptExistingObject_ConvertsPlaintext(t *testing.T) {
	ctx := context.Background()
	om, backend, metaStore := setupManagerWithConfigKey(t)

	bucketName := "migrate-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	content := bytes.Repeat([]byte("plaintext object to migrate "), 5000) // ~140 KB, multiple chunks
	putPlaintextObject(t, om, metaStore, bucketName, "legacy.txt", content)

	converted, skipped, err := om.EncryptExistingObject(ctx, bucketName, "legacy.txt")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	assert.Equal(t, 0, skipped)

	// Sidecar now carries the envelope; disk bytes are ciphertext.
	meta, err := backend.GetMetadata(ctx, om.objectRef(bucketName, "legacy.txt"))
	require.NoError(t, err)
	assert.Equal(t, "true", meta["encrypted"])
	assert.NotEmpty(t, meta["wrapped-dek"])
	assert.Equal(t, fmt.Sprintf("%d", len(content)), meta["original-size"])

	raw, _, err := backend.Get(ctx, om.objectRef(bucketName, "legacy.txt"))
	require.NoError(t, err)
	rawBytes, _ := io.ReadAll(raw)
	raw.Close()
	assert.NotEqual(t, content, rawBytes)

	// And it reads back through the normal path.
	obj, reader, err := om.GetObject(ctx, bucketName, "legacy.txt")
	require.NoError(t, err)
	defer reader.Close()
	readBack, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, content, readBack)
	assert.Equal(t, int64(len(content)), obj.Size)
	assertNoStagingLeft(t, om)
}

// putPlaintextFile writes the file and the sidecar of a pre-envelope object,
// without its entry, and returns its MD5.
func putPlaintextFile(t *testing.T, om *objectManager, bucket, key string, content []byte) [md5.Size]byte {
	t.Helper()
	md5sum := md5.Sum(content)
	sidecar := map[string]string{
		"size":         fmt.Sprintf("%d", len(content)),
		"etag":         hex.EncodeToString(md5sum[:]),
		"content-type": "text/plain",
	}
	require.NoError(t, om.storage.Put(context.Background(), om.objectRef(bucket, key), bytes.NewReader(content), sidecar))
	return md5sum
}

// A file with its sidecar and no entry in the store, as a write that did not
// finish leaves one, is converted all the same.
func TestEncryptExistingObject_ConvertsAFileWithoutEntry(t *testing.T) {
	ctx := context.Background()
	om, backend, metaStore := setupManagerWithConfigKey(t)
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: "orphans", OwnerID: "u"}))
	putPlaintextFile(t, om, "orphans", "k", []byte("a file without its entry"))

	converted, _, err := om.EncryptExistingObject(ctx, "orphans", "k")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	meta, err := backend.GetMetadata(ctx, om.objectRef("orphans", "k"))
	require.NoError(t, err)
	assert.Equal(t, "true", meta["encrypted"])
	assertNoStagingLeft(t, om)
}

// An object is a folder by its name, as a write decides it: one stored before
// envelope encryption with the content type of a folder and a name without the
// trailing slash, as s3fs makes them, is converted like any other.
func TestEncryptExistingObject_ConvertsAnObjectTypedAsAFolder(t *testing.T) {
	ctx := context.Background()
	om, backend, metaStore := setupManagerWithConfigKey(t)
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: "typed", OwnerID: "u"}))
	content := []byte("bytes under a folder's content type")
	sum := md5.Sum(content)
	etag := hex.EncodeToString(sum[:])
	require.NoError(t, om.storage.Put(ctx, om.objectRef("typed", "dir"), bytes.NewReader(content), map[string]string{
		"size": fmt.Sprint(len(content)), "etag": etag, "content-type": "application/x-directory"}))
	require.NoError(t, metaStore.PutObject(ctx, &metadata.ObjectMetadata{Bucket: "typed", Key: "dir",
		Size: int64(len(content)), ETag: etag, ContentType: "application/x-directory"}))

	converted, _, err := om.EncryptExistingObject(ctx, "typed", "dir")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	meta, err := backend.GetMetadata(ctx, om.objectRef("typed", "dir"))
	require.NoError(t, err)
	assert.Equal(t, "true", meta["encrypted"])
}

// assertNoStagingLeft checks that a conversion left none of its staging files,
// nor its backup, in the storage root.
func assertNoStagingLeft(t *testing.T, om *objectManager) {
	t.Helper()
	entries, err := os.ReadDir(om.config.Root)
	require.NoError(t, err)
	for _, e := range entries {
		assert.False(t, strings.HasPrefix(e.Name(), "maxiofs-"), "left behind: %s", e.Name())
	}
}

func TestEncryptExistingObject_SkipsAlreadyEncrypted(t *testing.T) {
	ctx := context.Background()
	om, _, metaStore := setupManagerWithConfigKey(t)

	bucketName := "skip-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	// Normal PutObject → already envelope-encrypted.
	_, err := om.PutObject(ctx, bucketName, "new.txt", bytes.NewReader([]byte("already encrypted")), http.Header{})
	require.NoError(t, err)

	converted, skipped, err := om.EncryptExistingObject(ctx, bucketName, "new.txt")
	require.NoError(t, err)
	assert.Equal(t, 0, converted)
	assert.Equal(t, 1, skipped)

	// Idempotent: still reads fine.
	_, reader, err := om.GetObject(ctx, bucketName, "new.txt")
	require.NoError(t, err)
	defer reader.Close()
	readBack, _ := io.ReadAll(reader)
	assert.Equal(t, []byte("already encrypted"), readBack)
}

func TestEncryptExistingObject_SkipsFolderAndMissing(t *testing.T) {
	ctx := context.Background()
	om, _, metaStore := setupManagerWithConfigKey(t)

	bucketName := "marker-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	// Folder marker, written before envelope encryption: left as it is.
	folder := om.objectRef(bucketName, "folder/")
	require.NoError(t, om.storage.Put(ctx, folder, bytes.NewReader(nil),
		map[string]string{"size": "0", "content-type": "application/x-directory"}))
	converted, skipped, err := om.EncryptExistingObject(ctx, bucketName, "folder/")
	require.NoError(t, err)
	assert.Equal(t, 0, converted)
	assert.Equal(t, 1, skipped)
	meta, err := om.storage.GetMetadata(ctx, folder)
	require.NoError(t, err)
	assert.Empty(t, meta["encrypted"])

	// Missing object (no file on disk).
	converted, skipped, err = om.EncryptExistingObject(ctx, bucketName, "does-not-exist.txt")
	require.NoError(t, err)
	assert.Equal(t, 0, converted)
	assert.Equal(t, 1, skipped)
}

// The bytes of an encrypted object whose sidecar is lost are not the recorded
// object: the pass neither encrypts them again nor makes a sidecar up for them.
func TestEncryptExistingObject_LeavesBytesWithoutSidecar(t *testing.T) {
	om, store, cleanup := setupTestManagerWithStore(t)
	defer cleanup()
	ctx := context.Background()
	lockedBucket(t, store, "locked")
	held := http.Header{}
	held.Set("x-amz-object-lock-legal-hold", LegalHoldStatusOn)
	obj, err := om.PutObject(ctx, "locked", "k", bytes.NewReader(bytes.Repeat([]byte("data "), 1000)), held)
	require.NoError(t, err)
	dataPath := filepath.Join(om.config.Root, filepath.FromSlash(storage.RefPath(om.versionRef("locked", "k", obj.VersionID))))
	before, err := os.ReadFile(dataPath)
	require.NoError(t, err)
	require.NoError(t, os.Remove(dataPath+".metadata"))

	converted, _, err := om.EncryptExistingObject(ctx, "locked", "k")
	require.NoError(t, err)
	assert.Equal(t, 0, converted)
	after, err := os.ReadFile(dataPath)
	require.NoError(t, err)
	assert.Equal(t, before, after, "the bytes were rewritten")
	assert.NoFileExists(t, dataPath+".metadata")
}

// A plaintext object without its sidecar whose bytes are the recorded object
// is encrypted, and reads back after.
func TestEncryptExistingObject_ConvertsPlaintextWithoutSidecar(t *testing.T) {
	ctx := context.Background()
	om, _, metaStore := setupManagerWithConfigKey(t)
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: "legacy", OwnerID: "u"}))
	content := bytes.Repeat([]byte("plaintext without a sidecar "), 5000)
	putPlaintextObject(t, om, metaStore, "legacy", "old.txt", content)
	dataPath := filepath.Join(om.config.Root, filepath.FromSlash(storage.RefPath(om.objectRef("legacy", "old.txt"))))
	require.NoError(t, os.Remove(dataPath+".metadata"))

	converted, _, err := om.EncryptExistingObject(ctx, "legacy", "old.txt")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	_, reader, err := om.GetObject(ctx, "legacy", "old.txt")
	require.NoError(t, err)
	defer reader.Close()
	readBack, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, content, readBack)
}

func TestEncryptExistingObject_MultipartETagPreserved(t *testing.T) {
	ctx := context.Background()
	om, backend, metaStore := setupManagerWithConfigKey(t)

	bucketName := "mpetag-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	// Plaintext multipart object: sidecar etag has the "<md5>-<N>" format,
	// which is NOT the MD5 of the content.
	content := []byte("assembled multipart content")
	mpETag := "0123456789abcdef0123456789abcdef-3"
	sidecar := map[string]string{
		"size":         fmt.Sprintf("%d", len(content)),
		"etag":         mpETag,
		"content-type": "application/octet-stream",
	}
	require.NoError(t, backend.Put(ctx, om.objectRef(bucketName, "multi.bin"), bytes.NewReader(content), sidecar))
	// filesystem.Put overwrites etag with the content MD5 — force the
	// multipart-format value back the way completeMultipartUpload does.
	stored, err := backend.GetMetadata(ctx, om.objectRef(bucketName, "multi.bin"))
	require.NoError(t, err)
	stored["etag"] = mpETag
	require.NoError(t, backend.SetMetadata(ctx, om.objectRef(bucketName, "multi.bin"), stored))

	converted, _, err := om.EncryptExistingObject(ctx, bucketName, "multi.bin")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)

	meta, err := backend.GetMetadata(ctx, om.objectRef(bucketName, "multi.bin"))
	require.NoError(t, err)
	assert.Equal(t, mpETag, meta["original-etag"], "multipart ETag format must be preserved")

	_, reader, err := om.GetObject(ctx, bucketName, "multi.bin")
	require.NoError(t, err)
	defer reader.Close()
	readBack, _ := io.ReadAll(reader)
	assert.Equal(t, content, readBack)
}

// TestEncryptExistingObject_RewrapsAfterRotation: after a KEK rotation the
// worker must re-wrap the DEK to the new version WITHOUT rewriting the data.
func TestEncryptExistingObject_RewrapsAfterRotation(t *testing.T) {
	ctx := context.Background()

	// DB-backed KEK store so rotation works.
	kekStore := newKEKStore(t)
	om, _ := newNodeManager(t, kekStore)
	metaStore := om.metadataStore

	bucketName := "rewrap-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	content := bytes.Repeat([]byte("rotate and re-wrap payload "), 4000)
	_, err := om.PutObject(ctx, bucketName, "doc.bin", bytes.NewReader(content), http.Header{})
	require.NoError(t, err)

	objectPath := om.objectRef(bucketName, "doc.bin")
	metaBefore, err := om.storage.GetMetadata(ctx, objectPath)
	require.NoError(t, err)
	require.Equal(t, "1", metaBefore["kek-version"])

	rawBefore, _, err := om.storage.Get(ctx, objectPath)
	require.NoError(t, err)
	bytesBefore, _ := io.ReadAll(rawBefore)
	rawBefore.Close()

	// Rotate → v2 current.
	newVersion, err := kekStore.Rotate(false)
	require.NoError(t, err)
	require.Equal(t, 2, newVersion)

	// Worker pass on the object: must count as converted (re-wrapped).
	converted, skipped, err := om.EncryptExistingObject(ctx, bucketName, "doc.bin")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	assert.Equal(t, 0, skipped)

	// Sidecar now references v2 with a different wrapped DEK…
	metaAfter, err := om.storage.GetMetadata(ctx, objectPath)
	require.NoError(t, err)
	assert.Equal(t, "2", metaAfter["kek-version"])
	assert.NotEqual(t, metaBefore["wrapped-dek"], metaAfter["wrapped-dek"])

	// …but the DATA was never rewritten (byte-identical ciphertext).
	rawAfter, _, err := om.storage.Get(ctx, objectPath)
	require.NoError(t, err)
	bytesAfter, _ := io.ReadAll(rawAfter)
	rawAfter.Close()
	assert.Equal(t, bytesBefore, bytesAfter, "re-wrap must not touch object data")

	// And it decrypts through the normal read path.
	_, reader, err := om.GetObject(ctx, bucketName, "doc.bin")
	require.NoError(t, err)
	readBack, _ := io.ReadAll(reader)
	reader.Close()
	assert.Equal(t, content, readBack)

	// Second pass: nothing to do.
	converted, skipped, err = om.EncryptExistingObject(ctx, bucketName, "doc.bin")
	require.NoError(t, err)
	assert.Equal(t, 0, converted)
	assert.Equal(t, 1, skipped)
}

// TestEncryptExistingObject_ConvertsLegacyDirectEncrypted: legacy objects
// (encrypted directly with KEK v1, no DEK) are converted to a current-KEK
// envelope — decrypt with v1, re-encrypt with a fresh DEK.
func TestEncryptExistingObject_ConvertsLegacyDirectEncrypted(t *testing.T) {
	ctx := context.Background()

	kekStore := newKEKStore(t)
	om, _ := newNodeManager(t, kekStore)
	metaStore := om.metadataStore

	bucketName := "legacy-migrate-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: bucketName, OwnerID: "u"}))

	// Write a legacy direct-encrypted object: ciphertext with KEK v1, no DEK.
	content := bytes.Repeat([]byte("legacy direct encrypted payload "), 3000)
	v1Key, _ := kekStore.KEKByVersion(1)
	var ciphertext bytes.Buffer
	_, err := om.encryptor.EncryptStream(bytes.NewReader(content), &ciphertext, v1Key)
	require.NoError(t, err)

	md5sum := md5.Sum(content)
	legacyMeta := map[string]string{
		"original-size":                          fmt.Sprintf("%d", len(content)),
		"original-etag":                          hex.EncodeToString(md5sum[:]),
		"encrypted":                              "true",
		"x-amz-server-side-encryption":           "AES256",
		"x-amz-server-side-encryption-algorithm": "AES-256-GCM-STREAM",
		"content-type":                           "application/octet-stream",
	}
	objectPath := om.objectRef(bucketName, "legacy.bin")
	require.NoError(t, om.storage.Put(ctx, objectPath, &ciphertext, legacyMeta))
	require.NoError(t, metaStore.PutObject(ctx, &metadata.ObjectMetadata{
		Bucket: bucketName, Key: "legacy.bin",
		Size: int64(len(content)), ETag: hex.EncodeToString(md5sum[:]),
	}))

	// Rotate so current != 1 — the conversion must land on the CURRENT version.
	_, err = kekStore.Rotate(false)
	require.NoError(t, err)

	converted, _, err := om.EncryptExistingObject(ctx, bucketName, "legacy.bin")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)

	// Now a proper envelope under the current KEK, preserving original-etag.
	meta, err := om.storage.GetMetadata(ctx, objectPath)
	require.NoError(t, err)
	assert.NotEmpty(t, meta["wrapped-dek"], "legacy object must become envelope")
	assert.Equal(t, "2", meta["kek-version"])
	assert.Equal(t, hex.EncodeToString(md5sum[:]), meta["original-etag"])

	// Content intact through the read path.
	_, reader, err := om.GetObject(ctx, bucketName, "legacy.bin")
	require.NoError(t, err)
	readBack, _ := io.ReadAll(reader)
	reader.Close()
	assert.Equal(t, content, readBack)
	assertNoStagingLeft(t, om)
}

func TestEncryptExistingObject_ConvertsAllVersions(t *testing.T) {
	ctx := context.Background()
	om, backend, metaStore := setupManagerWithConfigKey(t)

	bucketName := "versioned-migrate-bucket"
	require.NoError(t, metaStore.CreateBucket(ctx, &metadata.BucketMetadata{
		Name: bucketName, OwnerID: "u",
		Versioning: &metadata.VersioningMetadata{Status: "Enabled"},
	}))

	// Two plaintext versions written directly (pre-envelope deployment).
	for i, body := range [][]byte{[]byte("version one plaintext"), []byte("version two plaintext")} {
		versionID := fmt.Sprintf("100000000000000000%d.abcdef1%d", i, i)
		path := om.versionRef(bucketName, "doc.txt", versionID)
		md5sum := md5.Sum(body)
		sidecar := map[string]string{
			"size": fmt.Sprintf("%d", len(body)), "etag": hex.EncodeToString(md5sum[:]), "content-type": "text/plain",
		}
		require.NoError(t, backend.Put(ctx, path, bytes.NewReader(body), sidecar))

		metaObj := &metadata.ObjectMetadata{
			Bucket: bucketName, Key: "doc.txt", VersionID: versionID,
			Size: int64(len(body)), ETag: hex.EncodeToString(md5sum[:]), ContentType: "text/plain",
		}
		version := &metadata.ObjectVersion{
			VersionID: versionID, IsLatest: i == 1, Key: "doc.txt",
			Size: int64(len(body)), ETag: hex.EncodeToString(md5sum[:]),
		}
		require.NoError(t, metaStore.PutObjectVersion(ctx, metaObj, version))
	}

	converted, _, err := om.EncryptExistingObject(ctx, bucketName, "doc.txt")
	require.NoError(t, err)
	assert.Equal(t, 2, converted, "both stored versions must be converted")

	// Latest version reads back decrypted.
	_, reader, err := om.GetObject(ctx, bucketName, "doc.txt")
	require.NoError(t, err)
	readBack, _ := io.ReadAll(reader)
	reader.Close()
	assert.Equal(t, []byte("version two plaintext"), readBack)

	// Specific older version too.
	_, reader, err = om.GetObject(ctx, bucketName, "doc.txt", "1000000000000000000.abcdef10")
	require.NoError(t, err)
	readBack, _ = io.ReadAll(reader)
	reader.Close()
	assert.Equal(t, []byte("version one plaintext"), readBack)
}

// A KEK rotation re-wraps the key of each shard this node holds; the shard
// still reads back.
func TestEncryptExistingObject_RewrapsShards(t *testing.T) {
	ctx := context.Background()
	kekStore := newKEKStore(t)
	om, _ := newNodeManager(t, kekStore)
	om.SetLocalNode(func() string { return "self" })
	require.NoError(t, om.metadataStore.CreateBucket(ctx, &metadata.BucketMetadata{Name: "b", OwnerID: "u"}))
	entry := &metadata.ObjectMetadata{Bucket: "b", Key: "k", Size: 40, ETag: "e1", LastModified: time.Now().Truncate(time.Second),
		Locations: []string{"a", "self", "c"}, LocationsGen: 1, ECData: 2, ECParity: 1, ECBlock: 16}
	info := ShardOf(fromMetadataObject(entry), 1, 1)
	data := bytes.Repeat([]byte{'s'}, int(info.Layout.ShardSize(40)))
	require.NoError(t, om.PutShard(ctx, info, bytes.NewReader(data)))
	require.NoError(t, om.PutReplicaMetadata(ctx, entry))
	ref := om.shardRef(info)
	before, err := om.storage.GetMetadata(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, "1", before["kek-version"])

	_, err = kekStore.Rotate(false)
	require.NoError(t, err)
	converted, _, err := om.EncryptExistingObject(ctx, "b", "k")
	require.NoError(t, err)
	assert.Equal(t, 1, converted)
	after, err := om.storage.GetMetadata(ctx, ref)
	require.NoError(t, err)
	assert.Equal(t, "2", after["kek-version"])
	assert.Equal(t, "1", after[storage.MetadataShardField], "the shard keeps its index")
	r, err := om.OpenShard(ctx, info, 0)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	r.Close()
	require.NoError(t, err)
	assert.Equal(t, data, got)
}
