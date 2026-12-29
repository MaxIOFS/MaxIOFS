package cluster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// HABucketHeader is the HTTP header used to pass the full bucket path
// (e.g. "tenant/bucket" or "bucket") on HA fanout requests.
const HABucketHeader = "X-HA-Bucket"
const HAObjectVersionHeader = "X-HA-Version-ID"
const HADeleteMarkerVersionHeader = "X-HA-Delete-Marker-Version-ID"

// HALastModifiedHeader carries the primary's LastModified (unix seconds) on a
// decrypt/re-encrypt transfer, so the replica keeps it. A raw transfer carries
// it in the metadata.
const HALastModifiedHeader = "X-HA-Last-Modified"

// HAWrittenAtHeader carries when the node that took a write wrote it (unix
// nanoseconds): it orders two writes of one second.
const HAWrittenAtHeader = "X-HA-Written-At"

// HAObjectLockHeader marks a legacy replica transfer whose object-lock headers
// are the primary's stored state: the replica keeps them as they are and adds
// no bucket default.
const HAObjectLockHeader = "X-HA-Object-Lock"

// HAObjectAttributesHeader carries, base64 JSON, what a legacy transfer's
// headers cannot: the version's ETag, tags, ACL and restore state.
const HAObjectAttributesHeader = "X-HA-Object-Attributes"

// Raw (ciphertext) replication headers.
const HARawHeader = "X-HA-Raw"
const HARawSidecarHeader = "X-HA-Raw-Sidecar"
const HARawObjectMetaHeader = "X-HA-Raw-Object-Meta"

// setHALastModified attaches the primary's modification timestamp to a legacy
// replica transfer (request or response headers).
func setHALastModified(h http.Header, obj *object.Object) {
	if obj != nil && !obj.LastModified.IsZero() && obj.LastModified.Unix() > 0 {
		h.Set(HALastModifiedHeader, strconv.FormatInt(obj.LastModified.Unix(), 10))
	}
	if obj != nil {
		SetHAWrittenAt(h, obj.WrittenAt)
	}
}

// SetHAWrittenAt attaches when a write was made, when it is known.
func SetHAWrittenAt(h http.Header, writtenAt int64) {
	if writtenAt > 0 {
		h.Set(HAWrittenAtHeader, strconv.FormatInt(writtenAt, 10))
	}
}

// WithHAWrittenAt carries to a replica write the time the sender's headers
// give for it.
func WithHAWrittenAt(ctx context.Context, h http.Header) context.Context {
	if w, err := strconv.ParseInt(h.Get(HAWrittenAtHeader), 10, 64); err == nil && w > 0 {
		return object.WithReplicatedWrittenAt(ctx, w)
	}
	return ctx
}

// SetHAObjectLock forwards the object's retention and legal hold as stored, as
// the raw transfer does. Only what is set is sent: an older replica refuses
// any lock header on a bucket without Object Lock.
func SetHAObjectLock(h http.Header, obj *object.Object) {
	h.Set(HAObjectLockHeader, "true")
	if r := obj.Retention; r != nil {
		h.Set("x-amz-object-lock-mode", r.Mode)
		h.Set("x-amz-object-lock-retain-until-date", r.RetainUntilDate.UTC().Format(time.RFC3339Nano))
	}
	if obj.LegalHold != nil && obj.LegalHold.Status == object.LegalHoldStatusOn {
		h.Set("x-amz-object-lock-legal-hold", object.LegalHoldStatusOn)
	}
}

// SetHAAttributes forwards the attributes of obj a legacy transfer's headers
// do not carry.
func SetHAAttributes(h http.Header, obj *object.Object) {
	if data, err := json.Marshal(object.AttributesOf(obj)); err == nil {
		h.Set(HAObjectAttributesHeader, base64.StdEncoding.EncodeToString(data))
	}
}

// SetHAChecksum sends the object's client checksum (x-amz-checksum-*) with a
// decrypt/re-encrypt transfer, so the replica keeps the same checksum. The
// replica checks the body against it.
func SetHAChecksum(h http.Header, obj *object.Object) {
	// One of the parts' checksums is not of the body: it goes in the attributes.
	if obj == nil || obj.ChecksumAlgorithm == "" || obj.ChecksumValue == "" || obj.ChecksumType == object.ChecksumComposite {
		return
	}
	h.Set("x-amz-checksum-algorithm", obj.ChecksumAlgorithm)
	h.Set("x-amz-checksum-"+strings.ToLower(obj.ChecksumAlgorithm), obj.ChecksumValue)
}

// HALastModifiedFromHeader parses the primary's modification timestamp from a
// legacy replica transfer. Returns false when absent or malformed.
func HALastModifiedFromHeader(h http.Header) (time.Time, bool) {
	v := h.Get(HALastModifiedHeader)
	if v == "" {
		return time.Time{}, false
	}
	ts, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ts <= 0 {
		return time.Time{}, false
	}
	return time.Unix(ts, 0), true
}

// haReplicaKey is the unexported context key that marks a request as an HA replica write.
type haReplicaKey struct{}

// WithHAReplicaContext returns a child context marked as a replica write.
func WithHAReplicaContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, haReplicaKey{}, true)
	ctx = object.WithBypassQuotaEnforcement(ctx)
	return ctx
}

func isHAReplica(ctx context.Context) bool {
	v, _ := ctx.Value(haReplicaKey{}).(bool)
	return v
}

// haRollbackKey marks a Manager call that is undoing a quorum-failed write.
// HAObjectManager checks this to skip re-fanout when deleting the local copy.
type haRollbackKey struct{}

// WithHARollbackContext returns a child context marked as a quorum-failure rollback.
// Used internally to suppress fanout while the wrapper undoes a local write.
func WithHARollbackContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, haRollbackKey{}, true)
}

func isHARollback(ctx context.Context) bool {
	v, _ := ctx.Value(haRollbackKey{}).(bool)
	return v
}

// ReplicaWriteContext marks a write as a copy of another node's object and
// carries what the transfer headers pin: the version ID, the modification
// time, the attributes and, when the sender marks it complete, the object-lock
// state.
func ReplicaWriteContext(ctx context.Context, h http.Header) context.Context {
	ctx = object.WithReplicaCopy(WithHAReplicaContext(ctx))
	if encoded := h.Get(HAObjectAttributesHeader); encoded != "" {
		var a object.ReplicatedAttributes
		if data, err := base64.StdEncoding.DecodeString(encoded); err == nil && json.Unmarshal(data, &a) == nil {
			ctx = object.WithReplicatedAttributes(ctx, a)
		}
	}
	if versionID := h.Get(HAObjectVersionHeader); versionID != "" {
		ctx = object.WithReplicatedVersionID(ctx, versionID)
	}
	if lm, ok := HALastModifiedFromHeader(h); ok {
		ctx = object.WithReplicatedLastModified(ctx, lm)
	}
	ctx = WithHAWrittenAt(ctx, h)
	if h.Get(HAObjectLockHeader) == "true" {
		ctx = object.WithReplicatedObjectLock(ctx)
	}
	if locations := h.Get(HALocationsHeader); locations != "" {
		ctx = object.WithLocations(ctx, strings.Split(locations, ","))
	}
	if gen, err := strconv.ParseInt(h.Get(HALocationsGenHeader), 10, 64); err == nil && gen > 0 {
		ctx = object.WithLocationsGen(ctx, gen)
	}
	return ctx
}

// fanoutResult holds the outcome of a single replica fanout attempt.
type fanoutResult struct {
	nodeID string
	err    error
}

// HAObjectManager wraps object.Manager and adds HA write fanout.
type HAObjectManager struct {
	object.Manager
	mgr *Manager
}

// NewHAObjectManager wraps m with HA write fanout backed by the cluster Manager.
// Returns object.Manager so it is a drop-in replacement.
func NewHAObjectManager(m object.Manager, mgr *Manager) object.Manager {
	return &HAObjectManager{Manager: m, mgr: mgr}
}

// PutObject writes locally then synchronously replicates to the quorum.
// If the cluster cannot satisfy the replication factor, the local write is
// rolled back and ErrClusterDegraded is returned so the caller can emit 503.
func (h *HAObjectManager) PutObject(ctx context.Context, bucket, key string, data io.Reader, headers http.Header) (*object.Object, error) {
	if !h.mgr.IsClusterEnabled() {
		return h.Manager.PutObject(ctx, bucket, key, data, headers)
	}
	sc := headers.Get("x-amz-storage-class")
	if !isHAReplica(ctx) && !isHARollback(ctx) {
		if ok, err := h.mgr.canAcceptWrites(ctx, sc); err == nil && !ok {
			return nil, ErrClusterDegraded
		}
	}
	if isHAReplica(ctx) || isHARollback(ctx) {
		return h.Manager.PutObject(ctx, bucket, key, data, headers)
	}
	p, placed := h.place(ctx, sc)
	if placed {
		ctx = object.WithLocations(ctx, p.holders)
	}
	obj, err := h.Manager.PutObject(ctx, bucket, key, data, headers)
	if err != nil || !placed {
		return obj, err
	}
	if p.parity {
		if err := h.spread(ctx, p, obj); err != nil {
			h.rollbackLocalPut(ctx, bucket, key, obj.VersionID, "PutObject")
			return nil, err
		}
		return obj, nil
	}
	if err := h.replicate(ctx, p, bucket, key, obj.VersionID, obj.LastModified); err != nil {
		h.rollbackLocalPut(ctx, bucket, key, obj.VersionID, "PutObject")
		return nil, err
	}
	h.relieve(ctx, p, bucket, key, obj)
	return obj, nil
}

// DeleteObject deletes locally then synchronously fans the deletion out.
func (h *HAObjectManager) DeleteObject(ctx context.Context, bucket, key string, bypassGovernance bool, versionID ...string) (string, error) {
	if !h.mgr.IsClusterEnabled() {
		return h.Manager.DeleteObject(ctx, bucket, key, bypassGovernance, versionID...)
	}
	written, sc := h.lastWritten(ctx, bucket, key, versionID...)
	if !isHAReplica(ctx) && !isHARollback(ctx) {
		if ok, err := h.mgr.canAcceptWrites(ctx, sc); err == nil && !ok {
			return "", ErrClusterDegraded
		}
	}
	markerID, err := h.Manager.DeleteObject(ctx, bucket, key, bypassGovernance, versionID...)
	if err != nil {
		return "", err
	}
	if !isHARollback(ctx) {
		h.recordObjectDeletionTombstone(ctx, bucket, key, DeletedAfter(written), versionID...)
	}
	if isHAReplica(ctx) || isHARollback(ctx) {
		return markerID, nil
	}
	specificVersionID := ""
	if len(versionID) > 0 {
		specificVersionID = versionID[0]
	}
	if err := h.fanoutDelete(ctx, bucket, key, specificVersionID, markerID, sc); err != nil {
		return markerID, err
	}
	return markerID, nil
}

// lastWritten returns when the version a delete removes, or the current
// object of the key, was written (unix seconds), or 0, and its storage
// class.
func (h *HAObjectManager) lastWritten(ctx context.Context, bucket, key string, versionID ...string) (int64, string) {
	if len(versionID) == 0 || versionID[0] == "" {
		if obj, err := h.Manager.GetObjectMetadata(ctx, bucket, key); err == nil {
			return obj.LastModified.Unix(), obj.StorageClass
		}
		return 0, ""
	}
	versions, err := h.Manager.GetObjectVersions(ctx, bucket, key)
	if err != nil {
		return 0, ""
	}
	for _, v := range versions {
		if v.VersionID == versionID[0] {
			return v.LastModified.Unix(), v.StorageClass
		}
	}
	return 0, ""
}

// versionTime is when a version of key was written, or the zero time.
func (h *HAObjectManager) versionTime(ctx context.Context, bucket, key, versionID string) time.Time {
	versions, err := h.Manager.GetObjectVersions(ctx, bucket, key)
	if err != nil {
		return time.Time{}
	}
	for _, v := range versions {
		if v.VersionID == versionID {
			return v.LastModified
		}
	}
	return time.Time{}
}

func (h *HAObjectManager) recordObjectDeletionTombstone(ctx context.Context, bucket, key string, deletedAt int64, versionID ...string) {
	nodeID, err := h.mgr.GetLocalNodeID(ctx)
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucket, "key": key,
		}).Warn("HA delete: failed to resolve local node for tombstone")
		return
	}

	entityType := EntityTypeObject
	entityID := ObjectTombstoneID(bucket, key)
	if len(versionID) > 0 && versionID[0] != "" {
		entityType = EntityTypeObjectVersion
		entityID = ObjectVersionTombstoneID(bucket, key, versionID[0])
	}
	if err := RecordDeletion(ctx, h.mgr.db, entityType, entityID, nodeID, deletedAt); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucket, "key": key, "entity_type": entityType,
		}).Warn("HA delete: failed to record object tombstone")
	}
}

// CreateMultipartUpload names the upload after this node: its parts,
// completion and abort are made here whichever node they reach (see
// UploadNode).
func (h *HAObjectManager) CreateMultipartUpload(ctx context.Context, bucket, key string, headers http.Header) (*object.MultipartUpload, error) {
	if h.mgr.IsClusterEnabled() {
		localID, err := h.mgr.GetLocalNodeID(ctx)
		if err != nil {
			return nil, fmt.Errorf("get local node ID: %w", err)
		}
		ctx = object.WithUploadOwner(ctx, localID)
	}
	return h.Manager.CreateMultipartUpload(ctx, bucket, key, headers)
}

// CompleteMultipartUpload finalises locally then synchronously replicates the
// assembled object. Quorum failure rolls back the local object and returns
// ErrClusterDegraded.
func (h *HAObjectManager) CompleteMultipartUpload(ctx context.Context, uploadID string, parts []object.Part) (*object.Object, error) {
	if !h.mgr.IsClusterEnabled() {
		return h.Manager.CompleteMultipartUpload(ctx, uploadID, parts)
	}
	if isHAReplica(ctx) || isHARollback(ctx) {
		return h.Manager.CompleteMultipartUpload(ctx, uploadID, parts)
	}
	var sc string
	if uploads, ok := h.Manager.(object.UploadStorageClasser); ok {
		sc, _ = uploads.UploadStorageClass(ctx, uploadID)
	}
	if ok, err := h.mgr.canAcceptWrites(ctx, sc); err == nil && !ok {
		return nil, ErrClusterDegraded
	}
	p, placed := h.place(ctx, sc)
	if placed {
		ctx = object.WithLocations(ctx, p.holders)
	}
	obj, err := h.Manager.CompleteMultipartUpload(ctx, uploadID, parts)
	if err != nil || !placed {
		return obj, err
	}
	if p.parity {
		if err := h.spread(ctx, p, obj); err != nil {
			h.rollbackLocalPut(ctx, obj.Bucket, obj.Key, obj.VersionID, "CompleteMultipartUpload")
			return nil, err
		}
		return obj, nil
	}
	if err := h.replicate(ctx, p, obj.Bucket, obj.Key, obj.VersionID, obj.LastModified); err != nil {
		h.rollbackLocalPut(ctx, obj.Bucket, obj.Key, obj.VersionID, "CompleteMultipartUpload")
		return nil, err
	}
	h.relieve(ctx, p, obj.Bucket, obj.Key, obj)
	return obj, nil
}

// ---------------------------------------------------------------------------

// EncryptExistingObject encrypts this node's stored copy of an object written
// before encryption; every node encrypts its own.
func (h *HAObjectManager) EncryptExistingObject(ctx context.Context, bucket, key string) (converted, skipped int, err error) {
	enc, ok := h.Manager.(interface {
		EncryptExistingObject(ctx context.Context, bucket, key string) (int, int, error)
	})
	if !ok {
		return 0, 0, fmt.Errorf("underlying manager does not encrypt existing objects")
	}
	return enc.EncryptExistingObject(ctx, bucket, key)
}

func (h *HAObjectManager) GetObjectRaw(ctx context.Context, bucket, key, versionID string) (io.ReadCloser, map[string]string, *metadata.ObjectMetadata, error) {
	raw, ok := h.Manager.(object.RawObjectAccessor)
	if !ok {
		return nil, nil, nil, fmt.Errorf("underlying manager does not support raw access")
	}
	return raw.GetObjectRaw(ctx, bucket, key, versionID)
}

func (h *HAObjectManager) PutObjectRaw(ctx context.Context, bucket, key string, data io.Reader, sidecar map[string]string, metaObj *metadata.ObjectMetadata) error {
	raw, ok := h.Manager.(object.RawObjectAccessor)
	if !ok {
		return fmt.Errorf("underlying manager does not support raw access")
	}
	return raw.PutObjectRaw(ctx, bucket, key, data, sidecar, metaObj)
}

func (h *HAObjectManager) CanReplicateRaw(sidecar map[string]string) bool {
	raw, ok := h.Manager.(object.RawObjectAccessor)
	if !ok {
		return false
	}
	return raw.CanReplicateRaw(sidecar)
}

// rollbackLocalPut deletes the just-written local copy after a quorum failure.
// Non-versioned overwrites cannot be safely rolled back here because DeleteObject
// would delete the current key without restoring the previous bytes. The write
// was never acknowledged, so the retention and legal hold it set do not block
// the delete.
func (h *HAObjectManager) rollbackLocalPut(ctx context.Context, bucket, key, versionID, op string) {
	if versionID == "" {
		logrus.WithFields(logrus.Fields{
			"op": op, "bucket": bucket, "key": key,
		}).Warn("HA quorum rollback skipped for non-versioned write; preserving local object")
		return
	}
	rbCtx := object.WithWriteRollback(WithHARollbackContext(ctx))
	if _, err := h.Manager.DeleteObject(rbCtx, bucket, key, true, versionID); err != nil {
		logrus.WithFields(logrus.Fields{
			"op": op, "bucket": bucket, "key": key, "version_id": versionID,
		}).WithError(err).Error("HA quorum rollback: failed to delete local copy")
	}
}

// RequiredReplicaAcks is how many peers must confirm a write: half of the
// factor's copies, rounded up, hold it, and the local copy is one of them. A
// factor of 2 is a mirror that keeps accepting writes while its peer is down;
// a factor of 3 needs one of its two peers. A peer that misses a write is
// caught up when it is back (see noteMissedWrites).
func RequiredReplicaAcks(factor int) int {
	if factor <= 1 {
		return 0
	}
	return (factor+1)/2 - 1
}

// deleteTargets are the nodes the delete of a write of storage class sc made
// here goes to: every other healthy node, as every node holds the entry, of
// which enough confirm for the quorum of the write's class. A node neither
// healthy nor dead misses the delete made at deleted, and is recorded as
// such.
func (h *HAObjectManager) deleteTargets(ctx context.Context, deleted time.Time, sc string) ([]*Node, int, bool) {
	if !h.mgr.IsClusterEnabled() {
		return nil, 0, false
	}
	factor, err := h.mgr.quorumFactor(ctx, sc)
	if err != nil {
		return nil, 0, false
	}
	localID, err := h.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return nil, 0, false
	}
	healthy, err := h.mgr.GetHealthyNodes(ctx)
	if err != nil {
		return nil, 0, false
	}
	h.mgr.noteMissedWrites(ctx, localID, deleted)
	var targets []*Node
	for _, n := range healthy {
		if n.ID != localID {
			targets = append(targets, n)
		}
	}
	if len(targets) == 0 {
		return nil, 0, false
	}
	return targets, RequiredReplicaAcks(factor), true
}

// sendObjectVersion copies one version of key — the latest when versionID is
// empty — to node n: the stored ciphertext when n can decrypt it, otherwise the
// plaintext with every field the receiver keeps.
func sendObjectVersion(ctx context.Context, client *ProxyClient, objects object.Manager, n *Node, localID, bucket, key, versionID string) error {
	return sendVersionCopy(ctx, client, objects, n, localID, bucket, key, versionID, nil)
}

// newLocations are the locations a copy carries in place of those of its
// write here, and the number of their change.
type newLocations struct {
	gen       int64
	locations []string
}

// sendNamingCopy copies one version of key to node n with locations that name
// it, numbered gen: n stores the data as one of its holders.
func sendNamingCopy(ctx context.Context, client *ProxyClient, objects object.Manager, n *Node, localID, bucket, key, versionID string, gen int64, locations []string) error {
	return sendVersionCopy(ctx, client, objects, n, localID, bucket, key, versionID, &newLocations{gen: gen, locations: locations})
}

func sendVersionCopy(ctx context.Context, client *ProxyClient, objects object.Manager, n *Node, localID, bucket, key, versionID string, as *newLocations) error {
	if raw, ok := objects.(object.RawObjectAccessor); ok {
		if sent, err := sendRawReplica(ctx, client, raw, n, localID, bucket, key, versionID, as); sent {
			return err
		}
		// Not eligible (plaintext/legacy/local-KEK object) or the replica
		// declined raw — fall through to the legacy path.
	}

	// RACE-04: pin the re-read to the version that was just written.
	// Without versionID, a concurrent PutObject could have created a newer
	// version by now, and we would replicate the wrong data.
	var obj *object.Object
	var reader io.ReadCloser
	var readErr error
	if versionID != "" {
		obj, reader, readErr = objects.GetObject(ctx, bucket, key, versionID)
	} else {
		obj, reader, readErr = objects.GetObject(ctx, bucket, key)
	}
	if readErr != nil {
		return fmt.Errorf("re-read for fanout: %w", readErr)
	}
	defer reader.Close()
	return sendCopyOf(ctx, client, n, localID, bucket, key, obj, reader, as)
}

// wholeCopyHeaders are the headers that carry a whole copy of obj and every field
// its receiver keeps.
func wholeCopyHeaders(bucket string, obj *object.Object) http.Header {
	h := http.Header{}
	h.Set("X-MaxIOFS-HA-Replica", "true")
	h.Set(HABucketHeader, bucket)
	if obj.VersionID != "" {
		h.Set(HAObjectVersionHeader, obj.VersionID)
	}
	setHALastModified(h, obj)
	SetHAChecksum(h, obj)
	SetHAObjectLock(h, obj)
	SetHAAttributes(h, obj)
	SetHALocations(h, obj)
	h.Set("Content-Type", obj.ContentType)
	obj.SetStoredHeaders(h)
	if obj.StorageClass != "" {
		h.Set("x-amz-storage-class", obj.StorageClass)
	}
	for k, v := range obj.Metadata {
		h.Set("x-amz-meta-"+k, v)
	}
	return h
}

// sendCopyOf sends n a whole copy of obj whose data reader gives, with the
// locations as names when set.
func sendCopyOf(ctx context.Context, client *ProxyClient, n *Node, localID, bucket, key string, obj *object.Object, reader io.Reader, as *newLocations) error {
	if as != nil {
		named := *obj
		named.Locations, named.LocationsGen = as.locations, as.gen
		obj = &named
	}
	url := fmt.Sprintf("%s/api/internal/cluster/ha/objects/%s", n.Endpoint, escapeHAObjectKey(key))
	req, err := client.CreateAuthenticatedRequest(ctx, "PUT", url, reader, localID, n.NodeToken)
	if err != nil {
		return err
	}
	for k, v := range wholeCopyHeaders(bucket, obj) {
		req.Header[k] = v
	}
	req.ContentLength = obj.Size

	resp, err := client.DoAuthenticatedRequest(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// sendRawReplica sends the ciphertext of the pinned version to one replica.
// sent=false with no error: the object cannot go raw, or the replica declined
// (412); the caller falls back to decrypt/re-encrypt. sent=true: err is the
// node's result.
func sendRawReplica(ctx context.Context, client *ProxyClient, raw object.RawObjectAccessor, n *Node, localID, bucket, key, versionID string, as *newLocations) (sent bool, err error) {
	reader, sidecar, metaObj, readErr := raw.GetObjectRaw(ctx, bucket, key, versionID)
	if readErr != nil {
		// Let the legacy path surface the read error consistently.
		return false, nil
	}
	defer reader.Close()
	if as != nil {
		metaObj.Locations, metaObj.LocationsGen = as.locations, as.gen
	}

	if !raw.CanReplicateRaw(sidecar) {
		return false, nil
	}

	size, _ := strconv.ParseInt(sidecar["size"], 10, 64)
	status, err := sendStoredBytes(ctx, client, n, localID, bucket, key, reader, sidecar, metaObj, size)
	if err != nil {
		return true, err
	}
	if status == http.StatusPreconditionFailed {
		// Replica cannot decrypt this KEK version (should not happen once the
		// join distributed the cluster keys) — fall back to legacy transfer.
		return false, nil
	}
	if status < 200 || status >= 300 {
		return true, fmt.Errorf("raw replica status %d", status)
	}
	return true, nil
}

// sendStoredBytes sends n a whole copy whose bytes reader gives as stored,
// size of them when known, with their sidecar and entry; it gives the status
// n answers.
func sendStoredBytes(ctx context.Context, client *ProxyClient, n *Node, localID, bucket, key string, reader io.Reader,
	sidecar map[string]string, metaObj *metadata.ObjectMetadata, size int64) (int, error) {
	sidecarJSON, err := json.Marshal(sidecar)
	if err != nil {
		return 0, err
	}
	metaJSON, err := json.Marshal(metaObj)
	if err != nil {
		return 0, err
	}

	url := fmt.Sprintf("%s/api/internal/cluster/ha/objects/%s", n.Endpoint, escapeHAObjectKey(key))
	// The sidecar's etag is the MD5 of the bytes on disk, which is exactly what
	// is being streamed — the digest costs nothing and the peer can check it.
	var req *http.Request
	if etag := sidecar["etag"]; etag != "" {
		req, err = client.CreateAuthenticatedRequestWithDigest(ctx, "PUT", url, reader, localID, n.NodeToken, "md5:"+etag)
	} else {
		req, err = client.CreateAuthenticatedRequest(ctx, "PUT", url, reader, localID, n.NodeToken)
	}
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-MaxIOFS-HA-Replica", "true")
	req.Header.Set(HABucketHeader, bucket)
	req.Header.Set(HARawHeader, "true")
	req.Header.Set(HARawSidecarHeader, base64.StdEncoding.EncodeToString(sidecarJSON))
	req.Header.Set(HARawObjectMetaHeader, base64.StdEncoding.EncodeToString(metaJSON))
	if size > 0 {
		req.ContentLength = size
	}

	resp, err := client.DoAuthenticatedRequest(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// sendStoredCopyOf sends n a whole copy of obj, encrypted with a customer
// key, whose bytes as stored data gives, naming the locations as.
func sendStoredCopyOf(ctx context.Context, client *ProxyClient, n *Node, localID, bucket, key string, obj *object.Object, data io.Reader, as *newLocations) error {
	named := *obj
	named.ECData, named.ECParity, named.ECBlock = 0, 0, 0
	if as != nil {
		named.Locations, named.LocationsGen = as.locations, as.gen
	}
	sidecar, entry := object.StoredCopy(&named)
	status, err := sendStoredBytes(ctx, client, n, localID, bucket, key, data, sidecar, entry, object.CutSize(&named))
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("stored copy status %d", status)
	}
	return nil
}

// fanoutDelete replicates a delete made here of a write of storage class sc
// to every other healthy node, and returns ErrClusterDegraded when fewer than
// the quorum confirm.
func (h *HAObjectManager) fanoutDelete(ctx context.Context, bucket, key, specificVersionID, deleteMarkerVersionID, sc string) error {
	deleted := time.Now()
	targets, needed, ok := h.deleteTargets(ctx, deleted, sc)
	if !ok {
		return nil
	}
	localID, _ := h.mgr.GetLocalNodeID(ctx)
	client := NewProxyClient(h.mgr.GetTLSConfig())
	ch := make(chan fanoutResult, len(targets))
	// A delete marker is sent with its time, so every node holds it alike.
	var markedAt time.Time
	if deleteMarkerVersionID != "" {
		markedAt = h.versionTime(ctx, bucket, key, deleteMarkerVersionID)
	}

	for _, node := range targets {
		go func(n *Node) {
			ch <- fanoutResult{n.ID, sendHADelete(ctx, client, n, localID, bucket, key, specificVersionID, deleteMarkerVersionID, markedAt)}
		}(node)
	}

	return h.collectAndCheckQuorum(ctx, ch, len(targets), needed, deleted, "DELETE", bucket, key)
}

// sendHADelete replays a delete on node n: one version when specificVersionID
// is set, otherwise the key, with deleteMarkerVersionID pinning the marker a
// versioned bucket creates and markedAt, when known, its time.
func sendHADelete(ctx context.Context, client *ProxyClient, n *Node, localID, bucket, key, specificVersionID, deleteMarkerVersionID string, markedAt time.Time) error {
	url := fmt.Sprintf("%s/api/internal/cluster/ha/objects/%s", n.Endpoint, escapeHAObjectKey(key))
	req, err := client.CreateAuthenticatedRequest(ctx, "DELETE", url, nil, localID, n.NodeToken)
	if err != nil {
		return err
	}
	req.Header.Set("X-MaxIOFS-HA-Replica", "true")
	req.Header.Set(HABucketHeader, bucket)
	if specificVersionID != "" {
		req.Header.Set(HAObjectVersionHeader, specificVersionID)
		// A delete of the null version says when it was made: the node keeps
		// a null version written after it.
		if specificVersionID == metadata.NullVersionID && !markedAt.IsZero() && markedAt.Unix() > 0 {
			req.Header.Set(HALastModifiedHeader, strconv.FormatInt(markedAt.Unix(), 10))
		}
	}
	if deleteMarkerVersionID != "" {
		req.Header.Set(HADeleteMarkerVersionHeader, deleteMarkerVersionID)
		if !markedAt.IsZero() && markedAt.Unix() > 0 {
			req.Header.Set(HALastModifiedHeader, strconv.FormatInt(markedAt.Unix(), 10))
			SetHAWrittenAt(req.Header, markedAt.UnixNano())
		}
	}
	resp, err := client.DoAuthenticatedRequest(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusConflict:
		// The node holds the object under a retention or a legal hold.
		logrus.WithFields(logrus.Fields{"node_id": n.ID, "bucket": bucket, "key": key}).
			Warn("HA: a node refused a delete: the object's lock keeps it there")
		return nil
	}
	return fmt.Errorf("status %d", resp.StatusCode)
}

// collectAndCheckQuorum drains all fanout results, marks failed nodes
// unavailable and as having missed the write made at modified, and returns
// ErrClusterDegraded when successes < needed.
func (h *HAObjectManager) collectAndCheckQuorum(ctx context.Context, ch <-chan fanoutResult, total, needed int, modified time.Time, op, bucket, key string) error {
	success := 0
	for i := 0; i < total; i++ {
		r := <-ch
		if r.err == nil {
			success++
			continue
		}
		logrus.WithFields(logrus.Fields{
			"node_id": r.nodeID, "op": op, "bucket": bucket, "key": key,
		}).WithError(r.err).Warn("HA fanout failed — marking node unavailable")
		h.mgr.markNodeUnavailable(ctx, r.nodeID, "HA fanout "+op)
		h.mgr.noteMissedWrites(ctx, "", modified, r.nodeID)
	}
	if success < needed {
		logrus.WithFields(logrus.Fields{
			"op": op, "bucket": bucket, "key": key,
			"needed": needed, "got": success,
		}).Error("HA quorum not reached — failing write")
		return ErrClusterDegraded
	}
	return nil
}

// HAMetadataOp describes a metadata-only operation to replay on replica nodes.
type HAMetadataOp struct {
	Op        string          `json:"op"`
	Key       string          `json:"key"`
	VersionID string          `json:"version_id,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	// BypassGovernance carries a retention change made bypassing GOVERNANCE.
	BypassGovernance bool `json:"bypass_governance,omitempty"`
}

// fanoutMetadata delivers a metadata-only change to every other live node
// before the request returns, so a client's successive changes arrive in
// order. A node that is not healthy, that fails, or that still has changes
// waiting gets the change queued behind them instead; the queue is delivered
// in order when the node is caught up.
func (h *HAObjectManager) fanoutMetadata(ctx context.Context, bucket string, op HAMetadataOp) {
	if !h.mgr.IsClusterEnabled() {
		return
	}
	localID, err := h.mgr.GetLocalNodeID(ctx)
	if err != nil {
		return
	}
	nodes, err := h.mgr.ListNodes(ctx)
	if err != nil {
		logrus.WithError(err).Error("HA metadata fanout: cannot list nodes; replicas may diverge")
		return
	}
	body, err := json.Marshal(op)
	if err != nil {
		logrus.WithError(err).Warn("HA metadata fanout: failed to marshal op")
		return
	}

	client := NewProxyClient(h.mgr.GetTLSConfig())
	var wg sync.WaitGroup
	for _, n := range nodes {
		if n.ID == localID || n.HealthStatus == HealthStatusDead {
			continue
		}
		if !n.InService() || h.mgr.hasQueuedMetadataOps(ctx, n.ID) {
			h.mgr.queueMetadataOp(ctx, n.ID, bucket, body)
			continue
		}
		wg.Add(1)
		go func(n *Node) {
			defer wg.Done()
			err := sendMetadataOp(ctx, client, n, localID, bucket, body)
			switch {
			case err == nil:
			case errors.Is(err, errMetadataOpRefused):
				logrus.WithError(err).WithFields(logrus.Fields{
					"node_id": n.ID, "op": op.Op, "bucket": bucket, "key": op.Key,
				}).Error("HA metadata fanout: a replica refused the change")
			default:
				logrus.WithError(err).WithFields(logrus.Fields{
					"node_id": n.ID, "op": op.Op, "bucket": bucket, "key": op.Key,
				}).Warn("HA metadata fanout: queued for a replica that did not take it")
				h.mgr.queueMetadataOp(ctx, n.ID, bucket, body)
			}
		}(n)
	}
	wg.Wait()
}

// UpdateObjectMetadata fans out user-metadata updates.
func (h *HAObjectManager) UpdateObjectMetadata(ctx context.Context, bucket, key string, metadata map[string]string) error {
	if err := h.Manager.UpdateObjectMetadata(ctx, bucket, key, metadata); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		data, err := json.Marshal(metadata)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal metadata, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "update-metadata", Key: key, Data: data})
		}
	}
	return nil
}

// SetObjectTagging fans out tag writes.
func (h *HAObjectManager) SetObjectTagging(ctx context.Context, bucket, key string, tags *object.TagSet, versionID ...string) error {
	if err := h.Manager.SetObjectTagging(ctx, bucket, key, tags, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		data, err := json.Marshal(tags)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal tags, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "set-tagging", Key: key, VersionID: vid, Data: data})
		}
	}
	return nil
}

// DeleteObjectTagging fans out tag deletions.
func (h *HAObjectManager) DeleteObjectTagging(ctx context.Context, bucket, key string, versionID ...string) error {
	if err := h.Manager.DeleteObjectTagging(ctx, bucket, key, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "delete-tagging", Key: key, VersionID: vid})
	}
	return nil
}

// SetObjectACL fans out ACL writes.
func (h *HAObjectManager) SetObjectACL(ctx context.Context, bucket, key string, acl *object.ACL, versionID ...string) error {
	if err := h.Manager.SetObjectACL(ctx, bucket, key, acl, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		data, err := json.Marshal(acl)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal ACL, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "set-acl", Key: key, VersionID: vid, Data: data})
		}
	}
	return nil
}

// SetObjectRetention fans out retention config writes.
func (h *HAObjectManager) SetObjectRetention(ctx context.Context, bucket, key string, config *object.RetentionConfig, versionID ...string) error {
	if err := h.Manager.SetObjectRetention(ctx, bucket, key, config, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		data, err := json.Marshal(config)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal retention config, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "set-retention", Key: key, VersionID: vid, Data: data,
				BypassGovernance: object.BypassesGovernance(ctx)})
		}
	}
	return nil
}

// SetObjectLegalHold fans out legal-hold writes.
func (h *HAObjectManager) SetObjectLegalHold(ctx context.Context, bucket, key string, config *object.LegalHoldConfig, versionID ...string) error {
	if err := h.Manager.SetObjectLegalHold(ctx, bucket, key, config, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		data, err := json.Marshal(config)
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal legal-hold config, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "set-legal-hold", Key: key, VersionID: vid, Data: data})
		}
	}
	return nil
}

// SetRestoreStatus fans out restore-status writes.
func (h *HAObjectManager) SetRestoreStatus(ctx context.Context, bucket, key string, status string, expiresAt *time.Time, versionID ...string) error {
	if err := h.Manager.SetRestoreStatus(ctx, bucket, key, status, expiresAt, versionID...); err != nil {
		return err
	}
	if !isHAReplica(ctx) {
		vid := ""
		if len(versionID) > 0 {
			vid = versionID[0]
		}
		type payload struct {
			Status    string     `json:"status"`
			ExpiresAt *time.Time `json:"expires_at,omitempty"`
		}
		data, err := json.Marshal(payload{Status: status, ExpiresAt: expiresAt})
		if err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{"bucket": bucket, "key": key}).Warn("HA fanout: failed to marshal restore status, skipping replica sync")
		} else {
			h.fanoutMetadata(ctx, bucket, HAMetadataOp{Op: "set-restore-status", Key: key, VersionID: vid, Data: data})
		}
	}
	return nil
}
