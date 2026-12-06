package object

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/rollback"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/maxiofs/maxiofs/pkg/encryption"
	"github.com/sirupsen/logrus"
)

// EncryptExistingObject converts a plaintext object, and its stored versions,
// to envelope encryption. It skips objects already encrypted, folder markers
// and delete markers, and returns how many files it converted and skipped.
func (om *objectManager) EncryptExistingObject(ctx context.Context, bucket, key string) (converted, skipped int, err error) {
	// Folder markers carry no data and are stored unencrypted. A folder is a
	// key with the trailing slash, as a write decides it.
	if strings.HasSuffix(key, "/") {
		return 0, 1, nil
	}

	// Collect every physical path this key owns: the current object plus all
	// stored versions (each version is its own file + sidecar).
	refs := make(map[storage.ObjectRef]struct{})

	metaObj, metaErr := om.metadataStore.GetObject(ctx, bucket, key)
	if metaErr == nil && metaObj != nil && !isMetadataDeleteMarker(metaObj) {
		if metaObj.VersionID != "" {
			refs[om.versionRef(bucket, key, metaObj.VersionID)] = struct{}{}
		} else {
			refs[om.objectRef(bucket, key)] = struct{}{}
		}
	} else if metaErr != nil {
		// No metadata entry — fall back to the plain path (sidecar-only objects).
		refs[om.objectRef(bucket, key)] = struct{}{}
	}

	if versions, vErr := om.metadataStore.GetObjectVersions(ctx, bucket, key); vErr == nil {
		for _, v := range versions {
			if v.VersionID == "" {
				continue
			}
			refs[om.versionRef(bucket, key, v.VersionID)] = struct{}{}
		}
	}

	// The shards this node holds of those writes are files of their own.
	for _, ref := range slices.Collect(maps.Keys(refs)) {
		indexes, err := om.storage.Shards(ctx, ref)
		if err != nil {
			return converted, skipped, err
		}
		for _, i := range indexes {
			refs[ref.ShardOf(i)] = struct{}{}
		}
	}

	for ref := range refs {
		didConvert, cErr := om.convertPathToEnvelope(ctx, bucket, key, ref)
		if cErr != nil {
			return converted, skipped, cErr
		}
		if didConvert {
			converted++
		} else {
			skipped++
		}
	}
	// Objects stored before their sidecars kept the Object Lock state get it.
	if err := om.syncLockSidecars(ctx, bucket, key, refs); err != nil {
		return converted, skipped, err
	}
	return converted, skipped, nil
}

// convertPathToEnvelope converts one stored file to envelope encryption.
// Returns (false, nil) when there is nothing to do (missing file, already
// encrypted, directory marker, bytes without a sidecar that are not the
// recorded object).
func (om *objectManager) convertPathToEnvelope(ctx context.Context, bucket, key string, ref storage.ObjectRef) (bool, error) {
	if !om.needsMigration(ctx, ref) {
		return false, nil
	}

	// Serialise against concurrent writers to the same key for the whole
	// conversion (stage → rewrite → verify).
	defer om.lockKey(bucket, key)()

	// Re-check under the lock — a client PUT may have replaced the object
	// (new writes are always current-KEK envelope).
	meta, err := om.storage.GetMetadata(ctx, ref)
	if err != nil {
		return false, nil
	}
	switch om.migrationActionFor(meta) {
	case migrationSkip:
		return false, nil
	case migrationRewrap:
		// Envelope wrapped with an old KEK version: only the wrapped DEK
		// changes — object data is never touched.
		return om.rewrapPathDEK(ctx, bucket, key, ref, meta)
	}
	committed, err := om.metadataStore.GetObject(ctx, bucket, key, ref.VersionID)
	if err != nil && !errors.Is(err, metadata.ErrObjectNotFound) && !errors.Is(err, metadata.ErrVersionNotFound) {
		return false, err
	}
	if !servedAsRecorded(committed, meta) {
		return false, nil
	}
	// migrationEncrypt: plaintext or legacy direct-encrypted → full envelope
	// rewrite.
	return om.reencryptPath(ctx, ref, meta, committed)
}

// needsMigration is the check made without the lock: a file with a sidecar
// that the migration has something to do with.
func (om *objectManager) needsMigration(ctx context.Context, ref storage.ObjectRef) bool {
	exists, err := om.storage.Exists(ctx, ref)
	if err != nil || !exists {
		return false
	}
	meta, err := om.storage.GetMetadata(ctx, ref)
	if err != nil {
		return false
	}
	return om.migrationActionFor(meta) != migrationSkip
}

// servedAsRecorded reports whether a file is the object a read serves. Bytes
// without a sidecar are rewritten only when they are the recorded object;
// others, such as an encrypted object whose sidecar is lost, are left to the
// integrity scan.
func servedAsRecorded(committed *metadata.ObjectMetadata, meta map[string]string) bool {
	if meta[storage.MetadataGeneratedKey] != "true" {
		return true
	}
	var recorded *Object
	if committed != nil {
		recorded = fromMetadataObject(committed)
	}
	return confirmStorageIdentity(recorded, meta).Servable
}

// reencryptPath rewrites the file at ref, of sidecar meta, envelope encrypted.
// Until the rewrite is verified the bytes it had are kept, and put back when it
// fails; the manifest beside them puts them back after a crash.
func (om *objectManager) reencryptPath(ctx context.Context, ref storage.ObjectRef, meta map[string]string, committed *metadata.ObjectMetadata) (converted bool, resultErr error) {
	reader, _, err := om.storage.Get(ctx, ref)
	if err == storage.ErrObjectNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to open object for encryption: %w", err)
	}
	c := &conversion{om: om, ctx: ctx, ref: ref, meta: meta}
	defer c.removeStaging()
	if err := c.stage(reader); err != nil {
		return false, err
	}
	manifestPath := c.backupPath + rollback.ManifestSuffix
	if err := writeObjectBackupManifest(manifestPath, ref, meta, committedObject(committed)); err != nil {
		os.Remove(manifestPath)
		return false, err
	}
	c.manifestPath = manifestPath

	verified := false
	defer func() {
		if !verified {
			resultErr = errors.Join(resultErr, c.putBack())
		}
	}()
	if err := om.storeEncryptedObject(ctx, ref, c.plainPath, c.sidecar(), c.size, c.etag()); err != nil {
		return false, fmt.Errorf("failed to rewrite object encrypted: %w", err)
	}
	if err := om.verifyConvertedObject(ctx, ref, c.md5); err != nil {
		return false, fmt.Errorf("verification failed: %w", err)
	}
	verified = true
	return true, nil
}

// conversion is the rewrite of one file envelope encrypted: its content staged
// in plaintext, and the bytes it had, kept until the rewrite is verified.
type conversion struct {
	om           *objectManager
	ctx          context.Context
	ref          storage.ObjectRef
	meta         map[string]string
	plainPath    string // the content, in plaintext
	backupPath   string // the bytes the file had: the plaintext, or a legacy ciphertext
	manifestPath string
	size         int64
	md5          string // of the plaintext
	keep         bool   // putting the backup back failed: it stays
}

// stage writes the content of the file, read from reader, in plaintext to a
// staging file. The plaintext is the backup, or the ciphertext of a legacy
// encrypted file is.
func (c *conversion) stage(reader io.ReadCloser) error {
	defer reader.Close()
	legacy := c.meta["encrypted"] == "true"
	prefix := rollback.ObjectPrefix
	if legacy {
		prefix = "maxiofs-encmigrate-"
	}
	plain, err := os.CreateTemp(c.om.config.Root, prefix+"*")
	if err != nil {
		return fmt.Errorf("failed to create staging file: %w", err)
	}
	c.plainPath, c.backupPath = plain.Name(), plain.Name()
	hasher := md5.New()
	content := io.MultiWriter(plain, hasher)
	if legacy {
		err = c.decryptLegacy(reader, &countingWriter{w: content, n: &c.size})
	} else if c.size, err = io.Copy(content, reader); err != nil {
		err = fmt.Errorf("failed to stage plaintext: %w", err)
	}
	if err = errors.Join(err, plain.Sync(), plain.Close()); err != nil {
		return err
	}
	c.md5 = hex.EncodeToString(hasher.Sum(nil))
	return nil
}

// decryptLegacy decrypts a legacy encrypted file into plain, and keeps its
// ciphertext, as it is read, as the backup.
func (c *conversion) decryptLegacy(reader io.Reader, plain io.Writer) error {
	raw, err := os.CreateTemp(c.om.config.Root, rollback.ObjectPrefix+"*")
	if err != nil {
		return fmt.Errorf("failed to create raw staging file: %w", err)
	}
	c.backupPath = raw.Name()
	key, err := c.om.decryptionKeyFor(c.meta)
	if err != nil {
		raw.Close()
		return fmt.Errorf("failed to resolve legacy decryption key: %w", err)
	}
	err = c.om.encryptor.DecryptStream(io.TeeReader(reader, raw), plain, key, decryptMetaFor(c.meta))
	if err = errors.Join(err, raw.Sync(), raw.Close()); err != nil {
		return fmt.Errorf("failed to decrypt legacy object for conversion: %w", err)
	}
	return nil
}

// sidecar is the sidecar of the rewrite: the file's own entries, content type
// and user metadata among them, without the mark of one derived from bytes.
func (c *conversion) sidecar() map[string]string {
	s := make(map[string]string, len(c.meta))
	maps.Copy(s, c.meta)
	delete(s, storage.MetadataGeneratedKey)
	return s
}

// etag is the ETag the object keeps: the plaintext ETag stored, which may be a
// multipart "<md5>-<N>" and which legacy sidecars keep in original-etag.
func (c *conversion) etag() string {
	return cmp.Or(c.meta["original-etag"], c.meta["etag"], c.md5)
}

// putBack puts back the bytes the file had, with its sidecar. Where that fails
// the backup stays, and the error names it.
func (c *conversion) putBack() error {
	backup, err := os.Open(c.backupPath)
	if err == nil {
		err = c.om.storage.Put(context.WithoutCancel(c.ctx), c.ref, backup, c.meta)
		backup.Close()
	}
	if err != nil {
		c.keep = true
		return fmt.Errorf("restore failed; backup retained at %s: %w", c.backupPath, err)
	}
	return nil
}

// removeStaging removes the staging files, and the backup with its manifest
// unless they stay.
func (c *conversion) removeStaging() {
	paths := []string{c.plainPath, c.backupPath, c.manifestPath}
	if c.keep {
		if c.plainPath == c.backupPath {
			return
		}
		paths = paths[:1]
	}
	for _, p := range paths {
		if p != "" {
			os.Remove(p)
		}
	}
}

// migrationAction classifies what the worker must do with a stored file.
type migrationAction int

const (
	migrationSkip    migrationAction = iota // already current-KEK envelope
	migrationEncrypt                        // plaintext or legacy direct-encrypted → full envelope rewrite
	migrationRewrap                         // envelope with an old KEK version → re-wrap DEK only
)

// migrationActionFor inspects a sidecar and returns the required action.
func (om *objectManager) migrationActionFor(meta map[string]string) migrationAction {
	// A customer key wraps the DEK: neither the server nor the KEK can.
	if customerSidecar(meta) {
		return migrationSkip
	}
	if meta["encrypted"] != "true" {
		return migrationEncrypt // plaintext
	}
	if meta["wrapped-dek"] == "" {
		return migrationEncrypt // legacy direct-encrypted (no DEK)
	}
	version, err := strconv.Atoi(meta["kek-version"])
	if err != nil {
		return migrationSkip // corrupt marker — leave for the integrity tooling
	}
	_, current := om.kekProvider.CurrentKEK()
	if version == current {
		return migrationSkip
	}
	return migrationRewrap
}

// rewrapPathDEK re-wraps an envelope object's DEK with the current KEK.
func (om *objectManager) rewrapPathDEK(ctx context.Context, bucket, key string, ref storage.ObjectRef, meta map[string]string) (bool, error) {
	dek, err := om.decryptionKeyFor(meta)
	if err != nil {
		return false, fmt.Errorf("failed to unwrap DEK with old KEK: %w", err)
	}

	kekKey, kekVersion := om.kekProvider.CurrentKEK()
	wrapped, err := om.encryptor.Encrypt(dek, kekKey)
	if err != nil {
		return false, fmt.Errorf("failed to re-wrap DEK: %w", err)
	}

	metaCopy := make(map[string]string, len(meta))
	for k, v := range meta {
		metaCopy[k] = v
	}
	metaCopy["wrapped-dek"] = hex.EncodeToString(wrapped.Data)
	metaCopy["wrapped-dek-iv"] = hex.EncodeToString(wrapped.IV)
	metaCopy["kek-version"] = strconv.Itoa(kekVersion)

	if err := om.storage.SetMetadata(ctx, ref, metaCopy); err != nil {
		return false, fmt.Errorf("failed to update sidecar with re-wrapped DEK: %w", err)
	}

	// Verify: re-read the sidecar and unwrap with the current KEK — the DEK
	// must be byte-identical (the data was never touched).
	verifyMeta, err := om.storage.GetMetadata(ctx, ref)
	if err != nil {
		return false, fmt.Errorf("re-wrap verification read failed: %w", err)
	}
	verifyDEK, err := om.decryptionKeyFor(verifyMeta)
	if err != nil {
		return false, fmt.Errorf("re-wrap verification unwrap failed: %w", err)
	}
	if !bytes.Equal(dek, verifyDEK) {
		return false, fmt.Errorf("re-wrap verification failed: DEK mismatch after sidecar update")
	}

	logrus.WithFields(logrus.Fields{"bucket": bucket, "key": key, "kek_version": kekVersion}).
		Debug("Encryption migration: DEK re-wrapped to current KEK")
	return true, nil
}

// countingWriter counts bytes written through it.
type countingWriter struct {
	w io.Writer
	n *int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	*c.n += int64(n)
	return n, err
}

// decryptMetaFor builds the stream-decryption metadata from a sidecar (same
// algorithm routing as GetObject: unmarked objects are legacy AES-CTR).
func decryptMetaFor(storageMetadata map[string]string) *encryption.EncryptionMetadata {
	alg := storageMetadata["x-amz-server-side-encryption-algorithm"]
	if alg == "" {
		alg = "AES-256-CTR"
	}
	return &encryption.EncryptionMetadata{Algorithm: alg}
}

// verifyConvertedObject decrypts the object at path and compares the
// plaintext MD5 with the expected value.
func (om *objectManager) verifyConvertedObject(ctx context.Context, ref storage.ObjectRef, expectedMD5 string) error {
	reader, meta, err := om.storage.Get(ctx, ref)
	if err != nil {
		return fmt.Errorf("readback failed: %w", err)
	}
	defer reader.Close()

	if meta["encrypted"] != "true" {
		return fmt.Errorf("object is not marked encrypted after rewrite")
	}
	decryptKey, err := om.decryptionKeyFor(meta)
	if err != nil {
		return fmt.Errorf("failed to resolve decryption key: %w", err)
	}

	hasher := md5.New()
	if err := om.encryptor.DecryptStream(reader, hasher, decryptKey, decryptMetaFor(meta)); err != nil {
		return fmt.Errorf("decryption failed: %w", err)
	}
	got := hex.EncodeToString(hasher.Sum(nil))
	if got != expectedMD5 {
		return fmt.Errorf("plaintext MD5 mismatch after conversion: expected %s got %s", expectedMD5, got)
	}
	return nil
}
