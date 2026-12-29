package s3compat

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// Object Lock XML structures
type ObjectLockConfiguration struct {
	XMLName           xml.Name        `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ObjectLockConfiguration"`
	ObjectLockEnabled string          `xml:"ObjectLockEnabled"`
	Rule              *ObjectLockRule `xml:"Rule,omitempty"`
}

type ObjectLockRule struct {
	DefaultRetention *DefaultRetention `xml:"DefaultRetention"`
}

type DefaultRetention struct {
	Mode  string `xml:"Mode"`
	Days  int    `xml:"Days,omitempty"`
	Years int    `xml:"Years,omitempty"`
}

type ObjectRetention struct {
	XMLName         xml.Name `xml:"Retention"`
	Mode            string   `xml:"Mode"`
	RetainUntilDate s3Time   `xml:"RetainUntilDate"`
}

type ObjectLegalHold struct {
	XMLName xml.Name `xml:"LegalHold"`
	Status  string   `xml:"Status"`
}

// GetObjectRetention retrieves the object retention configuration
func (h *Handler) GetObjectRetention(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: GetObjectRetention")

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionGetObjectRetention) ||
		!h.requireObjectLockBucket(w, r, bucketName) {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")
	retention, err := h.objectManager.GetObjectRetention(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		if err == object.ErrNoRetentionConfiguration {
			h.writeError(w, "NoSuchObjectLockConfiguration", "The specified object does not have a retention configuration", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	if retention == nil {
		h.writeError(w, "NoSuchObjectLockConfiguration", "The specified object does not have a retention configuration", objectKey, r)
		return
	}

	xmlRetention := ObjectRetention{
		Mode:            retention.Mode,
		RetainUntilDate: s3Time(retention.RetainUntilDate),
	}

	h.writeXMLResponse(w, http.StatusOK, xmlRetention)
}

// PutObjectRetention sets the object retention configuration
func (h *Handler) PutObjectRetention(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: PutObjectRetention")

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionPutObjectRetention) ||
		!h.requireObjectLockBucket(w, r, bucketName) {
		return
	}
	retention, ok := h.retentionAsked(w, r, objectKey)
	if !ok {
		return
	}

	ctx := r.Context()
	if r.Header.Get("x-amz-bypass-governance-retention") == "true" {
		user, userExists := auth.GetUserFromContext(ctx)
		if err := h.validateBypassGovernance(ctx, user, userExists, h.resolveBucketTenantID(r, bucketName), bucketName, objectKey); err != nil {
			h.writeError(w, "AccessDenied", err.Error(), objectKey, r)
			return
		}
		ctx = object.WithBypassGovernance(ctx)
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")
	// Set the retention, targeting a specific version if versionId is provided
	if err := h.objectManager.SetObjectRetention(ctx, bucketPath, objectKey, retention, versionID); err != nil {
		h.writeObjectLockError(w, r, err, objectKey)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// retentionAsked is the retention a PutObjectRetention sets: a mode and a
// date to come. False when it answered one that is not valid.
func (h *Handler) retentionAsked(w http.ResponseWriter, r *http.Request, objectKey string) (*object.RetentionConfig, bool) {
	defer r.Body.Close()
	var asked ObjectRetention
	err := decodeS3ControlXML(w, r, &asked)
	until := time.Time(asked.RetainUntilDate)
	if err != nil || (asked.Mode != "GOVERNANCE" && asked.Mode != "COMPLIANCE") || until.IsZero() {
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return nil, false
	}
	if until.Before(time.Now()) {
		h.writeError(w, "InvalidArgument", "Retain until date must be in the future", objectKey, r)
		return nil, false
	}
	return &object.RetentionConfig{Mode: asked.Mode, RetainUntilDate: until}, true
}

// writeObjectLockError answers a retention or a legal hold that could not be
// set.
func (h *Handler) writeObjectLockError(w http.ResponseWriter, r *http.Request, err error, objectKey string) {
	switch {
	case errors.Is(err, object.ErrObjectNotFound):
		h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
	case errors.Is(err, object.ErrDeleteMarkerNotLockable):
		h.writeError(w, "MethodNotAllowed", "The specified method is not allowed against this resource", objectKey, r)
	case errors.Is(err, object.ErrCannotShortenCompliance):
		h.writeError(w, "AccessDenied", "A COMPLIANCE retention in force can only be extended", objectKey, r)
	case errors.Is(err, object.ErrCannotShortenGovernance):
		h.writeError(w, "AccessDenied", "A GOVERNANCE retention in force is shortened or removed only bypassing it", objectKey, r)
	default:
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
	}
}

// GetObjectLegalHold retrieves the object legal hold status
func (h *Handler) GetObjectLegalHold(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: GetObjectLegalHold")

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionGetObjectLegalHold) ||
		!h.requireObjectLockBucket(w, r, bucketName) {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")
	legalHold, err := h.objectManager.GetObjectLegalHold(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	status := "OFF"
	if legalHold != nil && legalHold.Status == "ON" {
		status = "ON"
	}

	xmlLegalHold := ObjectLegalHold{
		Status: status,
	}

	h.writeXMLResponse(w, http.StatusOK, xmlLegalHold)
}

// PutObjectLegalHold sets the object legal hold status
func (h *Handler) PutObjectLegalHold(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: PutObjectLegalHold")

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionPutObjectLegalHold) ||
		!h.requireObjectLockBucket(w, r, bucketName) {
		return
	}

	// Parse the XML legal hold configuration
	var xmlLegalHold ObjectLegalHold
	if err := decodeS3ControlXML(w, r, &xmlLegalHold); err != nil {
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return
	}
	defer r.Body.Close()

	// Validate status
	if xmlLegalHold.Status != "ON" && xmlLegalHold.Status != "OFF" {
		h.writeError(w, "InvalidArgument", "Invalid legal hold status. Must be ON or OFF", objectKey, r)
		return
	}

	// Convert to internal structure
	legalHold := &object.LegalHoldConfig{
		Status: xmlLegalHold.Status,
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")
	// Set the legal hold, targeting a specific version if versionId is provided
	if err := h.objectManager.SetObjectLegalHold(r.Context(), bucketPath, objectKey, legalHold, versionID); err != nil {
		h.writeObjectLockError(w, r, err, objectKey)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// requireObjectLockBucket answers the request unless its bucket has Object Lock:
// only such a bucket keeps a retention or a legal hold.
func (h *Handler) requireObjectLockBucket(w http.ResponseWriter, r *http.Request, bucketName string) bool {
	bkt, err := h.bucketManager.GetBucketInfo(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName)
	if err != nil {
		h.writeBucketError(w, r, bucketName, err)
		return false
	}
	if bkt.ObjectLock == nil || !bkt.ObjectLock.ObjectLockEnabled {
		h.writeError(w, "InvalidRequest", "Bucket is missing Object Lock Configuration", bucketName, r)
		return false
	}
	return true
}

// Object Tagging XML structures
type Tagging struct {
	XMLName xml.Name `xml:"Tagging"`
	TagSet  TagSet   `xml:"TagSet"`
}

type TagSet struct {
	Tags []Tag `xml:"Tag"`
}

func (t Tagging) objectTags() *object.TagSet {
	tags := &object.TagSet{Tags: make([]object.Tag, len(t.TagSet.Tags))}
	for i, tag := range t.TagSet.Tags {
		tags.Tags[i] = object.Tag{Key: tag.Key, Value: tag.Value}
	}
	return tags
}

type Tag struct {
	Key   string `xml:"Key"`
	Value string `xml:"Value"`
}

// getObjectAttributesResponse is the AWS XML response for GetObjectAttributes.
type getObjectAttributesResponse struct {
	XMLName      xml.Name               `xml:"GetObjectAttributesResponse"`
	ETag         string                 `xml:"ETag,omitempty"`
	StorageClass string                 `xml:"StorageClass,omitempty"`
	ObjectSize   *int64                 `xml:"ObjectSize,omitempty"`
	Checksum     *objectChecksum        `xml:"Checksum,omitempty"`
	ObjectParts  *objectAttributesParts `xml:"ObjectParts,omitempty"`
}

// objectChecksum is the checksum of an object and its type.
type objectChecksum struct {
	Checksums
	ChecksumType string `xml:"ChecksumType"`
}

// Checksums are the checksum elements of S3's XML: the one of the algorithm
// used is there.
type Checksums struct {
	ChecksumCRC32     string `xml:"ChecksumCRC32,omitempty"`
	ChecksumCRC32C    string `xml:"ChecksumCRC32C,omitempty"`
	ChecksumSHA1      string `xml:"ChecksumSHA1,omitempty"`
	ChecksumSHA256    string `xml:"ChecksumSHA256,omitempty"`
	ChecksumCRC64NVME string `xml:"ChecksumCRC64NVME,omitempty"`
}

type objectAttributesParts struct {
	IsTruncated          bool                   `xml:"IsTruncated"`
	MaxParts             int                    `xml:"MaxParts"`
	NextPartNumberMarker int                    `xml:"NextPartNumberMarker"`
	PartNumberMarker     int                    `xml:"PartNumberMarker"`
	PartsCount           int                    `xml:"PartsCount"`
	Parts                []objectAttributesPart `xml:"Part,omitempty"`
}

type objectAttributesPart struct {
	PartNumber int   `xml:"PartNumber"`
	Size       int64 `xml:"Size"`
	Checksums
}

// field is the element of an algorithm, nil for one S3 does not have.
func (c *Checksums) field(algorithm string) *string {
	return map[string]*string{
		"CRC32":     &c.ChecksumCRC32,
		"CRC32C":    &c.ChecksumCRC32C,
		"SHA1":      &c.ChecksumSHA1,
		"SHA256":    &c.ChecksumSHA256,
		"CRC64NVME": &c.ChecksumCRC64NVME,
	}[strings.ToUpper(algorithm)]
}

// given is the checksum c holds, "" when none.
func (c *Checksums) given() (algorithm, value string) {
	for _, algorithm := range []string{"CRC32", "CRC32C", "CRC64NVME", "SHA1", "SHA256"} {
		if v := *c.field(algorithm); v != "" {
			return algorithm, v
		}
	}
	return "", ""
}

func checksumsOf(algorithm, value string) Checksums {
	var c Checksums
	if field := c.field(algorithm); field != nil {
		*field = value
	}
	return c
}

// checksumTypeOf is the type of the checksum of obj.
func checksumTypeOf(obj *object.Object) string {
	return cmp.Or(obj.ChecksumType, object.ChecksumFullObject)
}

// GetObjectAttributes returns object metadata without downloading the object body.
// The caller specifies which attributes are needed via x-amz-object-attributes header.
func (h *Handler) GetObjectAttributes(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, r.Body) //nolint:errcheck
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := getObjectKey(r)
	bucketPath := h.getBucketPath(r, bucketName)

	if !h.requireObjectS3Action(w, r, bucketName, objectKey, auth.ActionGetObject) {
		return
	}

	customerKey, ok := h.customerKey(w, r, objectKeyHeaders, objectKey)
	if !ok {
		return
	}
	// Optional versionId
	versionID := r.URL.Query().Get("versionId")

	var obj *object.Object
	var err error
	obj, err = h.objectManager.GetObjectMetadata(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if errors.Is(err, object.ErrObjectNotFound) {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}
	if h.writeCustomerKeyError(w, r, objectKey, object.CheckCustomerKey(obj, customerKey)) {
		return
	}
	marker, maxParts, refusal := partsPage(url.Values{
		"part-number-marker": r.Header.Values("x-amz-part-number-marker"), "max-parts": r.Header.Values("x-amz-max-parts")})
	if refusal != "" {
		h.writeError(w, "InvalidArgument", refusal, objectKey, r)
		return
	}
	resp := objectAttributesOf(obj, strings.Join(r.Header.Values("x-amz-object-attributes"), ","))
	if resp.ObjectParts != nil {
		resp.ObjectParts.page(obj, marker, maxParts)
	}

	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Last-Modified", obj.LastModified.UTC().Format(http.TimeFormat))
	if obj.VersionID != "" {
		w.Header().Set("x-amz-version-id", obj.VersionID)
	}
	if obj.SSEAlgorithm != "" {
		w.Header().Set("x-amz-server-side-encryption", obj.SSEAlgorithm)
	}
	w.WriteHeader(http.StatusOK)
	xml.NewEncoder(w).Encode(resp) //nolint:errcheck
}

// objectAttributesOf is the attributes of obj asked for, a comma-separated
// list: ETag, StorageClass, ObjectSize, Checksum, ObjectParts.
func objectAttributesOf(obj *object.Object, asked string) getObjectAttributesResponse {
	requested := make(map[string]bool)
	for _, attr := range strings.Split(asked, ",") {
		requested[strings.TrimSpace(attr)] = true
	}
	resp := getObjectAttributesResponse{}
	if requested["ETag"] {
		resp.ETag = obj.ETag
	}
	if requested["StorageClass"] {
		resp.StorageClass = obj.StorageClass
	}
	if requested["ObjectSize"] {
		size := obj.Size
		resp.ObjectSize = &size
	}
	if requested["Checksum"] {
		resp.Checksum = checksumAttributeOf(obj)
	}
	if count := partsCountOf(obj.ETag); requested["ObjectParts"] && count > 0 {
		resp.ObjectParts = &objectAttributesParts{PartsCount: count}
	}
	return resp
}

// checksumAttributeOf is the checksum obj was written with, nil when none.
func checksumAttributeOf(obj *object.Object) *objectChecksum {
	if obj.ChecksumAlgorithm == "" || obj.ChecksumValue == "" {
		return nil
	}
	return &objectChecksum{Checksums: checksumsOf(obj.ChecksumAlgorithm, obj.ChecksumValue), ChecksumType: checksumTypeOf(obj)}
}

// page fills in the parts of obj after marker, maxParts at most. As in AWS,
// only the count is given of an object whose parts have no checksum.
func (p *objectAttributesParts) page(obj *object.Object, marker, maxParts int) {
	p.PartNumberMarker, p.MaxParts = marker, maxParts
	if obj.PartChecksum(1) == "" {
		return
	}
	number := 0
	for _, run := range obj.Parts {
		for range run.Count {
			number++
			if number <= marker {
				continue
			}
			if len(p.Parts) == maxParts {
				p.IsTruncated = true
				return
			}
			p.Parts = append(p.Parts, objectAttributesPart{PartNumber: number, Size: run.Size,
				Checksums: checksumsOf(obj.ChecksumAlgorithm, obj.PartChecksum(number))})
			p.NextPartNumberMarker = number
		}
	}
}

// partsCountOf is the number of parts of an object written in parts, from its
// ETag, <md5>-<N>; 0 for one written whole.
func partsCountOf(etag string) int {
	idx := strings.LastIndex(etag, "-")
	if idx < 0 {
		return 0
	}
	count, err := strconv.Atoi(etag[idx+1:])
	if err != nil || count < 0 {
		return 0
	}
	return count
}

// GetObjectTagging retrieves the object tags
func (h *Handler) GetObjectTagging(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: GetObjectTagging")

	if !h.requireObjectActionOrPublic(w, r, bucketName, objectKey, auth.ActionGetObjectTagging, "") {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")

	// Use GetObjectTagging for consistency and clarity
	tags, err := h.objectManager.GetObjectTagging(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	// Convert tags to XML structure
	xmlTagging := Tagging{
		TagSet: TagSet{
			Tags: make([]Tag, 0),
		},
	}

	if tags != nil {
		for _, tag := range tags.Tags {
			xmlTagging.TagSet.Tags = append(xmlTagging.TagSet.Tags, Tag{
				Key:   tag.Key,
				Value: tag.Value,
			})
		}
	}

	h.writeXMLResponse(w, http.StatusOK, xmlTagging)
}

// PutObjectTagging sets the object tags
func (h *Handler) PutObjectTagging(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: PutObjectTagging")

	// The tags are read first: a bucket policy tests them as s3:RequestObjectTag.
	var xmlTagging Tagging
	decodeErr := decodeS3ControlXML(w, r, &xmlTagging)
	defer r.Body.Close()
	requested := make(map[string]string, len(xmlTagging.TagSet.Tags))
	for _, tag := range xmlTagging.TagSet.Tags {
		requested[tag.Key] = tag.Value
	}
	r = r.WithContext(bucket.WithConditionKeys(r.Context(), bucket.RequestTagKeys(requested)))
	if !h.requireObjectActionOrPublic(w, r, bucketName, objectKey, auth.ActionPutObjectTagging, "") {
		return
	}
	if decodeErr != nil {
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return
	}

	tags := xmlTagging.objectTags()
	if err := object.ValidateTags(tags.Tags); err != nil {
		h.writeError(w, "InvalidTag", err.Error(), objectKey, r)
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")

	// FIX: Use SetObjectTagging instead of UpdateObjectMetadata
	// SetObjectTagging properly saves tags to the metadata store
	if err := h.objectManager.SetObjectTagging(r.Context(), bucketPath, objectKey, tags, versionID); err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// DeleteObjectTagging removes all tags from the object
func (h *Handler) DeleteObjectTagging(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: DeleteObjectTagging")

	if !h.requireObjectActionOrPublic(w, r, bucketName, objectKey, auth.ActionDeleteObjectTagging, "") {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")

	// FIX: Use DeleteObjectTagging instead of UpdateObjectMetadata
	if err := h.objectManager.DeleteObjectTagging(r.Context(), bucketPath, objectKey, versionID); err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Object ACL XML structures
type AccessControlPolicy struct {
	XMLName           xml.Name          `xml:"AccessControlPolicy"`
	Owner             Owner             `xml:"Owner"`
	AccessControlList AccessControlList `xml:"AccessControlList"`
}

type AccessControlList struct {
	Grants []Grant `xml:"Grant"`
}

type Grant struct {
	Grantee    Grantee `xml:"Grantee"`
	Permission string  `xml:"Permission"`
}

// Grantee is written as AWS writes it (see acl.S3Grantee).
type Grantee = acl.S3Grantee

// MarshalXML writes the policy as AWS writes it, in the S3 namespace. Reading
// one accepts it with or without.
func (p AccessControlPolicy) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	type plain AccessControlPolicy
	return e.EncodeElement(plain(p), acl.InS3Namespace("AccessControlPolicy"))
}

// GetObjectACL retrieves the object ACL
func (h *Handler) GetObjectACL(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: GetObjectACL")

	if !h.requireObjectActionOrPublic(w, r, bucketName, objectKey, auth.ActionGetObjectAcl, acl.PermissionReadACP) {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	versionID := r.URL.Query().Get("versionId")

	// Get ACL from object manager
	aclData, err := h.objectManager.GetObjectACL(r.Context(), bucketPath, objectKey, versionID)
	if err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	// Every writer is of the bucket owner's tenant: the object is the bucket
	// owner's, as an account's in AWS.
	tenantID := h.resolveBucketTenantID(r, bucketName)
	shown := presentedACL(h.convertObjectACLToInternal(aclData), h.bucketOwner(r.Context(), tenantID, bucketName))
	// ACLs off: what is kept grants nothing, and the owner holds everything,
	// as AWS shows it.
	if bucket.ACLsDisabled(r.Context(), h.bucketManager, tenantID, bucketName) {
		shown.Grants = []acl.Grant{ownerFullControl(shown.Owner.ID)}
	}

	h.writeXMLResponse(w, http.StatusOK, shown.ToS3Format())
}

// PutObjectACL sets the object ACL
func (h *Handler) PutObjectACL(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: PutObjectACL")

	if !h.requireObjectActionOrPublic(w, r, bucketName, objectKey, auth.ActionPutObjectAcl, acl.PermissionWriteACP) {
		return
	}

	aclData, ok := h.objectACLAsked(w, r, objectKey)
	if !ok {
		return
	}
	// As PutBucketAcl: no ACL at all while ACLs are off, Block Public Access
	// answering a public one first.
	if !h.requirePublicACLAllowed(w, r, bucketName, objectKey, aclData.IsPublic()) ||
		!h.requireACLAllowed(w, r, bucketName, objectKey, false) {
		return
	}

	bucketPath, versionID := h.getBucketPath(r, bucketName), r.URL.Query().Get("versionId")
	if err := h.objectManager.SetObjectACL(r.Context(), bucketPath, objectKey, aclData, versionID); err != nil {
		if err == object.ErrObjectNotFound {
			h.writeError(w, "NoSuchKey", "The specified key does not exist", objectKey, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), objectKey, r)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// objectACLAsked is the ACL a PutObjectAcl sets, that of its headers or the one in
// its body. False when it answered one that is not valid.
func (h *Handler) objectACLAsked(w http.ResponseWriter, r *http.Request, objectKey string) (asked *object.ACL, ok bool) {
	byHeader, err := headerACL(r.Context(), r.Header)
	if err != nil {
		h.writeHeaderACLError(w, r, objectKey, err)
		return nil, false
	}
	if byHeader != nil {
		return objectACLOf(byHeader), true
	}

	body, err := readS3ControlBody(w, r)
	if err != nil {
		h.writeError(w, "InvalidRequest", "Failed to read request body", objectKey, r)
		return nil, false
	}
	defer r.Body.Close()
	var s3ACL AccessControlPolicy
	if err := xml.Unmarshal(body, &s3ACL); err != nil {
		logrus.WithError(err).Error("PutObjectACL: Failed to parse XML")
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return nil, false
	}
	asked = &object.ACL{Owner: object.Owner{ID: s3ACL.Owner.ID, DisplayName: s3ACL.Owner.DisplayName}}
	for _, g := range s3ACL.AccessControlList.Grants {
		asked.Grants = append(asked.Grants, object.Grant{
			Grantee: object.Grantee{
				Type:         g.Grantee.Type,
				ID:           g.Grantee.ID,
				DisplayName:  g.Grantee.DisplayName,
				EmailAddress: g.Grantee.EmailAddress,
				URI:          g.Grantee.URI,
			},
			Permission: g.Permission,
		})
	}
	return asked, true
}

// CopyObject copies an object from one location to another
func (h *Handler) CopyObject(w http.ResponseWriter, r *http.Request) {
	c, ok := h.copyAsked(w, r)
	if !ok {
		return
	}
	sourceObj, reader, ok := h.openCopySource(w, r, c.sourceBucket, c.sourceKey, c.sourceVersionID, c.sourceCustomerKey)
	if !ok {
		return
	}
	defer reader.Close()
	logrus.WithFields(logrus.Fields{
		"source_bucket": c.sourceBucket,
		"source_key":    c.sourceKey,
		"dest_bucket":   c.destBucket,
		"dest_key":      c.destKey,
		"source_size":   sourceObj.Size,
		"source_etag":   sourceObj.ETag,
	}).Info("CopyObject: Starting copy operation")

	directive, taggingDirective, replacementTags, ok := h.copyDirectives(w, r, c.destKey)
	if !ok || h.writeHeadersRefused(w, r, c.destKey, r.Header, directive == "REPLACE") {
		return
	}
	if taggingDirective == "REPLACE" && !h.requireTaggingAction(w, r, c.destBucket, c.destKey) {
		return
	}
	c.sourcePath, c.destPath = h.getBucketPath(r, c.sourceBucket), h.getBucketPath(r, c.destBucket)
	if h.refusedCopyOntoItself(w, r, c, directive, taggingDirective) {
		return
	}
	destObj, ok := h.putCopy(w, r, c, reader, copyHeaders(r, directive, sourceObj), taggingDirective, replacementTags)
	if !ok {
		return
	}
	setCopyHeaders(w.Header(), destObj, sourceObj, c.destCustomerKey)
	type CopyObjectResult struct {
		XMLName      xml.Name `xml:"CopyObjectResult"`
		LastModified s3Time   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
		*objectChecksum
	}
	h.writeXMLResponse(w, http.StatusOK, CopyObjectResult{LastModified: s3Time(destObj.LastModified), ETag: QuoteETag(destObj.ETag),
		objectChecksum: checksumAttributeOf(destObj)})
	h.ObjectsChanged(r.Context(), c.destTenantID, c.destBucket, ObjectChange{Key: c.destKey, Event: "s3:ObjectCreated:Copy", ETag: destObj.ETag, Size: destObj.Size})
}

// copyAsked is the copy the request asks for, once the caller may read its
// source and write its destination with the Object Lock and ACL headers it
// sends, with the customer keys of both; false when it answered the request.
func (h *Handler) copyAsked(w http.ResponseWriter, r *http.Request) (*objectCopy, bool) {
	vars := mux.Vars(r)
	c := &objectCopy{destBucket: vars["bucket"], destKey: vars["object"]}
	var ok bool
	if c.sourceBucket, c.sourceKey, c.sourceVersionID, ok = h.copySourceOf(w, r, c.destBucket, c.destKey); !ok {
		return nil, false
	}
	c.destTenantID = h.resolveBucketTenantID(r, c.destBucket)
	ok = h.mayCopyInto(w, r, c) &&
		h.requireObjectLockHeaderActions(w, r, c.destBucket, c.destKey) && h.requireACLHeaderAllowed(w, r, c.destBucket, c.destKey) &&
		h.withCustomerKeys(w, r, c)
	return c, ok
}

// refusedCopyOntoItself refuses, as AWS does, a copy of the latest version of
// an object onto itself that changes nothing.
func (h *Handler) refusedCopyOntoItself(w http.ResponseWriter, r *http.Request, c *objectCopy, directive, taggingDirective string) bool {
	if c.sourcePath != c.destPath || c.sourceKey != c.destKey || c.sourceVersionID != "" ||
		copyChangesSomething(r, directive, taggingDirective) {
		return false
	}
	h.writeError(w, "InvalidRequest", "This copy request is illegal because it is trying to copy an object to itself without changing the object's metadata, storage class, website redirect location or encryption attributes.", c.destKey, r)
	return true
}

// putCopy writes the copy's destination from reader with headers, then its
// canned ACL and its tags; false when it answered the request.
func (h *Handler) putCopy(w http.ResponseWriter, r *http.Request, c *objectCopy, reader io.Reader, headers http.Header,
	taggingDirective string, tags *object.TagSet) (*object.Object, bool) {
	destObj, err := h.objectManager.PutObject(object.WithWriteKey(r.Context(), c.destCustomerKey), c.destPath, c.destKey, reader, headers)
	if errors.Is(err, object.ErrBucketNotFound) {
		h.writeError(w, "NoSuchBucket", "The destination bucket does not exist", c.destBucket, r)
		return nil, false
	}
	if err != nil {
		h.writeObjectWriteError(w, r, err, c.destBucket, c.destKey)
		return nil, false
	}
	h.applyHeaderACL(r.Context(), c.destPath, c.destKey, r.Header)
	if err := h.copyTagging(r, taggingDirective, tags, c.sourcePath, c.sourceKey, c.sourceVersionID, c.destPath, c.destKey); err != nil {
		h.writeError(w, "InternalError", err.Error(), c.destKey, r)
		return nil, false
	}
	return destObj, true
}

// setCopyHeaders names the versions of a copy and of its source, and the
// customer key of the copy.
func setCopyHeaders(header http.Header, destObj, sourceObj *object.Object, destCustomerKey []byte) {
	if destObj.VersionID != "" {
		header.Set("x-amz-version-id", destObj.VersionID)
	}
	if sourceObj.VersionID != "" {
		header.Set("x-amz-copy-source-version-id", sourceObj.VersionID)
	}
	if destObj.SSEAlgorithm != "" {
		header.Set("x-amz-server-side-encryption", destObj.SSEAlgorithm)
	}
	setCustomerKeyHeaders(header, destCustomerKey)
}

// copySourceOf is the bucket, key and version x-amz-copy-source names; it
// answers a missing or malformed one itself.
func (h *Handler) copySourceOf(w http.ResponseWriter, r *http.Request, destBucket, destKey string) (bucketName, key, versionID string, ok bool) {
	copySource := r.Header.Get("x-amz-copy-source")
	if copySource == "" {
		h.writeError(w, "InvalidArgument", "Copy source header is required", destKey, r)
		return "", "", "", false
	}
	logrus.WithFields(logrus.Fields{
		"source":      copySource,
		"dest_bucket": destBucket,
		"dest_key":    destKey,
	}).Debug("S3 API: CopyObject - received request")
	bucketName, key, versionID, err := parseCopySourceHeader(copySource)
	if err != nil {
		logrus.WithFields(logrus.Fields{
			"copySource": copySource,
			"error":      err,
		}).Error("CopyObject: invalid copy source")
		h.writeError(w, "InvalidArgument", fmt.Sprintf("Invalid copy source format: %s", copySource), destKey, r)
		return "", "", "", false
	}
	if bucketName == "" || key == "" {
		logrus.WithFields(logrus.Fields{
			"sourceBucket": bucketName,
			"sourceKey":    key,
		}).Error("CopyObject: Empty bucket or key")
		h.writeError(w, "InvalidArgument", "Invalid copy source: empty bucket or key", destKey, r)
		return "", "", "", false
	}
	return bucketName, key, versionID, true
}

// copyDirectives are how a copy takes its source's metadata and tags, COPY
// unless REPLACE is asked, and the tags it may replace them with; it answers
// a refusal itself.
func (h *Handler) copyDirectives(w http.ResponseWriter, r *http.Request, destKey string) (directive, taggingDirective string, tags *object.TagSet, ok bool) {
	if directive = directiveOf(r.Header.Get("x-amz-metadata-directive")); directive == "" {
		h.writeError(w, "InvalidArgument", "x-amz-metadata-directive must be COPY or REPLACE", destKey, r)
		return "", "", nil, false
	}
	if taggingDirective = directiveOf(r.Header.Get("x-amz-tagging-directive")); taggingDirective == "" {
		h.writeError(w, "InvalidArgument", "x-amz-tagging-directive must be COPY or REPLACE", destKey, r)
		return "", "", nil, false
	}
	tags, err := parseS3TaggingHeader(r.Header.Get("x-amz-tagging"))
	if err != nil {
		h.writeError(w, "InvalidTag", err.Error(), destKey, r)
		return "", "", nil, false
	}
	return directive, taggingDirective, tags, true
}

// directiveOf is a copy directive: COPY when none, "" when neither COPY nor
// REPLACE.
func directiveOf(value string) string {
	switch value = strings.ToUpper(value); value {
	case "":
		return "COPY"
	case "COPY", "REPLACE":
		return value
	}
	return ""
}

// copyHeaders are the headers a copy is written with: the request's metadata
// under REPLACE, the source's under COPY; its Object Lock and storage class
// whatever the directive.
func copyHeaders(r *http.Request, directive string, sourceObj *object.Object) http.Header {
	headers := make(http.Header)
	if directive == "REPLACE" {
		ct := r.Header.Get("Content-Type")
		if ct == "" {
			ct = "application/octet-stream"
		}
		headers.Set("Content-Type", ct)
		for k, vals := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") {
				headers[k] = slices.Clone(vals)
			}
		}
		readUserMetadata(headers)
		for _, name := range object.StoredHeaders {
			if v := r.Header.Get(name); v != "" {
				headers.Set(name, v)
			}
		}
	} else {
		headers.Set("Content-Type", sourceObj.ContentType)
		sourceObj.SetStoredHeaders(headers)
		for k, v := range sourceObj.Metadata {
			headers.Set("X-Amz-Meta-"+k, v)
		}
	}
	for _, name := range objectLockHeaders {
		if v := r.Header.Get(name); v != "" {
			headers.Set(name, v)
		}
	}
	// The copy's checksum is taken of its bytes: the one asked for, or the
	// source's algorithm.
	if algorithm := cmp.Or(r.Header.Get("x-amz-checksum-algorithm"), sourceObj.ChecksumAlgorithm); algorithm != "" {
		headers.Set("x-amz-checksum-algorithm", algorithm)
	}
	// The copy is of the class asked for, STANDARD otherwise, as in S3.
	if sc := r.Header.Get("x-amz-storage-class"); sc != "" {
		headers.Set("x-amz-storage-class", sc)
	}
	return headers
}

// copyTagging gives a copy its tags: its source's under COPY, the ones asked
// for under REPLACE.
func (h *Handler) copyTagging(r *http.Request, directive string, replacement *object.TagSet,
	sourceBucketPath, sourceKey, sourceVersionID, destBucketPath, destKey string) error {
	if directive == "REPLACE" {
		if replacement == nil {
			return nil
		}
		return h.objectManager.SetObjectTagging(r.Context(), destBucketPath, destKey, replacement)
	}
	sourceTags, err := h.objectManager.GetObjectTagging(r.Context(), sourceBucketPath, sourceKey, sourceVersionID)
	if err != nil || sourceTags == nil || len(sourceTags.Tags) == 0 {
		return nil
	}
	return h.objectManager.SetObjectTagging(r.Context(), destBucketPath, destKey, sourceTags)
}

// copyChangesSomething reports whether a copy of an object onto itself
// changes it: S3 refuses one that changes nothing.
func copyChangesSomething(r *http.Request, directive, taggingDirective string) bool {
	if directive == "REPLACE" || taggingDirective == "REPLACE" || acl.HasHeaderGrants(r.Header) {
		return true
	}
	changes := []string{"x-amz-storage-class", "x-amz-website-redirect-location", "x-amz-acl",
		"x-amz-server-side-encryption", "x-amz-server-side-encryption-aws-kms-key-id",
		"x-amz-server-side-encryption-customer-algorithm"}
	for _, name := range append(changes, objectLockHeaders...) {
		if r.Header.Get(name) != "" {
			return true
		}
	}
	return false
}

func parseCopySourceHeader(copySource string) (bucketName, objectKey, versionID string, err error) {
	if copySource == "" {
		return "", "", "", fmt.Errorf("copy source is empty")
	}
	if copySource[0] == '/' {
		copySource = copySource[1:]
	}

	slashIdx := strings.Index(copySource, "/")
	if slashIdx == -1 {
		return "", "", "", fmt.Errorf("missing bucket/key separator")
	}

	bucketName = copySource[:slashIdx]
	keyAndQuery := copySource[slashIdx+1:]
	if bucketName == "" || keyAndQuery == "" {
		return "", "", "", fmt.Errorf("empty bucket or key")
	}

	keyRaw := keyAndQuery
	if qIdx := strings.Index(keyAndQuery, "?"); qIdx >= 0 {
		keyRaw = keyAndQuery[:qIdx]
		queryValues, parseErr := url.ParseQuery(keyAndQuery[qIdx+1:])
		if parseErr != nil {
			return "", "", "", fmt.Errorf("invalid copy source query: %w", parseErr)
		}
		versionID = queryValues.Get("versionId")
	}

	objectKey, err = url.PathUnescape(keyRaw)
	if err != nil {
		return "", "", "", fmt.Errorf("invalid source key encoding: %w", err)
	}
	if objectKey == "" {
		return "", "", "", fmt.Errorf("empty object key")
	}

	return bucketName, objectKey, versionID, nil
}

func (h *Handler) validateCopySourceConditionals(w http.ResponseWriter, r *http.Request, sourceObj *object.Object, sourceKey string) bool {
	// Evaluate copy-source conditional headers (AWS S3 spec §CopyObject).
	// All conditions are checked against the SOURCE object's ETag / LastModified.
	if ifMatch := r.Header.Get("x-amz-copy-source-if-match"); ifMatch != "" {
		want := strings.Trim(ifMatch, "\"")
		got := strings.Trim(sourceObj.ETag, "\"")
		if want != got {
			h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", sourceKey, r)
			return false
		}
	}
	if ifNoneMatch := r.Header.Get("x-amz-copy-source-if-none-match"); ifNoneMatch != "" {
		want := strings.Trim(ifNoneMatch, "\"")
		got := strings.Trim(sourceObj.ETag, "\"")
		if want == got {
			h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", sourceKey, r)
			return false
		}
	}
	if ifModifiedSince := r.Header.Get("x-amz-copy-source-if-modified-since"); ifModifiedSince != "" {
		t, parseErr := http.ParseTime(ifModifiedSince)
		if parseErr == nil && !sourceObj.LastModified.After(t) {
			h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", sourceKey, r)
			return false
		}
	}
	if ifUnmodifiedSince := r.Header.Get("x-amz-copy-source-if-unmodified-since"); ifUnmodifiedSince != "" {
		t, parseErr := http.ParseTime(ifUnmodifiedSince)
		if parseErr == nil && sourceObj.LastModified.After(t) {
			h.writeError(w, "PreconditionFailed", "At least one of the pre-conditions you specified did not hold", sourceKey, r)
			return false
		}
	}
	return true
}
