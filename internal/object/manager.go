package object

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/kek"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/rollback"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/maxiofs/maxiofs/pkg/encryption"
	"github.com/sirupsen/logrus"
)

type Manager interface {
	GetObject(ctx context.Context, bucket, key string, versionID ...string) (*Object, io.ReadCloser, error)
	PutObject(ctx context.Context, bucket, key string, data io.Reader, headers http.Header) (*Object, error)
	DeleteObject(ctx context.Context, bucket, key string, bypassGovernance bool, versionID ...string) (deleteMarkerVersionID string, err error)
	// CheckWriteConditions decides a write's If-Match and If-None-Match
	// against the object of key, as the write decides them under its lock.
	CheckWriteConditions(ctx context.Context, bucket, key string, headers http.Header) error
	ListObjects(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int) (*ListObjectsResult, error)
	SearchObjects(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int, filter *metadata.ObjectFilter) (*ListObjectsResult, error)

	GetObjectMetadata(ctx context.Context, bucket, key string, versionID ...string) (*Object, error)
	UpdateObjectMetadata(ctx context.Context, bucket, key string, metadata map[string]string) error

	GetObjectRetention(ctx context.Context, bucket, key string, versionID ...string) (*RetentionConfig, error)
	SetObjectRetention(ctx context.Context, bucket, key string, config *RetentionConfig, versionID ...string) error
	GetObjectLegalHold(ctx context.Context, bucket, key string, versionID ...string) (*LegalHoldConfig, error)
	SetObjectLegalHold(ctx context.Context, bucket, key string, config *LegalHoldConfig, versionID ...string) error

	SetRestoreStatus(ctx context.Context, bucket, key string, status string, expiresAt *time.Time, versionID ...string) error

	GetObjectVersions(ctx context.Context, bucket, key string) ([]ObjectVersion, error)
	DeleteObjectVersion(ctx context.Context, bucket, key, versionID string) error

	GetObjectTagging(ctx context.Context, bucket, key string, versionID ...string) (*TagSet, error)
	SetObjectTagging(ctx context.Context, bucket, key string, tags *TagSet, versionID ...string) error
	DeleteObjectTagging(ctx context.Context, bucket, key string, versionID ...string) error

	GetObjectACL(ctx context.Context, bucket, key string, versionID ...string) (*ACL, error)
	SetObjectACL(ctx context.Context, bucket, key string, acl *ACL, versionID ...string) error

	CreateMultipartUpload(ctx context.Context, bucket, key string, headers http.Header) (*MultipartUpload, error)
	UploadPart(ctx context.Context, uploadID string, partNumber int, data io.Reader) (*Part, error)
	ListParts(ctx context.Context, uploadID string) ([]Part, error)
	CompleteMultipartUpload(ctx context.Context, uploadID string, parts []Part) (*Object, error)
	AbortMultipartUpload(ctx context.Context, uploadID string) error
	ListMultipartUploads(ctx context.Context, bucket string) ([]MultipartUpload, error)

	VerifyObjectIntegrity(ctx context.Context, bucket, key string) (*IntegrityResult, error)
	VerifyBucketIntegrity(ctx context.Context, bucket, prefix, marker string, maxKeys int) (*BucketIntegrityReport, error)

	HasActiveComplianceRetention(ctx context.Context, bucket string) (bool, error)

	IsReady() bool
}

type Object struct {
	Key                string            `json:"key"`
	Bucket             string            `json:"bucket"`
	Size               int64             `json:"size"`
	LastModified       time.Time         `json:"last_modified"`
	ETag               string            `json:"etag"`
	ContentType        string            `json:"content_type"`
	ContentDisposition string            `json:"content_disposition,omitempty"`
	ContentEncoding    string            `json:"content_encoding,omitempty"`
	CacheControl       string            `json:"cache_control,omitempty"`
	ContentLanguage    string            `json:"content_language,omitempty"`
	Expires            string            `json:"expires,omitempty"`
	Metadata           map[string]string `json:"metadata"`
	StorageClass       string            `json:"storage_class"`
	ChecksumAlgorithm  string            `json:"checksum_algorithm,omitempty"`
	ChecksumValue      string            `json:"checksum_value,omitempty"`
	ChecksumType       string            `json:"checksum_type,omitempty"`
	// PartChecksums are the raw checksums of its parts, one after another; internal.
	PartChecksums []byte `json:"-"`
	VersionID     string `json:"version_id,omitempty"`
	IsLatest      bool   `json:"is_latest,omitempty"`
	// WrittenAt orders two writes of one second between nodes (unix
	// nanoseconds); internal.
	WrittenAt int64 `json:"-"`
	// Parts are the parts it was written in, in order, as runs of parts of
	// one size; empty for an object written whole or before; internal.
	Parts []metadata.PartRun `json:"-"`
	// Locations are the cluster nodes that hold the data; internal.
	Locations []string `json:"-"`
	// LocationsGen numbers the change that set Locations; internal.
	LocationsGen int64 `json:"-"`
	// ECData, ECParity and ECBlock cut the data in shards when ECData is
	// above 0: Locations[i] holds shard i; internal.
	ECData   int `json:"-"`
	ECParity int `json:"-"`
	ECBlock  int `json:"-"`

	Retention *RetentionConfig `json:"retention,omitempty"`
	LegalHold *LegalHoldConfig `json:"legal_hold,omitempty"`

	Tags *TagSet `json:"tags,omitempty"`

	ACL *ACL `json:"acl,omitempty"`

	RestoreStatus    string     `json:"restore_status,omitempty"`     // "ongoing" | "restored"
	RestoreExpiresAt *time.Time `json:"restore_expires_at,omitempty"` // when the restored copy expires

	SSEAlgorithm string `json:"sse_algorithm,omitempty"` // "AES256" when server-side encrypted

	// CustomerDEK and CustomerDEKIV: for an object encrypted with a customer
	// key (SSE-C), its DEK wrapped with that key and the nonce of the wrap,
	// in hex; internal.
	CustomerDEK   string `json:"-"`
	CustomerDEKIV string `json:"-"`
}

// completionFuture tracks an in-progress CompleteMultipartUpload so concurrent requests
// for the same uploadID wait for the first one instead of racing.
type completionFuture struct {
	done chan struct{}
	obj  *Object
	err  error
	// versioned is closed once versionID is named.
	versioned chan struct{}
	versionID string
}

type objectManager struct {
	recorder      MetricsRecorder
	storage       storage.Backend
	config        config.StorageConfig
	metadataStore metadata.Store
	encryptor     encryption.Encryptor
	kekProvider   kek.Provider
	bucketManager interface {
		IncrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
		DecrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
		AdjustBucketSize(ctx context.Context, tenantID, name string, sizeDelta int64) error
	}
	authManager interface {
		IncrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
		DecrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
		CheckTenantStorageQuota(ctx context.Context, tenantID string, additionalBytes int64) error
	}

	uploadsMu sync.Mutex
	uploads   map[string]*multipartLock

	completionMu   sync.Mutex
	completions    map[string]*completionFuture
	quotaMu        sync.Mutex
	pendingQuotas  map[string][]*quotaHold // by bucket, oldest first
	pendingTenants map[string][]*quotaHold // by tenant, oldest first
	inFlight       inFlightUploads

	// localNode is the cluster node this manager runs on ("" outside one).
	localNode func() string

	dataDir  string
	diskUsed func(path string) (float64, error) // diskUsedPercent unless set
}

// lockKey locks the shard associated with bucket+key and returns the unlock function.
// Use as: defer om.lockKey(bucket, key)()
func (om *objectManager) lockKey(bucket, key string) func() {
	return storage.LockObject(om.config.Root, bucket, key)
}

type Option func(*objectManager)

// WithKEKProvider supplies the KEK provider used for envelope encryption
// (normally the DB-backed kek.Store bootstrapped in server startup).
func WithKEKProvider(p kek.Provider) Option {
	return func(om *objectManager) { om.kekProvider = p }
}

func NewManager(storage storage.Backend, metadataStore metadata.Store, config config.StorageConfig, opts ...Option) Manager {
	om := &objectManager{
		storage:       storage,
		config:        config,
		metadataStore: metadataStore,
		encryptor:     encryption.NewAESGCMEncryptor(encryption.DefaultEncryptionConfig()),
		bucketManager: nil, // Will be set later via SetBucketManager
		completions:   make(map[string]*completionFuture),
	}

	for _, opt := range opts {
		opt(om)
	}

	if om.kekProvider == nil {
		if config.EncryptionKey != "" {
			if len(config.EncryptionKey) != 64 {
				logrus.Fatalf("Invalid encryption_key length: got %d characters, expected 64 (32 bytes in hex). "+
					"Generate a secure key with: openssl rand -hex 32", len(config.EncryptionKey))
			}
			keyBytes, err := hex.DecodeString(config.EncryptionKey)
			if err != nil {
				logrus.WithError(err).Fatal("Invalid encryption_key format: must be 64 hex characters. " +
					"Generate a secure key with: openssl rand -hex 32")
			}
			provider, err := kek.EphemeralFromKey(keyBytes)
			if err != nil {
				logrus.WithError(err).Fatal("Failed to initialize KEK from encryption_key")
			}
			om.kekProvider = provider
		} else {
			provider, err := kek.Ephemeral()
			if err != nil {
				logrus.WithError(err).Fatal("Failed to generate ephemeral KEK")
			}
			om.kekProvider = provider
			logrus.Warn("⚠️  Using an ephemeral in-memory encryption key (no KEK provider wired). " +
				"Objects written now will NOT be decryptable after restart.")
		}
	}

	return om
}

// SetBucketManager sets the bucket manager for metrics updates
func (om *objectManager) SetBucketManager(bm interface {
	IncrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
	DecrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error
	AdjustBucketSize(ctx context.Context, tenantID, name string, sizeDelta int64) error
}) {
	om.bucketManager = bm
}

// SetAuthManager sets the auth manager for tenant quota updates
func (om *objectManager) SetAuthManager(am interface {
	IncrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
	DecrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
	CheckTenantStorageQuota(ctx context.Context, tenantID string, additionalBytes int64) error
}) {
	om.authManager = am
}

// parseBucketPath extracts tenantID and bucketName from a bucket path
// Formats: "tenantID/bucketName" or "bucketName" (for global buckets)
func (om *objectManager) parseBucketPath(bucketPath string) (tenantID, bucketName string) {
	parts := strings.SplitN(bucketPath, "/", 2)
	if len(parts) == 2 {
		return parts[0], parts[1] // "tenant-123", "backups"
	}
	return "", parts[0] // "", "backups" (global bucket)
}

func isMetadataDeleteMarker(obj *metadata.ObjectMetadata) bool {
	return obj != nil && obj.Size == 0 && obj.ETag == ""
}

func isVersionDeleteMarker(ver *metadata.ObjectVersion) bool {
	return ver != nil && ver.Size == 0 && ver.ETag == ""
}

// generateVersionID generates a unique version ID for object versioning
// Format: timestamp (nanoseconds) + random hex (8 chars)
func generateVersionID() string {
	timestamp := time.Now().UnixNano()
	randomBytes := make([]byte, 4)
	if _, err := rand.Read(randomBytes); err != nil {
		// Fallback to timestamp-only version ID if crypto/rand fails
		return fmt.Sprintf("%d", timestamp)
	}
	randomHex := hex.EncodeToString(randomBytes)
	return fmt.Sprintf("%d.%s", timestamp, randomHex)
}

type replicatedVersionIDKey struct{}

type versionNoticeKey struct{}

// WithVersionNotice has a multipart completion made with ctx tell notice its
// version as soon as it names it, before the object is assembled.
func WithVersionNotice(ctx context.Context, notice func(versionID string)) context.Context {
	return context.WithValue(ctx, versionNoticeKey{}, notice)
}

func noticeVersion(ctx context.Context, versionID string) {
	if notice, ok := ctx.Value(versionNoticeKey{}).(func(string)); ok {
		notice(versionID)
	}
}

// bypassGovernanceKey marks a retention change made bypassing GOVERNANCE.
type bypassGovernanceKey struct{}

// WithBypassGovernance returns a context whose retention changes may shorten
// or remove a GOVERNANCE retention in force.
func WithBypassGovernance(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassGovernanceKey{}, true)
}

// BypassesGovernance reports whether ctx bypasses GOVERNANCE.
func BypassesGovernance(ctx context.Context) bool {
	v, _ := ctx.Value(bypassGovernanceKey{}).(bool)
	return v
}

// bypassQuotaEnforcementKey is a context key that skips quota limit checks in PutObject.
// HA replica writes set this to avoid double-enforcement: the primary already validated
// the quota; replicas must update their local quota counter but must not reject the write.
type bypassQuotaEnforcementKey struct{}

// WithBypassQuotaEnforcement returns a context that skips CheckTenantStorageQuota inside
// PutObject while still updating the local quota counter via IncrementTenantStorage.
func WithBypassQuotaEnforcement(ctx context.Context) context.Context {
	return context.WithValue(ctx, bypassQuotaEnforcementKey{}, true)
}

func isBypassQuotaEnforcement(ctx context.Context) bool {
	v, _ := ctx.Value(bypassQuotaEnforcementKey{}).(bool)
	return v
}

// WithReplicatedVersionID pins the next versioned write/delete marker to an
// existing version ID received through trusted internal replication paths.
func WithReplicatedVersionID(ctx context.Context, versionID string) context.Context {
	return context.WithValue(ctx, replicatedVersionIDKey{}, versionID)
}

func replicatedVersionIDFromContext(ctx context.Context) (string, bool) {
	versionID, ok := ctx.Value(replicatedVersionIDKey{}).(string)
	if !ok || versionID == "" {
		return "", false
	}
	return versionID, true
}

func validateReplicatedVersionID(versionID string) error {
	if versionID == "" ||
		strings.Contains(versionID, "/") ||
		strings.Contains(versionID, "\\") ||
		strings.Contains(versionID, "..") {
		return ErrInvalidPath
	}
	return nil
}

type writeRollbackKey struct{}

// WithWriteRollback marks the delete of a specific version as undoing the
// write that created it, which the client was never told succeeded. The
// retention and legal hold that write set do not block the delete. Only a
// delete of a specific version honours it.
func WithWriteRollback(ctx context.Context) context.Context {
	return context.WithValue(ctx, writeRollbackKey{}, true)
}

func isWriteRollback(ctx context.Context) bool {
	v, _ := ctx.Value(writeRollbackKey{}).(bool)
	return v
}

type listedWriteKey struct{}

type listedWrite struct{ sec, writtenAt int64 }

// WithDeleteOfWrite limits a delete to the write given: it fails with
// ErrPreconditionFailed when the key holds a later one.
func WithDeleteOfWrite(ctx context.Context, lastModified time.Time, writtenAt int64) context.Context {
	return context.WithValue(ctx, listedWriteKey{}, listedWrite{lastModified.Unix(), writtenAt})
}

// writtenSince is the error of a delete limited to a write earlier than held.
func writtenSince(ctx context.Context, held *metadata.ObjectMetadata) error {
	w, limited := ctx.Value(listedWriteKey{}).(listedWrite)
	if limited && held != nil && CompareWrites(held.LastModified.Unix(), held.WrittenAt, w.sec, w.writtenAt) > 0 {
		return ErrPreconditionFailed
	}
	return nil
}

type deleteIfMatchKey struct{}

// WithDeleteIfMatch limits a delete to while the current object of its key has
// one of the ETags of ifMatch, decided under the key's lock; "" is no limit.
func WithDeleteIfMatch(ctx context.Context, ifMatch string) context.Context {
	return context.WithValue(ctx, deleteIfMatchKey{}, ifMatch)
}

// deleteConditionHolds is the error of a delete whose If-Match does not hold.
func (om *objectManager) deleteConditionHolds(ctx context.Context, bucket, key string) error {
	ifMatch, _ := ctx.Value(deleteIfMatchKey{}).(string)
	if ifMatch == "" {
		return nil
	}
	current, err := om.metadataStore.GetObject(ctx, bucket, key)
	if errors.Is(err, metadata.ErrObjectNotFound) {
		return ErrNothingToMatch
	}
	if err != nil {
		return err
	}
	if isMetadataDeleteMarker(current) || !etagMatches(ifMatch, current.ETag) {
		return ErrPreconditionFailed
	}
	return nil
}

type replicatedLastModifiedKey struct{}

// WithReplicatedLastModified pins the next write's LastModified to the
// primary's, received through internal replication. Otherwise each replica
// stamps its receive time, and anti-entropy re-sends identical objects forever.
func WithReplicatedLastModified(ctx context.Context, lastModified time.Time) context.Context {
	return context.WithValue(ctx, replicatedLastModifiedKey{}, lastModified)
}

type locationsKey struct{}

// WithLocations records, on the entry a write creates, the cluster nodes that
// hold or are to hold its data.
func WithLocations(ctx context.Context, nodeIDs []string) context.Context {
	return context.WithValue(ctx, locationsKey{}, nodeIDs)
}

func locationsFromContext(ctx context.Context) []string {
	ids, _ := ctx.Value(locationsKey{}).([]string)
	return ids
}

type locationsGenKey struct{}

// WithLocationsGen records, on the entry a copy creates, the number of the
// change that set its locations.
func WithLocationsGen(ctx context.Context, gen int64) context.Context {
	return context.WithValue(ctx, locationsGenKey{}, gen)
}

func locationsGenFromContext(ctx context.Context) int64 {
	gen, _ := ctx.Value(locationsGenKey{}).(int64)
	return gen
}

// DataElsewhereError: the object exists and its data is held by other nodes
// (Locations), not by this one.
type DataElsewhereError struct {
	Object    *Object
	Locations []string
}

func (e *DataElsewhereError) Error() string {
	return "the object's data is held by other nodes"
}

type replicatedWrittenAtKey struct{}

// WithReplicatedWrittenAt marks a replica write with the time (unix
// nanoseconds) the node that took it wrote it.
func WithReplicatedWrittenAt(ctx context.Context, writtenAt int64) context.Context {
	return context.WithValue(ctx, replicatedWrittenAtKey{}, writtenAt)
}

// writtenAt is when this write is made: now, or for a replica the time the
// node that took it wrote it, when it sent one.
func writtenAt(ctx context.Context, now time.Time) int64 {
	if w, ok := ctx.Value(replicatedWrittenAtKey{}).(int64); ok && w > 0 {
		return w
	}
	if _, replica := replicatedLastModifiedFromContext(ctx); replica {
		return 0
	}
	return now.UnixNano()
}

func replicatedLastModifiedFromContext(ctx context.Context) (time.Time, bool) {
	t, ok := ctx.Value(replicatedLastModifiedKey{}).(time.Time)
	if !ok || t.IsZero() || t.Unix() <= 0 {
		return time.Time{}, false
	}
	return t, true
}

// MetricsRecorder counts the object operations the manager completes and the
// retention and legal hold changes it makes.
type MetricsRecorder interface {
	RecordObjectOperation(operation, bucket string, objectSize int64, duration time.Duration)
	RecordObjectLockOperation(operation, bucket string, success bool)
}

// SetMetricsRecorder sets where object operations are counted. Set before use.
func (om *objectManager) SetMetricsRecorder(r MetricsRecorder) {
	om.recorder = r
}

// metricsBucket is the bucket a bucket path names, without its tenant: bucket
// names are unique across tenants.
func metricsBucket(bucketPath string) string {
	if i := strings.LastIndex(bucketPath, "/"); i >= 0 {
		return bucketPath[i+1:]
	}
	return bucketPath
}

// recordObject counts a completed object operation; size is -1 when the
// operation has none.
func (om *objectManager) recordObject(operation, bucketPath string, size int64, start time.Time) {
	if om.recorder != nil {
		om.recorder.RecordObjectOperation(operation, metricsBucket(bucketPath), size, time.Since(start))
	}
}

func (om *objectManager) GetObject(ctx context.Context, bucket, key string, versionID ...string) (*Object, io.ReadCloser, error) {
	start := time.Now()
	obj, body, err := om.getObject(ctx, bucket, key, versionID...)
	if err == nil && obj != nil {
		om.recordObject("GetObject", bucket, obj.Size, start)
	}
	return obj, body, err
}

func (om *objectManager) PutObject(ctx context.Context, bucket, key string, data io.Reader, headers http.Header) (*Object, error) {
	start := time.Now()
	obj, err := om.putObject(ctx, bucket, key, data, headers)
	if err == nil && obj != nil {
		om.recordObject("PutObject", bucket, obj.Size, start)
	}
	return obj, err
}

func (om *objectManager) DeleteObject(ctx context.Context, bucket, key string, bypassGovernance bool, versionID ...string) (string, error) {
	start := time.Now()
	marker, err := om.deleteObject(ctx, bucket, key, bypassGovernance, versionID...)
	if err == nil {
		om.recordObject("DeleteObject", bucket, -1, start)
	}
	return marker, err
}

func (om *objectManager) CompleteMultipartUpload(ctx context.Context, uploadID string, parts []Part) (*Object, error) {
	start := time.Now()
	obj, err := om.completeMultipartUpload(ctx, uploadID, parts)
	if err == nil && obj != nil {
		om.recordObject("CompleteMultipartUpload", obj.Bucket, obj.Size, start)
	}
	return obj, err
}

func (om *objectManager) SetObjectRetention(ctx context.Context, bucket, key string, config *RetentionConfig, versionID ...string) error {
	err := om.setObjectRetention(ctx, bucket, key, config, versionID...)
	om.recordLock("PutObjectRetention", bucket, err)
	return err
}

func (om *objectManager) SetObjectLegalHold(ctx context.Context, bucket, key string, config *LegalHoldConfig, versionID ...string) error {
	err := om.setObjectLegalHold(ctx, bucket, key, config, versionID...)
	om.recordLock("PutObjectLegalHold", bucket, err)
	return err
}

// recordLock counts a retention or legal hold change. A failed one names no
// bucket: it may name one that does not exist.
func (om *objectManager) recordLock(operation, bucketPath string, err error) {
	if om.recorder == nil {
		return
	}
	bucket := metricsBucket(bucketPath)
	if err != nil {
		bucket = ""
	}
	om.recorder.RecordObjectLockOperation(operation, bucket, err == nil)
}

// getObject retrieves an object (optionally a specific version)
func (om *objectManager) getObject(ctx context.Context, bucket, key string, versionID ...string) (*Object, io.ReadCloser, error) {
	if err := om.validateObjectName(key); err != nil {
		return nil, nil, err
	}
	defer om.lockKey(bucket, key)()

	entry, version, err := om.readEntry(ctx, bucket, key, versionID...)
	if err != nil {
		return nil, nil, err
	}
	if err := om.readableHere(ctx, entry); err != nil {
		return nil, nil, err
	}
	stored, storageMetadata, err := om.storage.Get(ctx, om.versionRef(bucket, key, version))
	if err != nil {
		return nil, nil, notHere(entry, err)
	}
	object, err := servedObject(bucket, key, entry, storageMetadata)
	if err != nil {
		stored.Close()
		return nil, nil, err
	}
	if storageMetadata["encrypted"] != "true" {
		return object, stored, nil
	}
	reader, err := om.decrypting(ctx, stored, storageMetadata)
	if err != nil {
		return nil, nil, err
	}
	return object, reader, nil
}

// readEntry is the entry a read of key serves, of the version asked for or of
// the latest, and the version whose file holds its data: "" for an object
// without one. A read without the store's entry is served from the sidecar.
func (om *objectManager) readEntry(ctx context.Context, bucket, key string, versionID ...string) (*metadata.ObjectMetadata, string, error) {
	if len(versionID) > 0 && versionID[0] != "" {
		entry, err := om.metadataStore.GetObject(ctx, bucket, key, versionID[0])
		if err == metadata.ErrObjectNotFound {
			return nil, "", ErrObjectNotFound
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to get object version metadata: %w", err)
		}
		return entry, versionID[0], nil
	}
	entry, err := om.metadataStore.GetObject(ctx, bucket, key)
	if err != nil && err != metadata.ErrObjectNotFound {
		logrus.WithError(err).Debug("Failed to load object metadata")
	}
	if entry == nil {
		return nil, "", nil
	}
	return entry, entry.VersionID, nil
}

// readableHere refuses a read this node cannot serve: of a delete marker, which
// has no data whatever file is left where it is; of an object encrypted with a
// customer key the request does not give; or of one whose data other nodes
// hold.
func (om *objectManager) readableHere(ctx context.Context, entry *metadata.ObjectMetadata) error {
	if entry == nil {
		return nil
	}
	if isMetadataDeleteMarker(entry) {
		return ErrObjectNotFound
	}
	if entry.CustomerDEK != "" {
		if _, err := unwrapCustomerDEK(entry.CustomerDEK, entry.CustomerDEKIV, readKeyFrom(ctx)); err != nil {
			return err
		}
	}
	if !om.holdsData(entry) {
		return &DataElsewhereError{Object: fromMetadataObject(entry), Locations: entry.Locations}
	}
	return nil
}

// notHere is the error of a read whose file storage could not open. A node
// that lost its copy still names the others.
func notHere(entry *metadata.ObjectMetadata, err error) error {
	if err != storage.ErrObjectNotFound {
		return fmt.Errorf("failed to get object: %w", err)
	}
	if entry != nil && len(entry.Locations) > 0 {
		return &DataElsewhereError{Object: fromMetadataObject(entry), Locations: entry.Locations}
	}
	return ErrObjectNotFound
}

// servedObject is the object a read serves from a file of sidecar meta: as its
// entry describes it, or as the sidecar does when it has none. Bytes that
// cannot be told to be the object are refused.
func servedObject(bucket, key string, entry *metadata.ObjectMetadata, meta map[string]string) (*Object, error) {
	var recorded *Object
	if entry != nil {
		recorded = fromMetadataObject(entry)
	}
	if verdict := confirmStorageIdentity(recorded, meta); !verdict.Servable {
		logrus.WithFields(logrus.Fields{
			"bucket": bucket,
			"key":    key,
			"reason": verdict.Reason,
		}).Error("Object has no metadata sidecar and its bytes cannot be identified; refusing to serve")
		return nil, fmt.Errorf(
			"%w: %q: its metadata sidecar is missing and %s", ErrObjectUnreadable, key, verdict.Reason)
	}
	object := recorded
	if object == nil {
		object = sidecarObject(bucket, key, meta)
	}
	// Backfill SSEAlgorithm for objects stored before it was tracked in metadata
	if meta["encrypted"] == "true" && object.SSEAlgorithm == "" && !object.CustomerEncrypted() {
		object.SSEAlgorithm = "AES256"
	}
	return object, nil
}

// sidecarObject is the object a sidecar describes, for a file the store has no
// entry of. An encrypted one keeps the size and ETag of its content apart.
func sidecarObject(bucket, key string, meta map[string]string) *Object {
	size, etag := meta["size"], meta["etag"]
	if meta["encrypted"] == "true" {
		size, etag = meta["original-size"], meta["original-etag"]
	}
	parsedSize, _ := strconv.ParseInt(size, 10, 64)
	lastModified, _ := strconv.ParseInt(meta["last_modified"], 10, 64)
	object := &Object{
		Key:          key,
		Bucket:       bucket,
		Size:         parsedSize,
		LastModified: time.Unix(lastModified, 0),
		ETag:         etag,
		ContentType:  meta["content-type"],
		StorageClass: StorageClassStandard,
	}
	object.takeStoredHeaders(meta)
	if customerSidecar(meta) {
		object.CustomerDEK, object.CustomerDEKIV = meta[sidecarCustomerDEK], meta[sidecarCustomerDEKIV]
	}
	return object
}

// decrypting reads the plaintext of a stored file from encryptedReader, which
// it closes; it stops when ctx ends.
func (om *objectManager) decrypting(ctx context.Context, encryptedReader io.ReadCloser, storageMetadata map[string]string) (io.ReadCloser, error) {
	decryptKey, keyErr := om.dataKeyFor(ctx, storageMetadata)
	if keyErr != nil {
		encryptedReader.Close()
		// A key that cannot be had here says nothing of the object's data; one
		// that does not unwrap, or a sidecar that does not parse, is damage.
		if errors.Is(keyErr, ErrCustomerKeyRequired) || errors.Is(keyErr, ErrCustomerKeyMismatch) || errors.Is(keyErr, ErrKeyUnavailable) {
			return nil, keyErr
		}
		return nil, fmt.Errorf("%w: failed to resolve decryption key: %w", ErrObjectUnreadable, keyErr)
	}

	sseAlgorithm := storageMetadata["x-amz-server-side-encryption-algorithm"]
	if sseAlgorithm == "" {
		sseAlgorithm = "AES-256-CTR" // assume legacy CTR for unmarked objects
	}
	return om.decryptingWith(ctx, encryptedReader, decryptKey, sseAlgorithm), nil
}

// decryptingWith reads the plaintext encryptedReader gives, encrypted with
// decryptKey by sseAlgorithm; it closes encryptedReader and stops when ctx
// ends.
func (om *objectManager) decryptingWith(ctx context.Context, encryptedReader io.ReadCloser, decryptKey []byte, sseAlgorithm string) io.ReadCloser {
	return decryptingWith(ctx, om.encryptor, encryptedReader, decryptKey, sseAlgorithm)
}

func decryptingWith(ctx context.Context, encryptor encryption.Encryptor, encryptedReader io.ReadCloser, decryptKey []byte, sseAlgorithm string) io.ReadCloser {
	pipeReader, pipeWriter := io.Pipe()
	encryptionMeta := &encryption.EncryptionMetadata{
		Algorithm: sseAlgorithm,
	}

	// Decrypt in a goroutine — monitor context to prevent goroutine leak
	go func() {
		defer encryptedReader.Close()

		// If the caller abandons the reader (e.g., client disconnects),
		// the context will be cancelled, unblocking pipeWriter.Write()
		done := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				pipeWriter.CloseWithError(ctx.Err())
			case <-done:
			}
		}()

		err := encryptor.DecryptStream(encryptedReader, pipeWriter, decryptKey, encryptionMeta)
		close(done)

		if err != nil {
			// Ignore "closed pipe" errors - these occur during range requests when client
			// closes connection after receiving requested bytes, which is expected behavior
			if err.Error() != "io: read/write on closed pipe" && !strings.Contains(err.Error(), "closed pipe") {
				logrus.WithError(err).Error("Failed to decrypt object data")
				pipeWriter.CloseWithError(fmt.Errorf("decryption failed: %w", err))
				return
			}
		}
		pipeWriter.Close()
	}()

	return pipeReader
}

// putObject stores an object
func (om *objectManager) putObject(ctx context.Context, bucket, key string, data io.Reader, headers http.Header) (*Object, error) {
	w, err := om.planPut(ctx, bucket, key, headers)
	if err != nil {
		return nil, err
	}
	tempFile, err := os.CreateTemp(om.config.Root, "maxiofs-upload-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp file: %w", err)
	}
	w.tempPath = tempFile.Name()
	defer os.Remove(w.tempPath)
	defer tempFile.Close()
	if err := w.receive(tempFile, data); err != nil {
		return nil, err
	}

	// The key is locked once the data is in, so a client still sending holds
	// up no other request on it or on a key that shares its lock.
	defer om.lockKey(bucket, key)()
	return w.commit()
}

// putWrite is one write of an object: what its request asks, the data it
// received, and what it found of the key once locked.
type putWrite struct {
	om                            *objectManager
	ctx                           context.Context
	bucket, key                   string
	headers                       http.Header
	storageMetadata, userMetadata map[string]string
	retention                     *RetentionConfig
	legalHold                     *LegalHoldConfig

	versioned bool
	pinned    bool // a version copied from another node, under its ID
	versionID string
	ref       storage.ObjectRef

	folder        bool
	customerKey   []byte
	sealed        uploadSeal
	tempPath      string
	size          int64
	etag          string // the MD5 of the content received
	storedETag    string // the MD5 of the bytes stored, the ETag with a customer key
	checksumAlgo  string
	checksumValue string

	existing     *metadata.ObjectMetadata
	locations    []string
	locationsGen int64
	storageClass string
}

// planPut decides where a write lands, and refuses it before its data is read
// when it can.
func (om *objectManager) planPut(ctx context.Context, bucket, key string, headers http.Header) (*putWrite, error) {
	if err := om.validateObjectName(key); err != nil {
		return nil, err
	}
	if err := om.checkDiskSpace(); err != nil {
		return nil, err
	}
	if isReplicaCopy(ctx) && writeKeyFrom(ctx) != nil {
		return nil, fmt.Errorf("a copy of an object encrypted with a customer key moves as stored")
	}

	w := &putWrite{om: om, ctx: ctx, bucket: bucket, key: key, headers: headers}
	w.storageMetadata, w.userMetadata = om.extractMetadataFromHeaders(headers)
	bucketMeta, err := om.loadBucketMetadata(ctx, bucket)
	if err != nil {
		return nil, err
	}
	w.versioned = versionedWrite(ctx, bucketMeta)
	if w.retention, w.legalHold, err = writeObjectLock(ctx, bucketMeta, headers); err != nil {
		return nil, err
	}
	setLockFields(w.storageMetadata, w.retention, w.legalHold)
	if err := w.placeVersion(); err != nil {
		return nil, err
	}
	// A refused conditional write reads no data.
	if err := w.checkConditions(); err != nil {
		return nil, err
	}
	return w, nil
}

// versionedWrite reports whether a write to the bucket of meta is a version; a
// copy is one when the version it copies is.
func versionedWrite(ctx context.Context, meta *metadata.BucketMetadata) bool {
	if isReplicaCopy(ctx) {
		_, ok := replicatedVersionIDFromContext(ctx)
		return ok
	}
	return meta.Versioning != nil && meta.Versioning.Status == "Enabled"
}

// placeVersion names the version the write is, and the file it lands in.
func (w *putWrite) placeVersion() error {
	if !w.versioned {
		w.ref = w.om.objectRef(w.bucket, w.key)
		return nil
	}
	replicated, pinned := replicatedVersionIDFromContext(w.ctx)
	if pinned {
		if err := validateReplicatedVersionID(replicated); err != nil {
			return err
		}
		w.versionID, w.pinned = replicated, true
	} else {
		w.versionID = generateVersionID()
	}
	w.ref = w.om.versionRef(w.bucket, w.key, w.versionID)
	return nil
}

// checkConditions decides the write's If-Match and If-None-Match. A copy's
// were decided where it was taken.
func (w *putWrite) checkConditions() error {
	if isReplicaCopy(w.ctx) {
		return nil
	}
	return w.om.checkWriteConditions(w.ctx, w.bucket, w.key, w.headers)
}

// receive spools the data into tempFile and checks the digests given of it.
// The content reaches the file encrypted with the key it is stored with; its
// MD5 and checksum are taken of what is received on the way.
func (w *putWrite) receive(tempFile *os.File, data io.Reader) error {
	w.checksumAlgo = ChecksumAlgorithm(w.headers)
	checksumHasher := NewChecksumHasher(w.checksumAlgo)
	if w.checksumAlgo != "" && checksumHasher == nil {
		return fmt.Errorf("%w: %s", ErrUnknownChecksum, w.checksumAlgo)
	}
	w.folder = strings.HasSuffix(w.key, "/")
	w.customerKey = writeKeyFrom(w.ctx)
	var err error
	if w.sealed, err = w.om.sealFor(w.customerKey, w.folder); err != nil {
		return err
	}
	hasher := md5.New()
	contentHashes := []io.Writer{hasher}
	if checksumHasher != nil {
		contentHashes = append(contentHashes, checksumHasher)
	}
	storedHasher := md5.New()
	spooled := io.Writer(tempFile)
	if w.customerKey != nil {
		spooled = io.MultiWriter(tempFile, storedHasher)
	}
	if w.size, err = w.om.spool(spooled, io.TeeReader(data, io.MultiWriter(contentHashes...)), w.sealed.dek); err != nil {
		return fmt.Errorf("failed to write to temp file: %w", err)
	}
	tempFile.Close()
	w.storedETag = hex.EncodeToString(storedHasher.Sum(nil))
	return w.checkDigests(hasher.Sum(nil), checksumHasher)
}

// checkDigests checks the content received against the digests its request,
// or the node it is copied from, gave of it.
func (w *putWrite) checkDigests(md5Sum []byte, checksumHasher hash.Hash) error {
	w.etag = hex.EncodeToString(md5Sum)
	if err := checkReplicaDigest(w.ctx, w.etag); err != nil {
		return err
	}
	if err := checkContentMD5(w.headers, md5Sum); err != nil {
		return err
	}
	if checksumHasher != nil {
		sum := checksumHasher.Sum(nil)
		if err := checkChecksum(w.headers, w.checksumAlgo, sum); err != nil {
			return err
		}
		w.checksumValue = base64.StdEncoding.EncodeToString(sum)
	}
	logrus.WithFields(logrus.Fields{
		"bucket":       w.bucket,
		"key":          w.key,
		"originalSize": w.size,
		"originalETag": w.etag,
	}).Debug("Calculated metadata from streaming upload")
	return nil
}

// commit stores the write under its key's lock: the data, then the entry that
// makes it the object. Until the entry is in, the object it replaces is kept.
func (w *putWrite) commit() (_ *Object, resultErr error) {
	// A conditional write is decided under the key's lock: two writes cannot
	// both find the key as they need it.
	if err := w.checkConditions(); err != nil {
		return nil, err
	}
	existing, err := w.om.metadataStore.GetObject(w.ctx, w.bucket, w.key)
	if err != nil && !errors.Is(err, metadata.ErrObjectNotFound) {
		return nil, err
	}
	w.existing = existing
	if here, done, err := w.placeCopy(); done {
		return here, err
	}
	releaseQuota, err := w.om.reserveWriteQuota(w.ctx, w.bucket, w.size, w.existing, w.versioned)
	if err != nil {
		return nil, err
	}
	defer releaseQuota()
	previous, err := w.keepPrevious()
	if err != nil {
		return nil, err
	}
	defer previous.settle(&resultErr)
	object, landing, replacedNull, err := w.store()
	if err != nil {
		return nil, err
	}
	previous.committed = true
	releaseQuota()
	w.settleUsage(landing, replacedNull)
	return object, nil
}

// placeCopy decides where a copy from another node lands. done, with the
// object here, when it is older than the write here or no data of it is this
// node's to hold. A copy keeps the newest locations of its write, those it
// carries or those here, with the class they gave it.
func (w *putWrite) placeCopy() (*Object, bool, error) {
	w.locations, w.locationsGen = locationsFromContext(w.ctx), locationsGenFromContext(w.ctx)
	w.storageClass = storageClassOrDefault(w.storageMetadata["storage-class"])
	if !isReplicaCopy(w.ctx) {
		return nil, false, nil
	}
	if older := w.olderThanHere(); older != nil {
		return older, true, nil
	}
	lm, _ := replicatedLastModifiedFromContext(w.ctx)
	here, err := w.om.writeHere(w.ctx, w.bucket, w.key, w.versionID, w.existing,
		replicatedETag(w.ctx, w.etag), lm.Unix(), writtenAt(w.ctx, time.Now()))
	if err != nil {
		return nil, true, err
	}
	if !w.adoptNewerHere(here) || !w.om.holdsData(&metadata.ObjectMetadata{Locations: w.locations}) {
		if here != nil {
			return fromMetadataObject(here), true, nil
		}
		return &Object{Bucket: w.bucket, Key: w.key, VersionID: w.versionID}, true, nil
	}
	return nil, false, nil
}

// olderThanHere is the object here when a copy without versioning is older
// than the write here, which it does not replace.
func (w *putWrite) olderThanHere() *Object {
	if w.versioned {
		return nil
	}
	lm, ok := replicatedLastModifiedFromContext(w.ctx)
	if !ok || !laterWriteHere(w.existing, lm, writtenAt(w.ctx, time.Now())) {
		return nil
	}
	return fromMetadataObject(w.existing)
}

// adoptNewerHere takes the locations of the write here, of whole copies or of
// shards, when they are newer than the copy's. false when they leave this node
// no whole copy to store.
func (w *putWrite) adoptNewerHere(here *metadata.ObjectMetadata) bool {
	if here == nil || compareLocations(w.locationsGen, w.locations, here.LocationsGen, here.Locations) >= 0 {
		return true
	}
	if !w.om.holdsData(here) {
		return false
	}
	w.locations, w.locationsGen, w.storageClass = here.Locations, here.LocationsGen, here.StorageClass
	return true
}

// overwrite keeps the object a write without versioning lands on recoverable
// until the write's entry is committed.
type overwrite struct {
	restore   func() error
	cleanup   func()
	committed bool
}

// keepPrevious backs up the object the write lands on, when it replaces one
// on its path. The entry as it stands decides, at the next start, whether an
// interrupted overwrite has to be undone.
func (w *putWrite) keepPrevious() (*overwrite, error) {
	if w.versioned {
		return &overwrite{}, nil
	}
	exists, err := w.om.storage.Exists(w.ctx, w.ref)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing object before overwriting: %w", err)
	}
	if !exists {
		return &overwrite{}, nil
	}
	restore, cleanup, err := w.om.backupStorageObject(w.ctx, w.ref, w.existing)
	if err != nil {
		return nil, fmt.Errorf("failed to back up the existing object before overwriting it: %w", err)
	}
	return &overwrite{restore: restore, cleanup: cleanup}, nil
}

// settle puts the object back unless the write's entry was committed, adding
// to resultErr what that failed with, and drops the backup.
func (o *overwrite) settle(resultErr *error) {
	if !o.committed && o.restore != nil {
		*resultErr = errors.Join(*resultErr, o.restore())
	}
	if o.cleanup != nil {
		o.cleanup()
	}
}

// store stores the data and then the entry of the write, and returns the
// object it is, where a version copied under its ID landed, and the null
// version a write without versioning replaced while another was current.
func (w *putWrite) store() (*Object, versionLanding, *metadata.ObjectMetadata, error) {
	if err := w.storeData(); err != nil {
		return nil, versionLanding{}, nil, err
	}
	object, err := w.object()
	if err != nil {
		return nil, versionLanding{}, nil, err
	}
	metaObj := toMetadataObject(object)
	if w.versioned {
		landing, err := w.saveVersion(object, metaObj)
		return object, landing, nil, err
	}
	replacedNull := w.om.replacedNullVersion(w.ctx, w.bucket, w.key, w.versionID, w.existing)
	if err := w.om.metadataStore.PutObject(w.ctx, metaObj); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"bucket": w.bucket, "key": w.key}).
			Error("Failed to save object metadata — failing the write (data file kept on disk)")
		return nil, versionLanding{}, nil, fmt.Errorf("failed to save object metadata: %w", err)
	}
	// The shards held here of the write it replaces go; those of its own
	// write go when its placement lands.
	if !sameWrite(w.existing, metaObj) {
		w.om.dropStaleShards(w.ctx, metaObj, w.ref)
	}
	return object, versionLanding{}, replacedNull, nil
}

// storeData stores the data received in the write's file, sealed as it was
// received.
func (w *putWrite) storeData() error {
	switch {
	case w.customerKey != nil:
		// The content's MD5 and checksum are kept nowhere: the ETag is the
		// MD5 of the bytes stored, as in S3.
		if err := w.om.storeCustomerSealedObject(w.ctx, w.ref, w.tempPath, w.storageMetadata, w.size, w.sealed, w.storedETag); err != nil {
			return err
		}
		w.etag = w.storedETag
		w.checksumAlgo, w.checksumValue = "", ""
		return nil
	case w.folder:
		return w.om.storeUnencryptedObject(w.ctx, w.ref, w.tempPath, w.storageMetadata, w.size, w.etag)
	default:
		return w.om.storeSealedObject(w.ctx, w.ref, w.tempPath, w.storageMetadata, w.size, w.etag, w.sealed.envelope)
	}
}

// object is the object the write stored, as its entry describes it.
func (w *putWrite) object() (*Object, error) {
	stored, err := w.om.storage.GetMetadata(w.ctx, w.ref)
	if err != nil {
		return nil, fmt.Errorf("failed to get object metadata: %w", err)
	}
	lastModified, _ := strconv.ParseInt(stored["last_modified"], 10, 64)
	modTime := time.Unix(lastModified, 0)
	// Replica writes carry the primary's modification time — keep it so both
	// nodes report identical timestamps (LWW correctness, lifecycle parity).
	if replicatedLM, ok := replicatedLastModifiedFromContext(w.ctx); ok {
		modTime = replicatedLM
	}
	object := &Object{
		Key:               w.key,
		Bucket:            w.bucket,
		Size:              w.size,
		LastModified:      modTime,
		WrittenAt:         writtenAt(w.ctx, time.Now()),
		Locations:         w.locations,
		LocationsGen:      w.locationsGen,
		ETag:              w.etag,
		ContentType:       stored["content-type"],
		Metadata:          w.userMetadata,
		StorageClass:      w.storageClass,
		VersionID:         w.versionID,
		ChecksumAlgorithm: w.checksumAlgo,
		ChecksumValue:     w.checksumValue,
		Retention:         w.retention,
		LegalHold:         w.legalHold,
	}
	object.takeStoredHeaders(w.storageMetadata)
	switch {
	case w.customerKey != nil:
		object.CustomerDEK, object.CustomerDEKIV = w.sealed.customerDEK, w.sealed.customerDEKIV
	case !w.folder:
		object.SSEAlgorithm = "AES256"
	}
	applyReplicatedAttributes(w.ctx, object)
	return object, nil
}

// saveVersion commits the entry of a version. A copy from another node, pinned
// to its version, may arrive after a newer write or be one already here.
func (w *putWrite) saveVersion(object *Object, metaObj *metadata.ObjectMetadata) (versionLanding, error) {
	landing := versionLanding{latest: true}
	if w.pinned {
		var err error
		if landing, err = w.om.landReplicatedVersion(w.ctx, w.bucket, w.key, w.versionID, object.LastModified, object.WrittenAt, w.existing); err != nil {
			return landing, err
		}
	}
	version := &metadata.ObjectVersion{
		VersionID:    w.versionID,
		IsLatest:     landing.latest,
		Key:          w.key,
		Size:         w.size,
		ETag:         object.ETag,
		LastModified: object.LastModified,
		StorageClass: object.StorageClass,
	}
	if err := w.om.metadataStore.PutObjectVersion(w.ctx, metaObj, version); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{"bucket": w.bucket, "key": w.key}).
			Error("Failed to save object version metadata — failing the write (data file kept on disk)")
		return landing, fmt.Errorf("failed to save object metadata: %w", err)
	}
	return landing, nil
}

// settleUsage counts what the write added to its bucket and its tenant, and
// gives back the bytes of the null version it replaced.
func (w *putWrite) settleUsage(landing versionLanding, replacedNull *metadata.ObjectMetadata) {
	if w.pinned {
		w.om.updateUsageAfterReplicatedVersion(w.ctx, w.bucket, w.key, w.size, landing, w.existing)
		return
	}
	tenantID, bucketName := w.om.parseBucketPath(w.bucket)
	w.om.updateBucketMetricsAfterPut(w.ctx, tenantID, bucketName, w.bucket, w.key, w.size, w.versioned, w.existing)
	w.om.updateTenantQuotaAfterPut(w.ctx, tenantID, w.key, w.size, w.versioned, w.existing)
	w.om.freeReplacedNullVersion(w.ctx, w.bucket, replacedNull)
}

// DeleteObject deletes an object or creates a delete marker
// Returns deleteMarkerVersionID if a delete marker was created, empty string otherwise
// bypassGovernance allows admins to delete objects under GOVERNANCE retention
func (om *objectManager) deleteObject(ctx context.Context, bucket, key string, bypassGovernance bool, versionID ...string) (string, error) {
	if err := om.validateObjectName(key); err != nil {
		return "", err
	}
	bucketMeta, err := om.loadBucketMetadata(ctx, bucket)
	if err != nil {
		return "", err
	}
	if len(versionID) > 0 && versionID[0] != "" {
		// DELETE with versionId → Permanent deletion of specific version
		return "", om.deleteSpecificVersion(ctx, bucket, key, versionID[0], bypassGovernance)
	}
	status := ""
	if bucketMeta.Versioning != nil {
		status = bucketMeta.Versioning.Status
	}
	// A copy of a delete marker stays a delete marker in a bucket whose
	// versioning has been suspended since.
	_, markerCopy := replicatedVersionIDFromContext(ctx)
	if status != "Enabled" && status != "Suspended" && !markerCopy {
		// DELETE without versioning → Legacy behavior (permanent delete)
		return "", om.deletePermanently(ctx, bucket, key, bypassGovernance)
	}
	return om.markDeleted(ctx, bucket, key, bypassGovernance, status == "Suspended", markerCopy)
}

// markDeleted puts a delete marker on key: the null one in a bucket whose
// versioning is suspended, or for a copy of one, in place of the null version
// wherever it is; a copy does not replace a null version written after it.
func (om *objectManager) markDeleted(ctx context.Context, bucket, key string, bypassGovernance, suspended, markerCopy bool) (string, error) {
	if suspended {
		removed, err := om.removeCurrentWithoutVersion(ctx, bucket, key, bypassGovernance)
		if err != nil {
			return "", err
		}
		if removed {
			// Its If-Match was of the object removed.
			ctx = WithDeleteIfMatch(ctx, "")
		}
	}
	copiedID, _ := replicatedVersionIDFromContext(ctx)
	if (!suspended || markerCopy) && copiedID != metadata.NullVersionID {
		return om.createDeleteMarker(ctx, bucket, key, "")
	}
	if null, err := om.metadataStore.GetObject(ctx, bucket, key, metadata.NullVersionID); err == nil && !isMetadataDeleteMarker(null) {
		if markerNotAfter(ctx, null) {
			return metadata.NullVersionID, nil
		}
		if err := om.deleteSpecificVersion(ctx, bucket, key, metadata.NullVersionID, bypassGovernance); err == nil {
			ctx = WithDeleteIfMatch(ctx, "")
		} else if !errors.Is(err, ErrObjectNotFound) {
			return "", err
		}
	}
	return om.createDeleteMarker(ctx, bucket, key, metadata.NullVersionID)
}

// markerNotAfter reports a copy of a delete marker that was not made after held.
func markerNotAfter(ctx context.Context, held *metadata.ObjectMetadata) bool {
	markedAt, ok := replicatedLastModifiedFromContext(ctx)
	return ok && CompareWrites(markedAt.Unix(), writtenAt(ctx, markedAt), held.LastModified.Unix(), held.WrittenAt) <= 0
}

// removeCurrentWithoutVersion is the first half of a delete in a bucket whose
// versioning is suspended: the current object, when it has no version ID, has
// no version to be kept as and is removed; the delete marker that follows
// hides the versions kept from before. A copy of a delete marker removes it
// only when the marker is the newer of the two. removed says it was.
func (om *objectManager) removeCurrentWithoutVersion(ctx context.Context, bucket, key string, bypassGovernance bool) (removed bool, err error) {
	current, err := om.metadataStore.GetObject(ctx, bucket, key)
	if errors.Is(err, metadata.ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.VersionID != "" || isMetadataDeleteMarker(current) {
		return false, nil
	}
	if markerNotAfter(ctx, current) {
		return false, nil
	}
	err = om.deletePermanently(ctx, bucket, key, bypassGovernance)
	return err == nil, err
}

// createDeleteMarker creates a delete marker for a versioned object
func (om *objectManager) createDeleteMarker(ctx context.Context, bucket, key, versionID string) (string, error) {
	defer om.lockKey(bucket, key)()
	if err := om.deleteConditionHolds(ctx, bucket, key); err != nil {
		return "", err
	}
	existingLatest, _ := om.metadataStore.GetObject(ctx, bucket, key)
	if err := writtenSince(ctx, existingLatest); err != nil {
		return "", err
	}
	wasVisible := existingLatest != nil && !isMetadataDeleteMarker(existingLatest)

	// The marker's version ID: the one it is given, or a new one.
	deleteMarkerVersionID := versionID
	if deleteMarkerVersionID == "" {
		deleteMarkerVersionID = generateVersionID()
	}
	markedAt := time.Now()
	markerWrittenAt := writtenAt(ctx, markedAt)
	landing := versionLanding{latest: true}
	if replicatedVersionID, ok := replicatedVersionIDFromContext(ctx); ok {
		if err := validateReplicatedVersionID(replicatedVersionID); err != nil {
			return "", err
		}
		deleteMarkerVersionID = replicatedVersionID
		if lm, ok := replicatedLastModifiedFromContext(ctx); ok {
			markedAt = lm
		}
		var err error
		if landing, err = om.landReplicatedVersion(ctx, bucket, key, deleteMarkerVersionID, markedAt, markerWrittenAt, existingLatest); err != nil {
			return "", err
		}
		if landing.replaced != nil {
			return deleteMarkerVersionID, nil
		}
	}

	// Create delete marker version entry
	deleteMarker := &metadata.ObjectVersion{
		VersionID:    deleteMarkerVersionID,
		IsLatest:     landing.latest,
		Key:          key,
		Size:         0,
		ETag:         "",
		LastModified: markedAt,
		WrittenAt:    markerWrittenAt,
		StorageClass: StorageClassStandard,
	}

	// Create minimal object metadata for delete marker
	deleteMarkerObj := &metadata.ObjectMetadata{
		Bucket:       bucket,
		Key:          key,
		VersionID:    deleteMarkerVersionID,
		Size:         0,
		LastModified: markedAt,
		WrittenAt:    markerWrittenAt,
		ETag:         "",
		ContentType:  "",
		StorageClass: StorageClassStandard,
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}

	// Store delete marker version
	if err := om.metadataStore.PutObjectVersion(ctx, deleteMarkerObj, deleteMarker); err != nil {
		return "", fmt.Errorf("failed to create delete marker: %w", err)
	}

	if om.bucketManager != nil && wasVisible && landing.latest {
		tenantID, bucketName := om.parseBucketPath(bucket)
		if err := om.bucketManager.DecrementObjectCount(ctx, tenantID, bucketName, 0); err != nil {
			logrus.WithFields(logrus.Fields{
				"bucket": bucket,
				"key":    key,
			}).WithError(err).Warn("Failed to decrement object count after creating delete marker")
		}
	}

	logrus.WithFields(logrus.Fields{
		"bucket":    bucket,
		"key":       key,
		"versionID": deleteMarkerVersionID,
	}).Info("Created delete marker")

	return deleteMarkerVersionID, nil
}

// deleteSpecificVersion permanently deletes a specific version
func (om *objectManager) deleteSpecificVersion(ctx context.Context, bucket, key, versionID string, bypassGovernance bool) error {
	defer om.lockKey(bucket, key)()
	target, err := om.metadataStore.GetObject(ctx, bucket, key, versionID)
	if errors.Is(err, metadata.ErrObjectNotFound) || errors.Is(err, metadata.ErrVersionNotFound) {
		return ErrObjectNotFound
	}
	if err != nil {
		return fmt.Errorf("failed to get version metadata: %w", err)
	}

	if err := om.deleteConditionHolds(ctx, bucket, key); err != nil {
		return err
	}
	if err := writtenSince(ctx, target); err != nil {
		return err
	}
	if err := versionDeleteRefused(ctx, target, bypassGovernance, bucket, key, versionID); err != nil {
		return err
	}

	wasVisible, err := om.keyVisible(ctx, bucket, key)
	if err != nil {
		return err
	}
	if err := om.metadataStore.DeleteObjectVersion(ctx, bucket, key, versionID); err != nil {
		return fmt.Errorf("failed to delete version metadata: %w", err)
	}
	freed := om.removeVersionData(ctx, bucket, key, versionID, target)
	isVisible, err := om.keyVisible(ctx, bucket, key)
	if err != nil {
		logrus.WithError(err).Warn("Failed to read the key after deleting a version; the object count is left as it was")
		isVisible = wasVisible
	}
	om.settleDeletedVersion(ctx, bucket, freed, wasVisible, isVisible)

	logrus.WithFields(logrus.Fields{
		"bucket":    bucket,
		"key":       key,
		"versionID": versionID,
	}).Info("Permanently deleted version")

	return nil
}

// versionDeleteRefused is the error a lock in force on target gives its
// delete. The lock state of a write being undone was never acknowledged, and a
// delete marker protects nothing: they are always removed.
func versionDeleteRefused(ctx context.Context, target *metadata.ObjectMetadata, bypassGovernance bool, bucket, key, versionID string) error {
	if isWriteRollback(ctx) || isMetadataDeleteMarker(target) {
		return nil
	}
	bypassed, err := deleteRefusedByLock(fromMetadataObject(target), bypassGovernance)
	if bypassed {
		logrus.WithFields(logrus.Fields{
			"bucket":    bucket,
			"key":       key,
			"versionID": versionID,
		}).Info("Bypassing GOVERNANCE retention for versioned delete")
	}
	return err
}

// deleteRefusedByLock is the error a lock in force on obj gives its delete: a
// legal hold, a COMPLIANCE retention, or a GOVERNANCE one not bypassed. bypassed
// says a GOVERNANCE retention in force was.
func deleteRefusedByLock(obj *Object, bypassGovernance bool) (bypassed bool, err error) {
	if obj.LegalHold != nil && obj.LegalHold.Status == LegalHoldStatusOn {
		return false, ErrObjectUnderLegalHold
	}
	r := obj.Retention
	if r == nil || !time.Now().Before(r.RetainUntilDate) {
		return false, nil
	}
	switch {
	case r.Mode == RetentionModeCompliance:
		return false, NewComplianceRetentionError(r.RetainUntilDate)
	case r.Mode != RetentionModeGovernance:
		return false, nil
	case !bypassGovernance:
		return false, NewGovernanceRetentionError(r.RetainUntilDate)
	}
	return true, nil
}

// keyVisible reports whether a GET of key finds an object: its latest version
// is no delete marker. The store decides which version that is.
func (om *objectManager) keyVisible(ctx context.Context, bucket, key string) (bool, error) {
	current, err := om.metadataStore.GetObject(ctx, bucket, key)
	if errors.Is(err, metadata.ErrObjectNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read the current version: %w", err)
	}
	return !isMetadataDeleteMarker(current), nil
}

// removeVersionData deletes the data of a version the store no longer has, and
// returns the bytes that left the disk: none for a delete marker, and none for
// a file it could not delete, whose bytes stay counted until it is cleaned up.
func (om *objectManager) removeVersionData(ctx context.Context, bucket, key, versionID string, version *metadata.ObjectMetadata) int64 {
	if isMetadataDeleteMarker(version) {
		return 0
	}
	ref := om.versionRef(bucket, key, versionID)
	err := om.storage.Delete(ctx, ref)
	om.removeShards(ctx, ref)
	if err != nil && err != storage.ErrObjectNotFound {
		logrus.WithError(err).Error("Failed to delete physical versioned file; bucket size will not be decremented until the file is cleaned up")
		return 0
	}
	return version.Size
}

// settleDeletedVersion gives the bucket and its tenant back the bytes a deleted
// version freed, and counts the key out, or in, when deleting it hid the key or
// brought a version of it up.
func (om *objectManager) settleDeletedVersion(ctx context.Context, bucket string, freed int64, wasVisible, isVisible bool) {
	if om.bucketManager == nil {
		return
	}
	tenantID, bucketName := om.parseBucketPath(bucket)
	om.returnFreedBytes(ctx, tenantID, bucketName, freed)
	om.recountKey(ctx, tenantID, bucketName, wasVisible, isVisible)
}

// returnFreedBytes gives the bucket and its tenant back bytes that left the
// disk.
func (om *objectManager) returnFreedBytes(ctx context.Context, tenantID, bucketName string, freed int64) {
	if freed == 0 {
		return
	}
	if err := om.bucketManager.AdjustBucketSize(ctx, tenantID, bucketName, -freed); err != nil {
		logrus.WithError(err).Warn("Failed to return the freed bytes to the bucket size")
	}
	if om.authManager == nil || tenantID == "" {
		return
	}
	if err := om.authManager.DecrementTenantStorage(ctx, tenantID, freed); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"tenant": tenantID, "bucket": bucketName,
		}).Warn("Failed to return freed bytes to the tenant's storage quota")
	}
}

// recountKey counts a key out of its bucket's objects when it was seen and no
// longer is, and in when it is seen again.
func (om *objectManager) recountKey(ctx context.Context, tenantID, bucketName string, wasVisible, isVisible bool) {
	if wasVisible == isVisible {
		return
	}
	if wasVisible {
		if err := om.bucketManager.DecrementObjectCount(ctx, tenantID, bucketName, 0); err != nil {
			logrus.WithError(err).Warn("Failed to decrement object count after a version delete hid the key")
		}
		return
	}
	if err := om.bucketManager.IncrementObjectCount(ctx, tenantID, bucketName, 0); err != nil {
		logrus.WithError(err).Warn("Failed to increment object count after a version delete brought the key back")
	}
}

// deletePermanently permanently deletes an object (legacy behavior without versioning)
func (om *objectManager) deletePermanently(ctx context.Context, bucket, key string, bypassGovernance bool) error {
	defer om.lockKey(bucket, key)()
	if err := om.deleteConditionHolds(ctx, bucket, key); err != nil {
		return err
	}

	objectRef := om.objectRef(bucket, key)

	// Get metadata
	metaObj, err := om.metadataStore.GetObject(ctx, bucket, key)
	var objectSize int64

	if err != nil {
		if err == metadata.ErrObjectNotFound {
			// The object is gone, as an S3 delete answers; a file it left goes.
			om.removeOrphanFile(ctx, bucket, key, objectRef)
			return nil
		}
		return fmt.Errorf("failed to get object metadata: %w", err)
	}

	if err := writtenSince(ctx, metaObj); err != nil {
		return err
	}
	objMetadata := fromMetadataObject(metaObj)
	objectSize = objMetadata.Size

	// The caller validates the permission to bypass GOVERNANCE.
	bypassed, err := deleteRefusedByLock(objMetadata, bypassGovernance)
	if err != nil {
		return err
	}
	if bypassed {
		logrus.WithFields(logrus.Fields{
			"bucket": bucket,
			"key":    key,
		}).Info("Bypassing GOVERNANCE retention for delete")
	}

	// Step 1: Delete metadata
	if err := om.metadataStore.DeleteObject(ctx, bucket, key); err != nil {
		if err != metadata.ErrObjectNotFound {
			return fmt.Errorf("failed to delete metadata: %w", err)
		}
		logrus.WithFields(logrus.Fields{
			"bucket": bucket,
			"key":    key,
		}).Debug("Object was already deleted; skipping the metric adjustment")
		return nil
	}

	// Step 2: Delete physical file (best-effort; orphan cleanup handles failures)
	if err := om.storage.Delete(ctx, objectRef); err != nil {
		if err != storage.ErrObjectNotFound {
			logrus.WithFields(logrus.Fields{
				"bucket": bucket,
				"key":    key,
				"path":   objectRef,
			}).WithError(err).Warn("Failed to delete physical file after metadata removal; file is now an orphan")
		}
	}
	om.removeShards(ctx, objectRef)

	om.settleDeletedObject(ctx, bucket, key, objectSize)
	return nil
}

// removeOrphanFile removes the file, and the shards, of a key the store has no
// entry of.
func (om *objectManager) removeOrphanFile(ctx context.Context, bucket, key string, ref storage.ObjectRef) {
	logrus.WithFields(logrus.Fields{
		"bucket": bucket,
		"key":    key,
	}).Debug("Metadata not found, cleaning up orphaned physical file if exists")
	if err := om.storage.Delete(ctx, ref); err != nil && err != storage.ErrObjectNotFound {
		logrus.WithError(err).Warn("Failed to delete orphaned physical file")
	}
	om.removeShards(ctx, ref)
}

// settleDeletedObject counts a deleted object out of its bucket and gives its
// tenant its bytes back; best effort, a delete does not fail on it.
func (om *objectManager) settleDeletedObject(ctx context.Context, bucket, key string, objectSize int64) {
	tenantID, bucketName := om.parseBucketPath(bucket)
	if om.bucketManager == nil {
		logrus.Warn("BucketManager is nil, cannot update metrics")
	} else {
		fields := logrus.Fields{
			"bucket":     bucket,
			"tenantID":   tenantID,
			"bucketName": bucketName,
			"objectSize": objectSize,
		}
		logrus.WithFields(fields).WithField("key", key).Debug("Decrementing bucket metrics after delete")
		if err := om.bucketManager.DecrementObjectCount(ctx, tenantID, bucketName, objectSize); err != nil {
			logrus.WithFields(fields).WithError(err).Error("Failed to update bucket metrics after delete")
		} else {
			logrus.WithFields(fields).Debug("Successfully decremented bucket metrics")
		}
	}

	if om.authManager == nil || tenantID == "" {
		return
	}
	if err := om.authManager.DecrementTenantStorage(ctx, tenantID, objectSize); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"tenant_id":  tenantID,
			"objectSize": objectSize,
		}).Warn("Failed to decrement tenant storage quota")
	}
}

// ListObjects lists objects in a bucket
func (om *objectManager) ListObjects(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int) (*ListObjectsResult, error) {
	if maxKeys <= 0 {
		maxKeys = 1000 // Default max keys
	}

	// Check if bucket exists first
	tenantID, bucketName := om.parseBucketPath(bucket)
	exists, err := om.metadataStore.BucketExists(ctx, tenantID, bucketName)
	if err != nil {
		return nil, fmt.Errorf("failed to check bucket existence: %w", err)
	}
	if !exists {
		return nil, ErrBucketNotFound
	}

	// When delimiter is set, use the optimized store method that uses SeekGE
	// to skip entire common prefixes instead of scanning all objects.
	if delimiter != "" {
		return om.listObjectsDelimited(ctx, bucket, prefix, delimiter, marker, maxKeys)
	}

	var objects []Object
	nextMarker := ""
	rawMarker := marker
	isTruncated := false

	// Flat listing: metadata may contain entries that S3 must not expose
	// (implicit folder markers, delete markers, internal files). Those entries
	// must not consume MaxKeys, so page over raw metadata until the S3-visible
	// page is full or there is no later visible object.
	for {
		metadataObjects, rawNextMarker, err := om.metadataStore.ListObjects(ctx, bucket, prefix, rawMarker, maxKeys+1)
		if err != nil {
			return nil, fmt.Errorf("failed to list objects from metadata store: %w", err)
		}

		for _, metaObj := range metadataObjects {
			if hiddenFromListing(metaObj) {
				continue
			}
			if len(objects) >= maxKeys {
				isTruncated = true
				break
			}

			objects = append(objects, *fromMetadataObject(metaObj))
			nextMarker = metaObj.Key
		}

		if isTruncated {
			break
		}
		if rawNextMarker == "" {
			nextMarker = ""
			break
		}
		rawMarker = rawNextMarker
	}

	result := &ListObjectsResult{
		Objects:        objects,
		CommonPrefixes: nil,
		IsTruncated:    isTruncated,
		NextMarker:     nextMarker,
		MaxKeys:        maxKeys,
		Prefix:         prefix,
		Delimiter:      "",
		Marker:         marker,
	}

	return result, nil
}

func hiddenFromListing(metaObj *metadata.ObjectMetadata) bool {
	key := metaObj.Key
	if strings.HasPrefix(key, ".maxiofs-") || strings.Contains(key, "/.maxiofs-") {
		return true
	}
	return metaObj.Size == 0 && metaObj.ETag == ""
}

// listObjectsDelimited handles hierarchical listing with delimiter. It delegates
// to the store's ListObjectsDelimited which uses SeekGE to skip entire common
// prefixes, making it O(results) instead of O(total objects).
func (om *objectManager) listObjectsDelimited(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int) (*ListObjectsResult, error) {
	dlResult, err := om.metadataStore.ListObjectsDelimited(ctx, bucket, prefix, delimiter, marker, maxKeys)
	if err != nil {
		return nil, fmt.Errorf("failed to list objects with delimiter: %w", err)
	}

	var objects []Object
	for _, metaObj := range dlResult.Objects {
		if hiddenFromListing(metaObj) {
			continue
		}
		objects = append(objects, *fromMetadataObject(metaObj))
	}

	var commonPrefixes []CommonPrefix
	for _, cp := range dlResult.CommonPrefixes {
		commonPrefixes = append(commonPrefixes, CommonPrefix{Prefix: cp})
	}

	result := &ListObjectsResult{
		Objects:        objects,
		CommonPrefixes: commonPrefixes,
		IsTruncated:    dlResult.IsTruncated,
		NextMarker:     dlResult.NextMarker,
		MaxKeys:        maxKeys,
		Prefix:         prefix,
		Delimiter:      delimiter,
		Marker:         marker,
	}

	return result, nil
}

// SearchObjects searches objects with filters applied server-side
func (om *objectManager) SearchObjects(ctx context.Context, bucket, prefix, delimiter, marker string, maxKeys int, filter *metadata.ObjectFilter) (*ListObjectsResult, error) {
	if maxKeys <= 0 {
		maxKeys = 1000
	}

	// Check if bucket exists first
	tenantID, bucketName := om.parseBucketPath(bucket)
	exists, err := om.metadataStore.BucketExists(ctx, tenantID, bucketName)
	if err != nil {
		return nil, fmt.Errorf("failed to check bucket existence: %w", err)
	}
	if !exists {
		return nil, ErrBucketNotFound
	}

	// A delimiter collapses many keys into few prefixes, so the scan reads past
	// maxKeys to fill a page: ten times as many, 10000 at least.
	scanLimit := maxKeys
	if delimiter != "" {
		scanLimit = max(maxKeys*10, 10000)
	}
	found, more, err := om.metadataStore.SearchObjects(ctx, bucket, prefix, marker, scanLimit, filter)
	if err != nil {
		return nil, fmt.Errorf("failed to search objects: %w", err)
	}

	page := searchPageOf(found, prefix, delimiter, maxKeys, more)
	return &ListObjectsResult{
		Objects:        page.objects,
		CommonPrefixes: page.prefixes,
		IsTruncated:    page.next != "",
		NextMarker:     page.next,
		MaxKeys:        maxKeys,
		Prefix:         prefix,
		Delimiter:      delimiter,
		Marker:         marker,
	}, nil
}

// searchPage is one page of a search: objects, the common prefixes keys
// collapse into, and the marker the next page starts after, "" on the last.
type searchPage struct {
	objects  []Object
	prefixes []CommonPrefix
	next     string
}

// searchPageOf builds the page of the entries a search found, in key order: at
// most maxKeys objects and prefixes, each prefix once. more is the marker the
// store goes on after, "" when it found them all.
func searchPageOf(found []*metadata.ObjectMetadata, prefix, delimiter string, maxKeys int, more string) searchPage {
	var page searchPage
	taken := 0
	after, open := "", "" // the marker after the last entry taken, and its prefix
	for _, obj := range found {
		if hiddenFromListing(obj) {
			continue
		}
		cp := commonPrefixOf(obj.Key, prefix, delimiter)
		if cp != "" && cp == open {
			continue // keys of one prefix are found together
		}
		if taken == maxKeys {
			page.next = after
			return page
		}
		taken++
		open = cp
		if cp != "" {
			page.prefixes = append(page.prefixes, CommonPrefix{Prefix: cp})
			after = pastPrefix(cp)
			continue
		}
		page.objects = append(page.objects, *fromMetadataObject(obj))
		after = obj.Key
	}
	if open != "" && strings.HasPrefix(more, open) {
		more = pastPrefix(open)
	}
	page.next = more
	return page
}

// commonPrefixOf is the common prefix key collapses into after prefix, up to
// the delimiter that follows it; "" for a key without one.
func commonPrefixOf(key, prefix, delimiter string) string {
	if delimiter == "" {
		return ""
	}
	i := strings.Index(key[len(prefix):], delimiter)
	if i < 0 {
		return ""
	}
	return key[:len(prefix)+i+len(delimiter)]
}

// pastPrefix is the marker after every key under prefix: a search resumes
// strictly after its marker, and only a key holding U+10FFFF, a noncharacter,
// sorts after it under prefix.
func pastPrefix(prefix string) string {
	return prefix + string(utf8.MaxRune)
}

// GetObjectMetadata retrieves object metadata
func (om *objectManager) GetObjectMetadata(ctx context.Context, bucket, key string, versionID ...string) (*Object, error) {
	if err := om.validateObjectName(key); err != nil {
		return nil, err
	}
	if len(versionID) > 0 && versionID[0] != "" {
		return om.versionMetadata(ctx, bucket, key, versionID[0])
	}

	// Try to load metadata from store first — covers versioned objects where
	// the physical file is at the versioned path, not the plain path.
	metaObj, metaErr := om.metadataStore.GetObject(ctx, bucket, key)
	if metaErr != nil || metaObj == nil {
		return om.storedObjectInfo(ctx, bucket, key)
	}
	if len(metaObj.Locations) > 0 && !isMetadataDeleteMarker(metaObj) {
		// The entry of a cluster object answers for it: its data may be on
		// other nodes.
		return fromMetadataObject(metaObj), nil
	}
	// Verify the physical file exists at the correct path (versioned or plain)
	checkRef := om.objectRef(bucket, key)
	if metaObj.VersionID != "" {
		checkRef = om.versionRef(bucket, key, metaObj.VersionID)
	}
	if err := om.requireStored(ctx, checkRef); err != nil {
		return nil, err
	}
	return fromMetadataObject(metaObj), nil
}

// versionMetadata describes version versionID of key.
func (om *objectManager) versionMetadata(ctx context.Context, bucket, key, versionID string) (*Object, error) {
	metaObj, err := om.metadataStore.GetObject(ctx, bucket, key, versionID)
	if errors.Is(err, metadata.ErrObjectNotFound) || errors.Is(err, metadata.ErrVersionNotFound) {
		return nil, ErrObjectNotFound
	}
	if err != nil {
		return nil, err
	}
	if isMetadataDeleteMarker(metaObj) {
		return nil, ErrObjectNotFound
	}
	if len(metaObj.Locations) == 0 {
		if err := om.requireStored(ctx, om.versionRef(bucket, key, versionID)); err != nil {
			return nil, err
		}
	}
	return fromMetadataObject(metaObj), nil
}

// storedObjectInfo describes, from its stored file, an object no entry names:
// a legacy, unversioned one.
func (om *objectManager) storedObjectInfo(ctx context.Context, bucket, key string) (*Object, error) {
	objectRef := om.objectRef(bucket, key)
	if err := om.requireStored(ctx, objectRef); err != nil {
		return nil, err
	}
	storageMetadata, err := om.storage.GetMetadata(ctx, objectRef)
	if err != nil {
		return nil, fmt.Errorf("failed to get storage metadata: %w", err)
	}

	size, _ := strconv.ParseInt(storageMetadata["size"], 10, 64)
	lastModified, _ := strconv.ParseInt(storageMetadata["last_modified"], 10, 64)
	return &Object{
		Key:          key,
		Bucket:       bucket,
		Size:         size,
		LastModified: time.Unix(lastModified, 0),
		ETag:         storageMetadata["etag"],
		ContentType:  storageMetadata["content-type"],
		Metadata:     storageMetadata,
		StorageClass: StorageClassStandard,
	}, nil
}

// requireStored is ErrObjectNotFound when no file is stored at ref.
func (om *objectManager) requireStored(ctx context.Context, ref storage.ObjectRef) error {
	exists, err := om.storage.Exists(ctx, ref)
	if err != nil {
		return fmt.Errorf("failed to check object existence: %w", err)
	}
	if !exists {
		return ErrObjectNotFound
	}
	return nil
}

// UpdateObjectMetadata updates object metadata
func (om *objectManager) UpdateObjectMetadata(ctx context.Context, bucket, key string, metadata map[string]string) error {
	defer om.lockKey(bucket, key)()
	if err := om.validateObjectName(key); err != nil {
		return err
	}
	objectRef, exists, metaObj, err := om.currentData(ctx, bucket, key)
	if err != nil {
		return err
	}
	// The file's metadata changes where this node holds the data.
	if exists && om.holdsData(metaObj) {
		if err := om.mergeStoredMetadata(ctx, objectRef, metadata); err != nil {
			return err
		}
	}

	// Load current object metadata from the metadata store.
	object, err := om.GetObjectMetadata(ctx, bucket, key)
	if err != nil {
		return fmt.Errorf("failed to get object metadata: %w", err)
	}
	if object.Metadata == nil {
		object.Metadata = make(map[string]string)
	}
	maps.Copy(object.Metadata, metadata)
	if contentType, exists := metadata["content-type"]; exists {
		object.ContentType = contentType
	}
	return om.metadataStore.PutObject(ctx, toMetadataObject(object))
}

// currentData is where the data of key's current entry is stored, whether a
// file is there, and the entry, nil when there is none; ErrObjectNotFound when
// neither a file nor a cluster entry names the object.
func (om *objectManager) currentData(ctx context.Context, bucket, key string) (storage.ObjectRef, bool, *metadata.ObjectMetadata, error) {
	metaObj, err := om.metadataStore.GetObject(ctx, bucket, key)
	if err != nil {
		metaObj = nil
	}
	objectRef := om.objectRef(bucket, key)
	if metaObj != nil && metaObj.VersionID != "" {
		objectRef = om.versionRef(bucket, key, metaObj.VersionID)
	}
	exists, err := om.storage.Exists(ctx, objectRef)
	if err != nil {
		return objectRef, false, nil, fmt.Errorf("failed to check object existence: %w", err)
	}
	if !exists && (metaObj == nil || len(metaObj.Locations) == 0) {
		return objectRef, false, nil, ErrObjectNotFound
	}
	return objectRef, exists, metaObj, nil
}

// mergeStoredMetadata writes metadata into the stored file's, but for the keys
// the storage keeps for itself.
func (om *objectManager) mergeStoredMetadata(ctx context.Context, ref storage.ObjectRef, metadata map[string]string) error {
	existingMeta, err := om.storage.GetMetadata(ctx, ref)
	if err != nil {
		return fmt.Errorf("failed to read existing storage metadata: %w", err)
	}
	for k, v := range metadata {
		if !isProtectedStorageMetadataKey(k) {
			existingMeta[k] = v
		}
	}
	if err := om.storage.SetMetadata(ctx, ref, existingMeta); err != nil {
		return fmt.Errorf("failed to update storage metadata: %w", err)
	}
	return nil
}

func (om *objectManager) GetObjectRetention(ctx context.Context, bucket, key string, versionID ...string) (*RetentionConfig, error) {
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return nil, err
	}

	if obj.Retention == nil {
		return nil, ErrNoRetentionConfiguration
	}

	return obj.Retention, nil
}

func (om *objectManager) setObjectRetention(ctx context.Context, bucket, key string, config *RetentionConfig, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	var obj *Object

	if len(versionID) > 0 && versionID[0] != "" {
		metaObj, err := om.metadataStore.GetObject(ctx, bucket, key, versionID[0])
		if err != nil {
			if err == metadata.ErrObjectNotFound {
				return ErrObjectNotFound
			}
			return err
		}
		if isMetadataDeleteMarker(metaObj) {
			return ErrDeleteMarkerNotLockable
		}
		obj = fromMetadataObject(metaObj)
	} else {
		var err error
		obj, err = om.GetObjectMetadata(ctx, bucket, key)
		if err != nil {
			return err
		}
	}

	// A retention in force only grows stricter: COMPLIANCE is kept or
	// extended; GOVERNANCE is shortened or removed only bypassing it.
	if old := obj.Retention; old != nil && old.RetainUntilDate.After(time.Now()) {
		weaker := config == nil || config.RetainUntilDate.Before(old.RetainUntilDate)
		switch {
		case old.Mode == "COMPLIANCE" && (weaker || config.Mode != "COMPLIANCE"):
			return ErrCannotShortenCompliance
		case old.Mode != "COMPLIANCE" && weaker && !BypassesGovernance(ctx):
			return ErrCannotShortenGovernance
		}
	}

	obj.Retention = config
	if err := om.saveLockInSidecar(ctx, om.lockRef(bucket, key, obj), obj.Retention, obj.LegalHold); err != nil {
		return fmt.Errorf("failed to keep the retention in the sidecar: %w", err)
	}

	metaObj := toMetadataObject(obj)
	return om.metadataStore.PutObject(ctx, metaObj)
}

// lockRef is the file of the version obj names.
func (om *objectManager) lockRef(bucket, key string, obj *Object) storage.ObjectRef {
	if obj.VersionID != "" {
		return om.versionRef(bucket, key, obj.VersionID)
	}
	return om.objectRef(bucket, key)
}

func (om *objectManager) GetObjectLegalHold(ctx context.Context, bucket, key string, versionID ...string) (*LegalHoldConfig, error) {
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return nil, err
	}

	if obj.LegalHold == nil {
		return &LegalHoldConfig{Status: "OFF"}, nil
	}

	return obj.LegalHold, nil
}

func (om *objectManager) setObjectLegalHold(ctx context.Context, bucket, key string, config *LegalHoldConfig, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	var obj *Object

	if len(versionID) > 0 && versionID[0] != "" {
		metaObj, err := om.metadataStore.GetObject(ctx, bucket, key, versionID[0])
		if err != nil {
			if err == metadata.ErrObjectNotFound {
				return ErrObjectNotFound
			}
			return err
		}
		if isMetadataDeleteMarker(metaObj) {
			return ErrDeleteMarkerNotLockable
		}
		obj = fromMetadataObject(metaObj)
	} else {
		var err error
		obj, err = om.GetObjectMetadata(ctx, bucket, key)
		if err != nil {
			return err
		}
	}

	obj.LegalHold = config
	if err := om.saveLockInSidecar(ctx, om.lockRef(bucket, key, obj), obj.Retention, obj.LegalHold); err != nil {
		return fmt.Errorf("failed to keep the legal hold in the sidecar: %w", err)
	}

	metaObj := toMetadataObject(obj)
	return om.metadataStore.PutObject(ctx, metaObj)
}

func (om *objectManager) getObjectMetadataForVersion(ctx context.Context, bucket, key string, versionID ...string) (*Object, error) {
	if len(versionID) > 0 && versionID[0] != "" {
		metaObj, err := om.metadataStore.GetObject(ctx, bucket, key, versionID[0])
		if err != nil {
			if err == metadata.ErrObjectNotFound {
				return nil, ErrObjectNotFound
			}
			return nil, err
		}
		return fromMetadataObject(metaObj), nil
	}

	return om.GetObjectMetadata(ctx, bucket, key)
}

// SetRestoreStatus updates the restore status and optional expiry for an object.
// status must be "ongoing" (restore in progress) or "restored" (copy available).
// expiresAt is the time when the restored copy will expire; pass nil for ongoing restores.
func (om *objectManager) SetRestoreStatus(ctx context.Context, bucket, key string, status string, expiresAt *time.Time, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return err
	}
	metaObj := toMetadataObject(obj)
	metaObj.RestoreStatus = status
	metaObj.RestoreExpiresAt = expiresAt
	return om.metadataStore.PutObject(ctx, metaObj)
}

func (om *objectManager) GetObjectVersions(ctx context.Context, bucket, key string) ([]ObjectVersion, error) {
	metaVersions, err := om.metadataStore.GetObjectVersions(ctx, bucket, key)
	if err != nil {
		return nil, err
	}

	versions := make([]ObjectVersion, 0, len(metaVersions))
	for _, metaVer := range metaVersions {
		objMeta, err := om.metadataStore.GetObject(ctx, bucket, key, metaVer.VersionID)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"bucket":    bucket,
				"key":       key,
				"versionID": metaVer.VersionID,
			}).Warn("Failed to get object metadata for version")
			continue
		}

		// Convert to Object
		obj := fromMetadataObject(objMeta)

		// Detect if this is a Delete Marker (Size == 0 and ETag is empty)
		isDeleteMarker := objMeta.Size == 0 && objMeta.ETag == ""

		// Create ObjectVersion
		version := ObjectVersion{
			Object:         *obj,
			IsLatest:       metaVer.IsLatest,
			IsDeleteMarker: isDeleteMarker,
		}

		versions = append(versions, version)
	}

	return versions, nil
}

func (om *objectManager) DeleteObjectVersion(ctx context.Context, bucket, key, versionID string) error {
	return om.deleteSpecificVersion(ctx, bucket, key, versionID, false)
}

func (om *objectManager) GetObjectTagging(ctx context.Context, bucket, key string, versionID ...string) (*TagSet, error) {
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return nil, err
	}

	if obj.Tags == nil {
		return &TagSet{Tags: []Tag{}}, nil
	}

	return obj.Tags, nil
}

func (om *objectManager) SetObjectTagging(ctx context.Context, bucket, key string, tags *TagSet, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return err
	}

	if tags != nil && len(tags.Tags) > 10 {
		return ErrTooManyTags
	}

	obj.Tags = tags

	metaObj := toMetadataObject(obj)
	return om.metadataStore.PutObject(ctx, metaObj)
}

func (om *objectManager) DeleteObjectTagging(ctx context.Context, bucket, key string, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return err
	}

	obj.Tags = &TagSet{Tags: []Tag{}}

	metaObj := toMetadataObject(obj)
	return om.metadataStore.PutObject(ctx, metaObj)
}

func (om *objectManager) GetObjectACL(ctx context.Context, bucket, key string, versionID ...string) (*ACL, error) {
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return nil, err
	}
	if obj.ACL != nil {
		return obj.ACL, nil
	}
	return fromACLManagerType(acl.CreateDefaultACL("maxiofs", "MaxIOFS")), nil
}

func (om *objectManager) SetObjectACL(ctx context.Context, bucket, key string, objectACL *ACL, versionID ...string) error {
	defer om.lockKey(bucket, key)()
	obj, err := om.getObjectMetadataForVersion(ctx, bucket, key, versionID...)
	if err != nil {
		return err
	}

	obj.ACL = objectACL
	return om.metadataStore.PutObject(ctx, toMetadataObject(obj))
}

// fromACLManagerType converts acl.ACL to object.ACL
func fromACLManagerType(aclData *acl.ACL) *ACL {
	if aclData == nil {
		return nil
	}

	grants := make([]Grant, len(aclData.Grants))
	for i, g := range aclData.Grants {
		grants[i] = Grant{
			Grantee: Grantee{
				Type:         string(g.Grantee.Type),
				ID:           g.Grantee.ID,
				DisplayName:  g.Grantee.DisplayName,
				EmailAddress: g.Grantee.EmailAddress,
				URI:          g.Grantee.URI,
			},
			Permission: string(g.Permission),
		}
	}

	return &ACL{
		Owner: Owner{
			ID:          aclData.Owner.ID,
			DisplayName: aclData.Owner.DisplayName,
		},
		Grants: grants,
	}
}

// CreateMultipartUpload creates a new multipart upload session
func (om *objectManager) CreateMultipartUpload(ctx context.Context, bucket, key string, headers http.Header) (*MultipartUpload, error) {
	if err := om.validateObjectName(key); err != nil {
		return nil, err
	}
	// An upload is started in a bucket that exists, as a PUT writes to one:
	// otherwise every part is taken and only the completion fails.
	bucketMeta, err := om.loadBucketMetadata(ctx, bucket)
	if err != nil {
		return nil, err
	}

	// Generate unique upload ID
	checksumAlgorithm, checksumType, err := uploadChecksum(headers)
	if err != nil {
		return nil, err
	}
	uploadID, err := om.generateUploadID(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to generate upload ID: %w", err)
	}

	// Extract metadata from headers (storage fields + x-amz-meta-* only)
	storageMetadata, userMetadata := om.extractMetadataFromHeaders(headers)
	// The canned ACL is applied once the object is written.
	metadata := uploadMetadata(storageMetadata, userMetadata, headers.Get("x-amz-acl"))
	if tagging := headers.Get("x-amz-tagging"); tagging != "" {
		metadata[uploadTagging] = tagging
	}
	for _, name := range uploadPolicyHeaders {
		v := headers.Get(name)
		if strings.HasPrefix(name, "x-amz-grant-") { // the ACL takes them all
			v = strings.Join(headers.Values(name), ",")
		}
		if v != "" {
			metadata[uploadPolicyPrefix+name] = v
		}
	}
	if hasObjectLockHeaders(headers) {
		kept, err := uploadObjectLock(ctx, bucketMeta, headers)
		if err != nil {
			return nil, err
		}
		for k, v := range kept {
			metadata[k] = v
		}
	}

	// Create multipart upload metadata
	multipart := &MultipartUpload{
		UploadID:     uploadID,
		Bucket:       bucket,
		Key:          key,
		Initiated:    time.Now(),
		StorageClass: storageClassOrDefault(headers.Get("x-amz-storage-class")),
		Metadata:     metadata,
		Parts:        []Part{},
		Initiator:    uploadInitiatorFrom(ctx),

		ChecksumAlgorithm: checksumAlgorithm,
		ChecksumType:      checksumType,
	}
	if err := om.newUploadKey(ctx, multipart); err != nil {
		return nil, err
	}

	// Save multipart upload metadata to the metadata store.
	metaMU := toMetadataMultipartUpload(multipart)
	if err := om.metadataStore.CreateMultipartUpload(ctx, metaMU); err != nil {
		return nil, fmt.Errorf("failed to save multipart upload: %w", err)
	}

	return multipart, nil
}

func (om *objectManager) UploadPart(ctx context.Context, uploadID string, partNumber int, data io.Reader) (*Part, error) {
	if partNumber < 1 || partNumber > 10000 {
		return nil, fmt.Errorf("part number must be between 1 and 10000")
	}
	if err := om.checkDiskSpace(); err != nil {
		return nil, err
	}
	// The completion validates each part's ETag and then opens the part files.
	// Replacing a part in between would assemble bytes the ETag never described.
	defer om.lockUploadPart(uploadID, partNumber)()

	upload, partKey, err := om.partUpload(ctx, uploadID)
	if err != nil {
		return nil, err
	}

	// Store part data
	partMetadata := map[string]string{
		"upload-id":    uploadID,
		"part-number":  strconv.Itoa(partNumber),
		"content-type": "application/octet-stream",
	}
	// A part is stored encrypted with the upload's key; its ETag and size are
	// those of what was sent, but for an upload with a customer key, whose
	// ETag is the MD5 of the bytes stored.
	checksum, err := partChecksumOf(data, upload.ChecksumAlgorithm)
	if err != nil {
		return nil, err
	}
	if checksum != nil {
		data = checksum
	}
	plain := &countingMD5{r: data, hash: md5.New()}
	if partKey != nil {
		partMetadata["encrypted"] = "true"
		encrypted := om.encrypting(plain, partKey)
		defer encrypted.Close()
		data = encrypted
	}

	undo, cleanup, err := om.retainPriorPart(ctx, uploadID, partNumber)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if err := om.storage.PutPart(ctx, uploadID, partNumber, data, partMetadata); err != nil {
		// A half-written replacement is worse than the part it replaced.
		return nil, fmt.Errorf("failed to store part: %w", errors.Join(err, undo()))
	}
	storageMetadata, err := om.storage.PartMetadata(ctx, uploadID, partNumber)
	if err != nil {
		// The replacement is already on disk and nothing describes it yet.
		return nil, fmt.Errorf("failed to get part metadata: %w", errors.Join(err, undo()))
	}

	size, _ := strconv.ParseInt(storageMetadata["size"], 10, 64)
	lastModified, _ := strconv.ParseInt(storageMetadata["last_modified"], 10, 64)
	partETag := storageMetadata["etag"]
	if partKey != nil {
		size = plain.n
		if upload.CustomerDEK == "" {
			partETag = hex.EncodeToString(plain.hash.Sum(nil))
		}
	}
	row := &metadata.PartMetadata{
		UploadID:     uploadID,
		PartNumber:   partNumber,
		ETag:         partETag,
		Size:         size,
		LastModified: time.Unix(lastModified, 0),
	}
	if checksum != nil {
		row.ChecksumAlgorithm, row.ChecksumValue = checksum.sum()
	}
	if err := om.commitPart(ctx, row, undo); err != nil {
		return nil, err
	}
	om.partStored(uploadID, partNumber, size)
	return partFrom(row), nil
}

// partUpload is the upload a part is written to, once the part's key is the
// upload's and the upload may take it, and the key its parts are encrypted
// with.
func (om *objectManager) partUpload(ctx context.Context, uploadID string) (*MultipartUpload, []byte, error) {
	stored, err := om.metadataStore.GetMultipartUpload(ctx, uploadID)
	if err == metadata.ErrUploadNotFound {
		return nil, nil, ErrUploadNotFound
	}
	if err != nil {
		return nil, nil, err
	}
	upload := fromMetadataMultipartUpload(stored)
	if err := checkUploadKey(upload, writeKeyFrom(ctx)); err != nil {
		return nil, nil, err
	}
	if err := om.admitPart(ctx, uploadID, stored.Bucket, stored.Key); err != nil {
		return nil, nil, err
	}
	partKey, err := om.uploadKey(upload)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open the upload's key: %w", err)
	}
	return upload, partKey, nil
}

// retainPriorPart keeps the stored bytes of the part a write replaces until
// its new row is committed: without them a failed commit leaves ListParts
// advertising an ETag whose bytes are gone. undo puts them back, or deletes
// the new part when there were none; cleanup drops them.
func (om *objectManager) retainPriorPart(ctx context.Context, uploadID string, partNumber int) (undo func() error, cleanup func(), err error) {
	drop := func() error {
		_ = om.storage.DeletePart(ctx, uploadID, partNumber)
		return nil
	}
	prior, err := om.metadataStore.GetPart(ctx, uploadID, partNumber)
	if err != nil && err != metadata.ErrPartNotFound {
		return nil, nil, fmt.Errorf("failed to check part %d before replacing it: %w", partNumber, err)
	}
	if prior == nil {
		return drop, func() {}, nil
	}
	undo, cleanup, err = om.backupStoragePart(ctx, uploadID, partNumber, prior)
	switch {
	case err == nil:
		return undo, cleanup, nil
	case errors.Is(err, storage.ErrObjectNotFound):
		// The row outlived its file (an earlier interruption). Nothing to
		// preserve — the replacement can only improve on that.
		logrus.WithFields(logrus.Fields{"uploadID": uploadID, "part": partNumber}).
			Warn("Part metadata without stored bytes — replacing without a backup")
		return drop, func() {}, nil
	}
	return nil, nil, fmt.Errorf("failed to back up part %d before replacing it: %w", partNumber, err)
}

// commitPart stores the row of a part just written, and undoes the write when
// that fails. The part of an upload gone is deleted: a restored file would
// outlive every row that points at it.
func (om *objectManager) commitPart(ctx context.Context, row *metadata.PartMetadata, undo func() error) error {
	err := om.metadataStore.PutPart(ctx, row)
	if err == nil {
		return nil
	}
	if errors.Is(err, metadata.ErrUploadNotFound) {
		_ = om.storage.DeletePart(ctx, row.UploadID, row.PartNumber)
		return ErrUploadNotFound
	}
	return fmt.Errorf("failed to save part metadata: %w", errors.Join(err, undo()))
}

func (om *objectManager) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	if _, err := om.metadataStore.GetMultipartUpload(ctx, uploadID); err != nil {
		if err == metadata.ErrUploadNotFound {
			return nil, ErrUploadNotFound
		}
		return nil, err
	}

	// List parts from the metadata store.
	metaParts, err := om.metadataStore.ListParts(ctx, uploadID)
	if err != nil {
		if err == metadata.ErrUploadNotFound {
			return nil, ErrInvalidUploadID
		}
		return nil, err
	}

	// Convert to object.Part
	parts := make([]Part, len(metaParts))
	for i, mp := range metaParts {
		parts[i] = *partFrom(mp)
	}

	return parts, nil
}

// completeMultipartUpload deduplicates concurrent requests for the same uploadID.
// If a completion for this uploadID is already in progress, the caller waits and
// receives the same result — preventing race conditions on the filesystem.
func (om *objectManager) completeMultipartUpload(ctx context.Context, uploadID string, parts []Part) (*Object, error) {
	if err := om.checkDiskSpace(); err != nil {
		return nil, err
	}
	om.completionMu.Lock()
	if f, ok := om.completions[uploadID]; ok {
		om.completionMu.Unlock()
		// Another goroutine is already completing this upload — wait for it.
		versioned := f.versioned
		for {
			select {
			case <-versioned:
				noticeVersion(ctx, f.versionID)
				versioned = nil
			case <-f.done:
				return f.obj, f.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	f := &completionFuture{done: make(chan struct{}), versioned: make(chan struct{})}
	om.completions[uploadID] = f
	om.completionMu.Unlock()

	var named sync.Once
	asked := ctx
	ctx = WithVersionNotice(ctx, func(versionID string) {
		named.Do(func() {
			f.versionID = versionID
			close(f.versioned)
		})
		noticeVersion(asked, versionID)
	})

	defer func() {
		om.completionMu.Lock()
		delete(om.completions, uploadID)
		om.completionMu.Unlock()
		close(f.done)
	}()

	f.obj, f.err = om.doCompleteMultipartUpload(ctx, uploadID, parts)
	return f.obj, f.err
}

func (om *objectManager) doCompleteMultipartUpload(ctx context.Context, uploadID string, parts []Part) (*Object, error) {
	defer om.lockUpload(uploadID)()
	c, err := om.planCompletion(ctx, uploadID)
	if err != nil {
		return nil, err
	}
	defer om.lockKey(c.upload.Bucket, c.upload.Key)()
	return c.commit(parts)
}

// completion is one completion of a multipart upload, from its record to the
// entry of the object its parts are.
type completion struct {
	om         *objectManager
	ctx        context.Context
	uploadID   string
	upload     *MultipartUpload
	bucketMeta *metadata.BucketMetadata
	versioned  bool
	versionID  string
	ref        storage.ObjectRef
	existing   *metadata.ObjectMetadata
	storedETag string // the MD5 of the content, as storage keeps it
}

// planCompletion loads the upload and names the version its object is. The
// version is named before the key's lock is waited for, as a PUT's, so a
// completion answered early still names it.
func (om *objectManager) planCompletion(ctx context.Context, uploadID string) (*completion, error) {
	metaMU, err := om.metadataStore.GetMultipartUpload(ctx, uploadID)
	if err == metadata.ErrUploadNotFound {
		return nil, ErrInvalidUploadID
	}
	if err != nil {
		return nil, err
	}
	c := &completion{om: om, ctx: ctx, uploadID: uploadID, upload: fromMetadataMultipartUpload(metaMU)}
	if c.bucketMeta, err = om.loadBucketMetadata(ctx, c.upload.Bucket); err != nil {
		return nil, err
	}
	c.versioned = versionedWrite(ctx, c.bucketMeta)
	c.ref = om.objectRef(c.upload.Bucket, c.upload.Key)
	if c.versioned {
		c.versionID = generateVersionID()
		noticeVersion(ctx, c.versionID)
		c.ref = om.versionRef(c.upload.Bucket, c.upload.Key, c.versionID)
	}
	return c, nil
}

// commit publishes the parts as the object under its key's lock, then the
// entry that makes it the object. Until the entry is in, the object it
// replaces is kept, or the data published is removed.
func (c *completion) commit(parts []Part) (_ *Object, resultErr error) {
	bucket, key := c.upload.Bucket, c.upload.Key
	// A completion's conditions are decided under the key's lock, as a PUT's.
	if err := c.om.checkWriteConditions(c.ctx, bucket, key, writeConditionsFrom(c.ctx)); err != nil {
		return nil, err
	}
	totalSize, partRows, err := c.om.validateAndCalculatePartsSize(c.ctx, c.uploadID, parts)
	if err != nil {
		return nil, err
	}
	checksum, err := c.checksum(partRows, totalSize)
	if err != nil {
		return nil, err
	}
	if c.existing, err = c.om.currentEntry(c.ctx, bucket, key); err != nil {
		return nil, fmt.Errorf("failed to check multipart destination: %w", err)
	}
	// The quota is decided before the parts are combined.
	releaseQuota, err := c.om.reserveWriteQuota(c.ctx, bucket, totalSize, c.existing, c.versioned)
	if err != nil {
		return nil, err
	}
	defer releaseQuota()
	// The S3 multipart ETag: the MD5 of the parts' binary MD5s, "<hex>-<count>".
	multipartETag, err := c.om.computeMultipartETag(c.ctx, c.uploadID, parts)
	if err != nil {
		return nil, fmt.Errorf("failed to compute multipart ETag: %w", err)
	}
	previous, err := c.keepPrevious()
	if err != nil {
		return nil, err
	}
	defer previous.settle(&resultErr)
	object, err := c.publish(parts, totalSize, partSizesOf(partRows), multipartETag, checksum)
	if err != nil {
		return nil, err
	}
	replacedNull, err := c.saveEntry(object)
	if err != nil {
		return nil, err
	}
	previous.committed = true
	releaseQuota()
	c.finish(object, parts, replacedNull)
	return object, nil
}

// currentEntry is the entry of key, nil when it has none.
func (om *objectManager) currentEntry(ctx context.Context, bucket, key string) (*metadata.ObjectMetadata, error) {
	entry, err := om.metadataStore.GetObject(ctx, bucket, key)
	if errors.Is(err, metadata.ErrObjectNotFound) {
		return nil, nil
	}
	return entry, err
}

// keepPrevious backs up the object a completion without versioning lands on,
// where its file is here. Without one, a completion that fails removes the
// data it published.
func (c *completion) keepPrevious() (*overwrite, error) {
	discard := &overwrite{restore: func() error {
		// Nothing may have been written yet: absence is not a failure here.
		if err := c.om.storage.Delete(c.ctx, c.ref); err != nil && !errors.Is(err, storage.ErrObjectNotFound) {
			logrus.WithError(err).WithField("path", c.ref).Warn("Failed to remove orphaned combined object after error")
		}
		return nil
	}}
	if c.versioned || c.existing == nil {
		return discard, nil
	}
	exists, err := c.om.storage.Exists(c.ctx, c.ref)
	if err != nil {
		return nil, fmt.Errorf("failed to check existing object before multipart completion: %w", err)
	}
	if !exists {
		return discard, nil
	}
	restore, cleanup, err := c.om.backupStorageObject(c.ctx, c.ref, c.existing)
	if err != nil {
		return nil, fmt.Errorf("failed to backup existing object before multipart completion: %w", err)
	}
	return &overwrite{restore: restore, cleanup: cleanup}, nil
}

// publish stores the parts, sealed, as the data of the object, and returns the
// object it is with its lock, kept in its sidecar too.
func (c *completion) publish(parts []Part, totalSize int64, partSizes []int64, multipartETag string, checksum *completionChecksum) (*Object, error) {
	if err := c.om.storeEncryptedMultipartObject(c.ctx, c.ref, parts, c.uploadID, c.upload, totalSize, multipartETag, checksum.content); err != nil {
		return nil, err
	}
	if err := checksum.settle(); err != nil {
		return nil, err
	}
	storageMetadata, err := c.om.storage.GetMetadata(c.ctx, c.ref)
	if err != nil {
		return nil, fmt.Errorf("failed to get encrypted multipart metadata: %w", err)
	}
	c.storedETag = storageMetadata["original-etag"]
	lastModified, _ := strconv.ParseInt(storageMetadata["last_modified"], 10, 64)

	contentType := c.upload.Metadata["content-type"]
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	object := &Object{
		Key:          c.upload.Key,
		Bucket:       c.upload.Bucket,
		Size:         totalSize,
		LastModified: time.Unix(lastModified, 0),
		WrittenAt:    writtenAt(c.ctx, time.Now()),
		Locations:    locationsFromContext(c.ctx),
		ETag:         multipartETag,
		ContentType:  contentType,
		Metadata:     uploadUserMetadata(c.upload.Metadata),
		Tags:         uploadTags(c.upload.Metadata),
		Parts:        partRuns(partSizes),
		StorageClass: c.upload.StorageClass,
		VersionID:    c.versionID,
		SSEAlgorithm: "AES256",
	}
	if c.upload.CustomerDEK == "" {
		checksum.describe(object)
	} else {
		object.SSEAlgorithm = ""
		object.CustomerDEK, object.CustomerDEKIV = c.upload.CustomerDEK, c.upload.CustomerDEKIV
	}
	object.takeStoredHeaders(c.upload.Metadata)

	if object.Retention, object.LegalHold, err = completedObjectLock(c.upload.Metadata, c.bucketMeta); err != nil {
		return nil, err
	}
	if err := c.om.saveLockInSidecar(c.ctx, c.ref, object.Retention, object.LegalHold); err != nil {
		return nil, fmt.Errorf("failed to keep the object lock in the sidecar: %w", err)
	}
	return object, nil
}

// saveEntry commits the entry of the completed object, and returns the null
// version a completion without versioning replaced while another was current.
func (c *completion) saveEntry(object *Object) (*metadata.ObjectMetadata, error) {
	metaObj := toMetadataObject(object)
	if c.versioned {
		version := &metadata.ObjectVersion{
			VersionID:    c.versionID,
			IsLatest:     true,
			Key:          object.Key,
			Size:         object.Size,
			ETag:         object.ETag,
			LastModified: object.LastModified,
			StorageClass: c.upload.StorageClass,
		}
		if err := c.om.metadataStore.PutObjectVersion(c.ctx, metaObj, version); err != nil {
			logrus.WithError(err).Warn("Failed to save final multipart object version metadata")
			return nil, fmt.Errorf("failed to save final multipart object version metadata: %w", err)
		}
		return nil, nil
	}
	replacedNull := c.om.replacedNullVersion(c.ctx, object.Bucket, object.Key, "", c.existing)
	if err := c.om.metadataStore.PutObject(c.ctx, metaObj); err != nil {
		logrus.WithError(err).Warn("Failed to save final multipart object metadata")
		return nil, fmt.Errorf("failed to save final multipart object metadata: %w", err)
	}
	c.om.dropStaleShards(c.ctx, metaObj, c.ref)
	return replacedNull, nil
}

// finish counts the completed object as a PUT of it, and removes the upload.
func (c *completion) finish(object *Object, parts []Part, replacedNull *metadata.ObjectMetadata) {
	fields := logrus.Fields{
		"bucket":   object.Bucket,
		"key":      object.Key,
		"parts":    len(parts),
		"uploadID": c.uploadID,
		"size":     object.Size,
		"etag":     c.storedETag,
	}
	if c.versionID != "" {
		fields["versionID"] = c.versionID
	}
	logrus.WithFields(fields).Info("Multipart upload completed successfully")

	c.om.updateMetricsAndCleanupMultipart(c.ctx, object.Bucket, c.uploadID, object, c.existing, parts, c.versioned)
	c.om.uploadEnded(c.uploadID)
	c.om.freeReplacedNullVersion(c.ctx, object.Bucket, replacedNull)
}

// backupStorageObject retains the stored bytes of an object about to be
// overwritten. committed is the index entry the copy is decided against at the
// next start: if the index still holds it, the overwrite never landed.
func (om *objectManager) backupStorageObject(ctx context.Context, ref storage.ObjectRef, committed *metadata.ObjectMetadata) (func() error, func(), error) {
	reader, storageMeta, err := om.storage.Get(ctx, ref)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to open existing object for backup: %w", err)
	}
	defer reader.Close()

	return om.retainBackup(ctx, rollback.ObjectPrefix, reader,
		func(manifestPath string) error {
			return writeObjectBackupManifest(manifestPath, ref, storageMeta, committedObject(committed))
		},
		func(restoreCtx context.Context, backup io.Reader) error {
			return om.storage.Put(restoreCtx, ref, backup, storageMeta)
		})
}

// backupStoragePart retains the stored bytes of a part that is about to be
// replaced. A missing part file is reported as storage.ErrObjectNotFound: there
// is nothing to preserve and the caller decides whether that is a problem.
func (om *objectManager) backupStoragePart(ctx context.Context, uploadID string, partNumber int, committed *metadata.PartMetadata) (func() error, func(), error) {
	reader, partMeta, err := om.storage.GetPart(ctx, uploadID, partNumber)
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()

	return om.retainBackup(ctx, rollback.PartPrefix, reader,
		func(manifestPath string) error {
			return rollback.WritePartManifest(manifestPath, uploadID, partNumber, partMeta, committedPart(committed))
		},
		func(restoreCtx context.Context, backup io.Reader) error {
			return om.storage.PutPart(restoreCtx, uploadID, partNumber, backup, partMeta)
		})
}

// retainBackup stages a copy of what is about to be overwritten next to the
// object tree, together with a manifest saying where it belongs.
//
// The restore hook puts the copy back; the cleanup hook removes both files,
// except after a failed restore — then they stay on disk, for the boot pass or
// for an operator. Restores run on a context detached from the request so an
// aborted client cannot cancel the rollback halfway.
func (om *objectManager) retainBackup(
	ctx context.Context,
	prefix string,
	data io.Reader,
	writeManifest func(manifestPath string) error,
	restorePut func(ctx context.Context, backup io.Reader) error,
) (func() error, func(), error) {
	tempFile, err := os.CreateTemp(om.config.Root, prefix+"*")
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create backup file: %w", err)
	}
	tempPath := tempFile.Name()

	if _, err := io.Copy(tempFile, data); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return nil, nil, fmt.Errorf("failed to write backup: %w", err)
	}
	if err := tempFile.Sync(); err != nil {
		tempFile.Close()
		os.Remove(tempPath)
		return nil, nil, fmt.Errorf("failed to sync backup: %w", err)
	}
	if err := tempFile.Close(); err != nil {
		os.Remove(tempPath)
		return nil, nil, fmt.Errorf("failed to close backup file: %w", err)
	}

	manifestPath := tempPath + rollback.ManifestSuffix
	if err := writeManifest(manifestPath); err != nil {
		os.Remove(tempPath)
		os.Remove(manifestPath)
		return nil, nil, fmt.Errorf("failed to write backup manifest: %w", err)
	}

	keepBackup := false
	restore := func() error {
		keepBackup = true
		backup, err := os.Open(tempPath)
		if err != nil {
			return fmt.Errorf("failed to open retained backup %q: %w", tempPath, err)
		}
		defer backup.Close()

		if err := restorePut(context.WithoutCancel(ctx), backup); err != nil {
			return fmt.Errorf("failed to restore; backup retained at %q: %w", tempPath, err)
		}
		keepBackup = false
		return nil
	}
	cleanup := func() {
		if keepBackup {
			return
		}
		if err := os.Remove(tempPath); err != nil && !os.IsNotExist(err) {
			logrus.WithError(err).WithField("path", tempPath).Debug("Failed to remove backup file")
			return
		}
		if err := os.Remove(manifestPath); err != nil && !os.IsNotExist(err) {
			logrus.WithError(err).WithField("path", manifestPath).Warn("Failed to remove backup manifest")
		}
	}

	return restore, cleanup, nil
}

func (om *objectManager) ListMultipartUploads(ctx context.Context, bucket string) ([]MultipartUpload, error) {
	// All of them: the S3 API makes its pages of these, and the lifecycle aborts the old ones.
	metaUploads, err := om.metadataStore.ListMultipartUploads(ctx, bucket, "", math.MaxInt)
	if err != nil {
		return nil, fmt.Errorf("failed to list multipart uploads: %w", err)
	}

	// Convert to object.MultipartUpload
	uploads := make([]MultipartUpload, len(metaUploads))
	for i, mu := range metaUploads {
		uploads[i] = *fromMetadataMultipartUpload(mu)
	}

	return uploads, nil
}

// Placeholder implementation for copy operations
// IsReady checks if the object manager is ready
func (om *objectManager) IsReady() bool {
	if om == nil || om.storage == nil || om.metadataStore == nil {
		return false
	}
	if !om.metadataStore.IsReady() {
		return false
	}
	if fs, ok := om.storage.(interface{ GetRootPath() string }); ok {
		root := fs.GetRootPath()
		if root == "" {
			return false
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	// Encryption is always on — the encryptor and a KEK must be available.
	if om.encryptor == nil || om.kekProvider == nil {
		return false
	}
	return true
}

// HasActiveComplianceRetention returns true if any object or version in the bucket
// has COMPLIANCE-mode retention that has not yet expired, or has a legal hold applied.
// This is used to block bucket deletion when immutable data is present.
func (om *objectManager) HasActiveComplianceRetention(ctx context.Context, bucket string) (bool, error) {
	return om.metadataStore.HasActiveComplianceRetention(ctx, bucket)
}

// validateObjectName takes any key S3 takes: one not empty, of 1024 bytes at
// most. A key never names a file: the storage keeps an object under a digest
// of it, so "/" at its start and ".." segments are bytes of the key.
func (om *objectManager) validateObjectName(key string) error {
	if key == "" {
		return ErrInvalidObjectName
	}

	if len(key) > 1024 {
		return ErrKeyTooLong
	}

	return nil
}

// SetLocalNode tells the manager which cluster node it runs on, to tell the
// entries whose data it holds; it returns "" outside a cluster.
func (om *objectManager) SetLocalNode(localNode func() string) {
	om.localNode = localNode
}

// holdsData reports whether this node is to hold the data of an entry. An
// entry naming no node, or read outside a cluster, is held where its file is.
// No node holds the whole data of an entry that cuts it in shards.
func (om *objectManager) holdsData(meta *metadata.ObjectMetadata) bool {
	if _, sharded := ErasureLayout(meta); sharded {
		return false
	}
	if meta == nil || len(meta.Locations) == 0 || om.localNode == nil {
		return true
	}
	id := om.localNode()
	return id == "" || slices.Contains(meta.Locations, id)
}

func (om *objectManager) objectRef(bucket, key string) storage.ObjectRef {
	return storage.ObjectRef{Bucket: bucket, Key: key}
}

func (om *objectManager) versionRef(bucket, key, versionID string) storage.ObjectRef {
	return storage.ObjectRef{Bucket: bucket, Key: key, VersionID: dataVersionID(versionID)}
}

// dataVersionID is the version a version's data is stored under: the null
// version keeps the data it had as the object without a version.
func dataVersionID(versionID string) string {
	if versionID == metadata.NullVersionID {
		return ""
	}
	return versionID
}

// sameVersion reports whether two version IDs name one version, the null
// version as the object without a version or by its ID.
func sameVersion(a, b string) bool {
	return dataVersionID(a) == dataVersionID(b)
}

// replacedNullVersion is the null version a write without a version ID
// replaces while another version is current: its bytes are freed.
func (om *objectManager) replacedNullVersion(ctx context.Context, bucket, key, versionID string, current *metadata.ObjectMetadata) *metadata.ObjectMetadata {
	if versionID != "" || current == nil || current.VersionID == "" {
		return nil
	}
	null, err := om.metadataStore.GetObject(ctx, bucket, key, metadata.NullVersionID)
	if err != nil || null.VersionID != metadata.NullVersionID || isMetadataDeleteMarker(null) {
		return nil
	}
	return null
}

// freeReplacedNullVersion gives back the bytes of the null version a write
// replaced.
func (om *objectManager) freeReplacedNullVersion(ctx context.Context, bucket string, null *metadata.ObjectMetadata) {
	if null == nil || null.Size == 0 || om.bucketManager == nil {
		return
	}
	tenantID, bucketName := om.parseBucketPath(bucket)
	if err := om.bucketManager.AdjustBucketSize(ctx, tenantID, bucketName, -null.Size); err != nil {
		logrus.WithError(err).Warn("Failed to give back the bytes of the replaced null version")
	}
	if om.authManager != nil && tenantID != "" {
		if err := om.authManager.DecrementTenantStorage(ctx, tenantID, null.Size); err != nil {
			logrus.WithError(err).Warn("Failed to give back the tenant bytes of the replaced null version")
		}
	}
}

func (om *objectManager) loadBucketMetadata(ctx context.Context, bucketName string) (*metadata.BucketMetadata, error) {
	tenantID, actualBucketName := om.parseBucketPath(bucketName)

	bucketMeta, err := om.metadataStore.GetBucket(ctx, tenantID, actualBucketName)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, fmt.Errorf("failed to load bucket metadata: %w", err)
	}

	return bucketMeta, nil
}

func (om *objectManager) generateUploadID(ctx context.Context) (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	id := hex.EncodeToString(bytes)
	if owner, _ := ctx.Value(uploadOwnerKey{}).(string); owner != "" {
		id = owner + "." + id
	}
	return id, nil
}

type uploadOwnerKey struct{}

type uploadInitiatorKey struct{}

func WithUploadInitiator(ctx context.Context, initiator UploadInitiator) context.Context {
	return context.WithValue(ctx, uploadInitiatorKey{}, initiator)
}

func uploadInitiatorFrom(ctx context.Context) UploadInitiator {
	initiator, _ := ctx.Value(uploadInitiatorKey{}).(UploadInitiator)
	return initiator
}

// WithUploadOwner names the multipart upload created with ctx after the node
// that holds it, so that any node can tell where its parts go.
func WithUploadOwner(ctx context.Context, nodeID string) context.Context {
	return context.WithValue(ctx, uploadOwnerKey{}, nodeID)
}

// UploadOwner is the node a multipart upload ID names, or "" when it names
// none: an upload started outside a cluster, or before IDs named their node.
func UploadOwner(uploadID string) string {
	owner, _, found := strings.Cut(uploadID, ".")
	if !found {
		return ""
	}
	return owner
}

// AbortMultipartUpload deletes an upload's parts and then its record; an
// upload finished already is aborted again, as in AWS, with nothing to do.
func (om *objectManager) AbortMultipartUpload(ctx context.Context, uploadID string) error {
	defer om.lockUpload(uploadID)()

	upload, err := om.metadataStore.GetMultipartUpload(ctx, uploadID)
	if err == metadata.ErrUploadNotFound {
		if _, finishedErr := om.metadataStore.GetFinishedUpload(ctx, uploadID); finishedErr == nil {
			return nil
		}
		return ErrUploadNotFound
	}
	if err != nil {
		return err
	}

	// Get parts list from the metadata store before deleting.
	metaParts, err := om.metadataStore.ListParts(ctx, uploadID)
	if err == metadata.ErrUploadNotFound {
		return nil
	}
	if err != nil {
		return err
	}

	// The upload record is the only way back to these files, so it outlives any
	// part that could not be removed.
	if failed := om.deletePartFiles(ctx, uploadID, partNumbersOfMeta(metaParts)); failed > 0 {
		return fmt.Errorf("%d part file(s) could not be deleted; the upload is kept so the cleanup can be retried", failed)
	}

	err = om.metadataStore.FinishMultipartUpload(ctx, uploadID, &metadata.FinishedUpload{
		Bucket: upload.Bucket, Key: upload.Key, Aborted: true,
	})
	if err != nil && err != metadata.ErrUploadNotFound {
		return fmt.Errorf("failed to delete multipart upload metadata: %w", err)
	}
	om.uploadEnded(uploadID)

	if err := om.storage.DeleteUpload(ctx, uploadID); err != nil {
		logrus.WithError(err).WithField("uploadID", uploadID).Warn("Left the multipart upload directory behind")
	}
	return nil
}

func partNumbersOfMeta(parts []*metadata.PartMetadata) []int {
	numbers := make([]int, 0, len(parts))
	for _, p := range parts {
		numbers = append(numbers, p.PartNumber)
	}
	return numbers
}

func partNumbersOf(parts []Part) []int {
	numbers := make([]int, 0, len(parts))
	for _, p := range parts {
		numbers = append(numbers, p.PartNumber)
	}
	return numbers
}

// deletePartFiles removes an upload's stored parts and reports how many refused
// to go.
func (om *objectManager) deletePartFiles(ctx context.Context, uploadID string, partNumbers []int) int {
	failed := 0
	for _, number := range partNumbers {
		if err := om.storage.DeletePart(ctx, uploadID, number); err != nil && err != storage.ErrObjectNotFound {
			failed++
			logrus.WithError(err).WithFields(logrus.Fields{
				"uploadID": uploadID,
				"part":     number,
			}).Warn("Could not delete a multipart part file")
		}
	}
	return failed
}

func (om *objectManager) extractMetadataFromHeaders(headers http.Header) (storageMetadata, userMetadata map[string]string) {
	storageMetadata = make(map[string]string)
	userMetadata = make(map[string]string)

	// Extract Content-Type
	if contentType := headers.Get("Content-Type"); contentType != "" {
		storageMetadata["content-type"] = contentType
	} else {
		storageMetadata["content-type"] = "application/octet-stream"
	}

	// Extract x-amz-storage-class header
	if sc := headers.Get("x-amz-storage-class"); sc != "" {
		storageMetadata["storage-class"] = sc
	}

	// Extract S3 system response headers that must be stored and returned verbatim
	for _, h := range StoredHeaders {
		if v := headers.Get(h); v != "" {
			storageMetadata[strings.ToLower(h)] = v
		}
	}

	// Extract user-defined metadata (x-amz-meta-* headers)
	for headerKey, values := range headers {
		if len(values) > 0 {
			lowerKey := strings.ToLower(headerKey)
			// Only store x-amz-meta-* headers as user metadata
			if strings.HasPrefix(lowerKey, "x-amz-meta-") {
				metaKey := strings.TrimPrefix(lowerKey, "x-amz-meta-")
				userMetadata[metaKey] = values[0]
			}
		}
	}

	return storageMetadata, userMetadata
}

// storageClassOrDefault returns sc if non-empty, otherwise "STANDARD".
func storageClassOrDefault(sc string) string {
	if sc == "" {
		return StorageClassStandard
	}
	return sc
}

// newEnvelope generates a per-object DEK and the sidecar entries that decrypt
// it later: the DEK wrapped with the current KEK (AES-256-GCM), the wrap IV and
// the KEK version. With a KEK backup, the sidecar alone recovers the object.
func (om *objectManager) newEnvelope() ([]byte, map[string]string, error) {
	kekKey, kekVersion := om.kekProvider.CurrentKEK()
	if len(kekKey) == 0 {
		return nil, nil, fmt.Errorf("no current KEK available")
	}

	dek, err := om.encryptor.GenerateKey()
	if err != nil {
		return nil, nil, fmt.Errorf("failed to generate DEK: %w", err)
	}

	wrapped, err := om.encryptor.Encrypt(dek, kekKey)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to wrap DEK: %w", err)
	}

	return dek, map[string]string{
		"wrapped-dek":    hex.EncodeToString(wrapped.Data),
		"wrapped-dek-iv": hex.EncodeToString(wrapped.IV),
		"kek-version":    strconv.Itoa(kekVersion),
	}, nil
}

// decryptionKeyFor resolves the key of an encrypted object from its sidecar.
// Two formats exist:
//   - envelope (wrapped-dek present): the DEK, unwrapped with the recorded KEK
//     version.
//   - legacy (no wrapped-dek): KEK version 1, the former config.yaml master key.
func (om *objectManager) decryptionKeyFor(storageMetadata map[string]string) ([]byte, error) {
	wrappedHex := storageMetadata["wrapped-dek"]
	if wrappedHex == "" {
		key, err := om.kekProvider.KEKByVersion(1)
		if err != nil {
			return nil, fmt.Errorf("%w: KEK version 1: %w", ErrKeyUnavailable, err)
		}
		return key, nil
	}

	wrapped, err := hex.DecodeString(wrappedHex)
	if err != nil {
		return nil, fmt.Errorf("corrupt wrapped-dek metadata: %w", err)
	}
	iv, err := hex.DecodeString(storageMetadata["wrapped-dek-iv"])
	if err != nil {
		return nil, fmt.Errorf("corrupt wrapped-dek-iv metadata: %w", err)
	}

	kekVersion := 1
	if v := storageMetadata["kek-version"]; v != "" {
		kekVersion, err = strconv.Atoi(v)
		if err != nil {
			return nil, fmt.Errorf("corrupt kek-version metadata: %w", err)
		}
	}
	kekKey, err := om.kekProvider.KEKByVersion(kekVersion)
	if err != nil {
		return nil, fmt.Errorf("%w: KEK version %d: %w", ErrKeyUnavailable, kekVersion, err)
	}

	dek, err := om.encryptor.Decrypt(&encryption.EncryptedData{Data: wrapped, IV: iv}, kekKey)
	if err != nil {
		return nil, fmt.Errorf("failed to unwrap DEK: %w", err)
	}
	return dek, nil
}

// isProtectedStorageMetadataKey reports whether a sidecar metadata key is
// system-managed and must never be overridden through UpdateObjectMetadata.
// Losing the encryption entries would make the object undecryptable.
func isProtectedStorageMetadataKey(key string) bool {
	switch key {
	case "encrypted", "original-size", "original-etag",
		"wrapped-dek", "wrapped-dek-iv", "kek-version",
		sidecarCustomerAlgorithm, sidecarCustomerDEK, sidecarCustomerDEKIV,
		"size", "etag", "last_modified",
		"x-amz-server-side-encryption", "x-amz-server-side-encryption-algorithm",
		storage.MetadataLockModeField, storage.MetadataLockUntilField, storage.MetadataLegalHoldField:
		return true
	}
	return false
}

// storeEncryptedObject envelope-encrypts and stores the plaintext tempPath
// holds, which the migration of objects stored without encryption stages: a
// fresh DEK encrypts the data stream; the DEK, wrapped with the current KEK, is
// stored in the sidecar metadata alongside the original (plaintext) size and
// ETag. An upload is encrypted as it is received (storeSealedObject).
func (om *objectManager) storeEncryptedObject(ctx context.Context, ref storage.ObjectRef, tempPath string, storageMetadata map[string]string, originalSize int64, originalETag string) error {
	dek, envelopeMeta, err := om.newEnvelope()
	if err != nil {
		return err
	}

	// Save original metadata (size and etag are from UNENCRYPTED data)
	setEnvelopeFields(storageMetadata, originalSize, originalETag, envelopeMeta)

	// Open temp file for reading and encrypt while streaming to storage
	tempFileRead, err := os.Open(tempPath)
	if err != nil {
		return fmt.Errorf("failed to open temp file for encryption: %w", err)
	}
	defer tempFileRead.Close()

	// Create a pipe for streaming encryption
	pipeReader, pipeWriter := io.Pipe()

	defer pipeReader.Close()

	// Encrypt in background goroutine
	go func() {
		defer pipeWriter.Close()
		if _, err := om.encryptor.EncryptStream(tempFileRead, pipeWriter, dek); err != nil {
			logrus.WithError(err).Error("Failed to encrypt object during upload")
			pipeWriter.CloseWithError(fmt.Errorf("encryption failed: %w", err))
		}
	}()

	// Store encrypted data (streaming from pipe)
	if err := om.storage.Put(ctx, ref, pipeReader, storageMetadata); err != nil {
		return fmt.Errorf("failed to store object: %w", err)
	}

	return nil
}

// storeUnencryptedObject stores an object without encryption
func (om *objectManager) storeUnencryptedObject(ctx context.Context, ref storage.ObjectRef, tempPath string, storageMetadata map[string]string, originalSize int64, originalETag string) error {
	// Use original size and ETag directly
	storageMetadata["size"] = fmt.Sprintf("%d", originalSize)
	storageMetadata["etag"] = originalETag
	// Do NOT set "encrypted" = "true"

	// Open temp file for reading
	tempFileRead, err := os.Open(tempPath)
	if err != nil {
		return fmt.Errorf("failed to open temp file: %w", err)
	}
	defer tempFileRead.Close()

	if err := om.storage.Put(ctx, ref, tempFileRead, storageMetadata); err != nil {
		return fmt.Errorf("failed to store object: %w", err)
	}

	return nil
}

func (om *objectManager) updateBucketMetricsAfterPut(ctx context.Context, tenantID, bucketName, bucket, key string, size int64, versioningEnabled bool, existingObjBeforeSave *metadata.ObjectMetadata) {
	if om.bucketManager == nil {
		return
	}

	if !versioningEnabled {
		wasVisible := existingObjBeforeSave != nil && !isMetadataDeleteMarker(existingObjBeforeSave)

		if !wasVisible {
			if err := om.bucketManager.IncrementObjectCount(ctx, tenantID, bucketName, size); err != nil {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket_path": bucket,
					"tenant_id":   tenantID,
					"bucket_name": bucketName,
					"key":         key,
					"size":        size,
				}).Warn("Failed to increment bucket object count")
			}
		} else {
			sizeDiff := size - overwrittenInPlace(existingObjBeforeSave)
			if sizeDiff != 0 {
				if err := om.bucketManager.AdjustBucketSize(ctx, tenantID, bucketName, sizeDiff); err != nil {
					logrus.WithError(err).WithFields(logrus.Fields{
						"bucket_path": bucket,
						"key":         key,
						"old_size":    existingObjBeforeSave.Size,
						"new_size":    size,
						"size_diff":   sizeDiff,
					}).Warn("Failed to adjust bucket size on overwrite")
				}
			}
		}
	} else {
		wasVisible := existingObjBeforeSave != nil && !isMetadataDeleteMarker(existingObjBeforeSave)
		if !wasVisible {
			if err := om.bucketManager.IncrementObjectCount(ctx, tenantID, bucketName, size); err != nil {
				logrus.WithError(err).Warn("Failed to increment bucket object count for versioned put")
			}
		} else {
			if err := om.bucketManager.AdjustBucketSize(ctx, tenantID, bucketName, size); err != nil {
				logrus.WithError(err).Warn("Failed to adjust bucket size for additional version")
			}
		}
	}
}

// overwrittenInPlace is the size a write without a version ID frees: that of
// the object it replaces when that object has no version ID either. A version
// kept from before versioning was suspended, or a delete marker, stays.
func overwrittenInPlace(existing *metadata.ObjectMetadata) int64 {
	if existing == nil || existing.VersionID != "" {
		return 0
	}
	return existing.Size
}

func (om *objectManager) updateTenantQuotaAfterPut(ctx context.Context, tenantID, key string, size int64, versioningEnabled bool, existingObjBeforeSave *metadata.ObjectMetadata) {
	if om.authManager == nil || tenantID == "" {
		return
	}

	sizeToAdd := size
	if !versioningEnabled {
		sizeToAdd -= overwrittenInPlace(existingObjBeforeSave)
	}

	logrus.WithFields(logrus.Fields{
		"tenantID": tenantID,
		"key":      key,
		"newSize":  size,
		"existingSize": func() int64 {
			if existingObjBeforeSave != nil {
				return existingObjBeforeSave.Size
			}
			return 0
		}(),
		"sizeToAdd":   sizeToAdd,
		"isNewObject": existingObjBeforeSave == nil,
	}).Debug("Updating tenant storage quota after PutObject")

	var err error
	switch {
	case sizeToAdd > 0:
		err = om.authManager.IncrementTenantStorage(ctx, tenantID, sizeToAdd)
	case sizeToAdd < 0:
		// A smaller object over a larger one gives the difference back.
		err = om.authManager.DecrementTenantStorage(ctx, tenantID, -sizeToAdd)
	}
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"tenant_id": tenantID,
			"size":      sizeToAdd,
		}).Warn("Failed to update tenant storage")
	}
}

// ========== CompleteMultipartUpload Helper Functions (Refactoring for Complexity Reduction) ==========

// validateAndCalculatePartsSize validates parts list and calculates total size
// partRuns are sizes as runs of parts of one size.
func partRuns(sizes []int64) []metadata.PartRun {
	var runs []metadata.PartRun
	for _, size := range sizes {
		if n := len(runs); n > 0 && runs[n-1].Size == size {
			runs[n-1].Count++
			continue
		}
		runs = append(runs, metadata.PartRun{Size: size, Count: 1})
	}
	return runs
}

// validateAndCalculatePartsSize checks the parts an upload is completed with
// and gives their total size and their rows, in order.
func (om *objectManager) validateAndCalculatePartsSize(ctx context.Context, uploadID string, parts []Part) (int64, []*metadata.PartMetadata, error) {
	if len(parts) == 0 {
		return 0, nil, fmt.Errorf("no parts provided")
	}

	// Validate requested order, part metadata, ETags, and storage presence.
	var totalSize int64
	rows := make([]*metadata.PartMetadata, 0, len(parts))
	previousPartNumber := 0
	for _, part := range parts {
		if part.PartNumber <= previousPartNumber {
			return 0, nil, ErrInvalidPartOrder
		}
		previousPartNumber = part.PartNumber

		partMeta, err := om.metadataStore.GetPart(ctx, uploadID, part.PartNumber)
		if err != nil {
			if err == metadata.ErrPartNotFound {
				return 0, nil, ErrInvalidPart
			}
			return 0, nil, fmt.Errorf("failed to get part %d metadata: %w", part.PartNumber, err)
		}
		if part.ETag != "" && strings.Trim(part.ETag, "\"") != strings.Trim(partMeta.ETag, "\"") {
			return 0, nil, ErrInvalidPart
		}
		if part.ChecksumValue != "" && part.ChecksumAlgorithm == partMeta.ChecksumAlgorithm && part.ChecksumValue != partMeta.ChecksumValue {
			return 0, nil, ErrInvalidPart
		}

		exists, err := om.storage.PartExists(ctx, uploadID, part.PartNumber)
		if err != nil {
			return 0, nil, fmt.Errorf("failed to check part %d existence: %w", part.PartNumber, err)
		}
		if !exists {
			return 0, nil, ErrInvalidPart
		}
		totalSize += partMeta.Size
		rows = append(rows, partMeta)
	}

	return totalSize, rows, nil
}

// computeMultipartETag computes the S3-spec ETag for a completed multipart upload.
func (om *objectManager) computeMultipartETag(ctx context.Context, uploadID string, parts []Part) (string, error) {
	var combined []byte
	for _, part := range parts {
		partMeta, err := om.metadataStore.GetPart(ctx, uploadID, part.PartNumber)
		if err != nil {
			return "", fmt.Errorf("failed to get part %d metadata for ETag: %w", part.PartNumber, err)
		}
		etag := strings.Trim(partMeta.ETag, "\"")
		if len(etag) != 32 {
			return "", fmt.Errorf("part %d has invalid ETag %q: expected 32-character MD5 hex, got %d characters", part.PartNumber, etag, len(etag))
		}
		raw, err := hex.DecodeString(etag)
		if err != nil {
			return "", fmt.Errorf("part %d has invalid ETag %q: not valid hex: %w", part.PartNumber, etag, err)
		}
		combined = append(combined, raw...)
	}
	digest := md5.Sum(combined)
	return fmt.Sprintf("%s-%d", hex.EncodeToString(digest[:]), len(parts)), nil
}

// updateMetricsAndCleanupMultipart counts a completed upload as a PUT of its
// object, and removes the upload's parts and its record.
func (om *objectManager) updateMetricsAndCleanupMultipart(ctx context.Context, bucket, uploadID string, completed *Object, existing *metadata.ObjectMetadata, parts []Part, versioned bool) {
	tenantID, bucketName := om.parseBucketPath(bucket)
	om.updateBucketMetricsAfterPut(ctx, tenantID, bucketName, bucket, completed.Key, completed.Size, versioned, existing)
	om.updateTenantQuotaAfterPut(ctx, tenantID, completed.Key, completed.Size, versioned, existing)

	if failed := om.deletePartFiles(ctx, uploadID, partNumbersOf(parts)); failed > 0 {
		logrus.WithFields(logrus.Fields{
			"uploadID": uploadID,
			"parts":    failed,
		}).Warn("Keeping the multipart upload record: its part files are still on disk")
		return
	}

	// What is kept answers the same completion sent again.
	if err := om.metadataStore.FinishMultipartUpload(ctx, uploadID, &metadata.FinishedUpload{
		Bucket:    bucket,
		Key:       completed.Key,
		ETag:      completed.ETag,
		VersionID: completed.VersionID,
		Parts:     PartsDigest(parts),

		ChecksumAlgorithm: completed.ChecksumAlgorithm,
		ChecksumValue:     completed.ChecksumValue,
		ChecksumType:      completed.ChecksumType,
	}); err != nil {
		logrus.WithError(err).Warn("Failed to delete multipart upload state after completion")
		return
	}

	if err := om.storage.DeleteUpload(ctx, uploadID); err != nil {
		logrus.WithError(err).WithField("uploadID", uploadID).Warn("Left the multipart upload directory behind")
	}
}

func (om *objectManager) CheckWriteConditions(ctx context.Context, bucket, key string, headers http.Header) error {
	return om.checkWriteConditions(ctx, bucket, key, headers)
}

// checkWriteConditions holds a write to its If-Match and If-None-Match: the
// object it replaces has to be, or not be, as they say.
func (om *objectManager) checkWriteConditions(ctx context.Context, bucket, key string, headers http.Header) error {
	ifMatch, ifNoneMatch := headers.Get("If-Match"), headers.Get("If-None-Match")
	onlyCreates := ctx.Value(onlyCreatesKey{}) != nil
	if ifMatch == "" && ifNoneMatch == "" && !onlyCreates {
		return nil
	}
	current, err := om.metadataStore.GetObject(ctx, bucket, key)
	if err != nil && !errors.Is(err, metadata.ErrObjectNotFound) {
		return err
	}
	exists := err == nil && current != nil && !isMetadataDeleteMarker(current)
	if onlyCreates && exists {
		return ErrMayOnlyCreate
	}
	if ifNoneMatch != "" && exists && etagMatches(ifNoneMatch, current.ETag) {
		return ErrPreconditionFailed
	}
	if ifMatch != "" {
		if !exists {
			return ErrObjectNotFound
		}
		if !etagMatches(ifMatch, current.ETag) {
			return ErrPreconditionFailed
		}
	}
	return nil
}

// etagMatches reports whether an If-Match or If-None-Match names etag: "*",
// or one of its ETags, quoted or not.
func etagMatches(condition, etag string) bool {
	etag = strings.Trim(etag, `"`)
	for _, candidate := range strings.Split(condition, ",") {
		candidate = strings.Trim(strings.TrimPrefix(strings.TrimSpace(candidate), "W/"), `"`)
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}
