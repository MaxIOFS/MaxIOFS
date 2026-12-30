package s3compat

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bandwidth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// Multipart Upload XML structures
type InitiateMultipartUploadResult struct {
	XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	UploadId string   `xml:"UploadId"`
}

type ListMultipartUploadsResult struct {
	XMLName            xml.Name          `xml:"ListMultipartUploadsResult"`
	Bucket             string            `xml:"Bucket"`
	KeyMarker          string            `xml:"KeyMarker,omitempty"`
	UploadIdMarker     string            `xml:"UploadIdMarker,omitempty"`
	NextKeyMarker      string            `xml:"NextKeyMarker,omitempty"`
	NextUploadIdMarker string            `xml:"NextUploadIdMarker,omitempty"`
	Prefix             string            `xml:"Prefix"`
	Delimiter          string            `xml:"Delimiter,omitempty"`
	MaxUploads         int               `xml:"MaxUploads"`
	IsTruncated        bool              `xml:"IsTruncated"`
	Uploads            []MultipartUpload `xml:"Upload,omitempty"`
	CommonPrefixes     []CommonPrefix    `xml:"CommonPrefixes,omitempty"`
}

type MultipartUpload struct {
	Key          string    `xml:"Key"`
	UploadId     string    `xml:"UploadId"`
	Initiator    Initiator `xml:"Initiator"`
	Owner        Owner     `xml:"Owner"`
	StorageClass string    `xml:"StorageClass"`
	Initiated    s3Time    `xml:"Initiated"`

	ChecksumAlgorithm string `xml:"ChecksumAlgorithm,omitempty"`
	ChecksumType      string `xml:"ChecksumType,omitempty"`
}

type Initiator struct {
	ID          string `xml:"ID"`
	DisplayName string `xml:"DisplayName,omitempty"`
}

type ListPartsResult struct {
	XMLName              xml.Name  `xml:"ListPartsResult"`
	Bucket               string    `xml:"Bucket"`
	Key                  string    `xml:"Key"`
	UploadId             string    `xml:"UploadId"`
	Initiator            Initiator `xml:"Initiator"`
	Owner                Owner     `xml:"Owner"`
	StorageClass         string    `xml:"StorageClass"`
	PartNumberMarker     int       `xml:"PartNumberMarker"`
	NextPartNumberMarker int       `xml:"NextPartNumberMarker,omitempty"`
	MaxParts             int       `xml:"MaxParts"`
	IsTruncated          bool      `xml:"IsTruncated"`
	Parts                []Part    `xml:"Part,omitempty"`

	ChecksumAlgorithm string `xml:"ChecksumAlgorithm,omitempty"`
	ChecksumType      string `xml:"ChecksumType,omitempty"`
}

type Part struct {
	PartNumber   int    `xml:"PartNumber"`
	LastModified s3Time `xml:"LastModified"`
	ETag         string `xml:"ETag"`
	Size         int64  `xml:"Size"`
	Checksums
}

type CompleteMultipartUploadRequest struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []CompletePart `xml:"Part"`
}

type CompletePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
	Checksums
}

type CompleteMultipartUploadResult struct {
	XMLName  xml.Name `xml:"CompleteMultipartUploadResult"`
	Location string   `xml:"Location"`
	Bucket   string   `xml:"Bucket"`
	Key      string   `xml:"Key"`
	ETag     string   `xml:"ETag"`
	Checksums
	ChecksumType string `xml:"ChecksumType,omitempty"`
}

// requireUploadWrite decides a multipart write as a PutObject; never anonymous, as in AWS.
func (h *Handler) requireUploadWrite(w http.ResponseWriter, r *http.Request, bucketName, objectKey string) bool {
	user, signed := auth.GetUserFromContext(r.Context())
	keyed := h.withUploadConditionKeys(r)
	if signed && h.validateBucketWritePermission(keyed, user, true, h.resolveBucketTenantID(r, bucketName), bucketName, objectKey) {
		*r = *keyed
		return true
	}
	h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
	return false
}

// withUploadConditionKeys gives a part or a completion the condition keys its
// upload was created with: clients send those headers only then.
func (h *Handler) withUploadConditionKeys(r *http.Request) *http.Request {
	uploadID := r.URL.Query().Get("uploadId")
	if uploadID == "" || h.metadataStore == nil {
		return r
	}
	upload, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	if err != nil {
		return r
	}
	keys := bucket.RequestConditionKeys(object.UploadPolicyHeaders(upload.Metadata), nil)
	return r.WithContext(bucket.WithConditionKeys(r.Context(), keys))
}

// requireUploadAction: as AWS by default, the initiator and its account may abort or list parts.
func (h *Handler) requireUploadAction(w http.ResponseWriter, r *http.Request, bucketName, objectKey, uploadID, action string) bool {
	user, signed := auth.GetUserFromContext(r.Context())
	if !signed {
		h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
		return false
	}
	ctx := r.Context()
	tenantID := h.resolveBucketTenantID(r, bucketName)
	resource := objectARN(bucketName, objectKey)
	granted := func() bool {
		initiator := h.uploadInitiatorOf(ctx, uploadID)
		// Of another tenant, the caller's own permission is asked too.
		if initiator.UserID == user.ID || initiator.UserID != "" && initiator.TenantID == user.TenantID && user.TenantID != tenantID {
			return true
		}
		allowed, _ := h.publicAllows(ctx, tenantID, action, resource, func() bool { return false })
		return allowed
	}
	if h.userAllowed(ctx, user, tenantID, action, resource, granted) {
		return true
	}
	h.writeError(w, "AccessDenied", "Access Denied", objectKey, r)
	return false
}

func initiatorOfRequest(r *http.Request) object.UploadInitiator {
	user, _ := auth.GetUserFromContext(r.Context())
	if user == nil {
		return object.UploadInitiator{}
	}
	initiator := object.UploadInitiator{UserID: user.ID, TenantID: user.TenantID}
	if user.Username != "" {
		initiator.ARN = auth.IAMUserARN(user.Username)
	}
	return initiator
}

func (h *Handler) uploadInitiatorOf(ctx context.Context, uploadID string) object.UploadInitiator {
	if h.metadataStore == nil {
		return object.UploadInitiator{}
	}
	upload, err := h.metadataStore.GetMultipartUpload(ctx, uploadID)
	if err != nil {
		return object.UploadInitiator{}
	}
	return object.UploadInitiator{UserID: upload.OwnerID, TenantID: upload.TenantID, ARN: upload.InitiatorARN}
}

// initiatorOr falls back to the bucket owner for uploads older than the initiator.
func initiatorOr(arn string, owner Owner) Initiator {
	if arn == "" {
		return Initiator{ID: owner.ID}
	}
	return Initiator{ID: arn}
}

// CreateMultipartUpload initiates a multipart upload
func (h *Handler) CreateMultipartUpload(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	logrus.WithFields(logrus.Fields{
		"bucket": bucketName,
		"object": objectKey,
	}).Debug("S3 API: CreateMultipartUpload")
	readUserMetadata(r.Header)

	if !h.requireUploadWrite(w, r, bucketName, objectKey) {
		return
	}
	if !h.requireObjectLockHeaderActions(w, r, bucketName, objectKey) {
		return
	}
	if !h.requireACLHeaderAllowed(w, r, bucketName, objectKey) {
		return
	}
	if !h.requireTaggingAction(w, r, bucketName, objectKey) {
		return
	}
	if _, err := parseS3TaggingHeader(r.Header.Get("x-amz-tagging")); err != nil {
		h.writeError(w, "InvalidTag", err.Error(), objectKey, r)
		return
	}
	if h.writeHeadersRefused(w, r, objectKey, r.Header, true) {
		return
	}

	customerKey, ok := h.writeCustomerKey(w, r, bucketName, objectKey)
	if !ok {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)
	// Create multipart upload
	ctx := object.WithUploadInitiator(object.WithWriteKey(r.Context(), customerKey), initiatorOfRequest(r))
	upload, err := h.objectManager.CreateMultipartUpload(ctx, bucketPath, objectKey, r.Header)
	if err != nil {
		h.writeObjectWriteError(w, r, err, bucketName, objectKey)
		return
	}
	setWriteKeyHeaders(w.Header(), customerKey)
	if upload.ChecksumAlgorithm != "" {
		w.Header().Set("x-amz-checksum-algorithm", upload.ChecksumAlgorithm)
		w.Header().Set("x-amz-checksum-type", upload.ChecksumType)
	}

	result := InitiateMultipartUploadResult{
		Bucket:   bucketName,
		Key:      objectKey,
		UploadId: upload.UploadID,
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

func (h *Handler) ListMultipartUploads(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	logrus.WithField("bucket", bucketName).Debug("S3 API: ListMultipartUploads")

	if !h.requireBucketActionOrPublic(w, r, bucketName, auth.ActionListBucketMultipartUploads, acl.PermissionRead) || !h.requireBucketExists(w, r, bucketName) {
		return
	}

	bucketPath := h.getBucketPath(r, bucketName)

	keyMarker := r.URL.Query().Get("key-marker")
	uploadIdMarker := r.URL.Query().Get("upload-id-marker")
	prefix := r.URL.Query().Get("prefix")
	delimiter := r.URL.Query().Get("delimiter")
	maxUploads := 1000

	if maxUploadsStr := r.URL.Query().Get("max-uploads"); maxUploadsStr != "" {
		parsed, err := strconv.Atoi(maxUploadsStr)
		if err != nil || parsed <= 0 {
			h.writeError(w, "InvalidArgument", "Argument max-uploads must be a positive integer", bucketName, r)
			return
		}
		if parsed > 1000 {
			parsed = 1000
		}
		maxUploads = parsed
	}

	uploads, err := h.objectManager.ListMultipartUploads(r.Context(), bucketPath)
	if err != nil {
		h.writeBucketError(w, r, bucketName, err)
		return
	}
	// An upload is held by the node it was started on: the others are asked.
	if h.uploadRouter != nil && r.Header.Get("X-MaxIOFS-Proxied") != "true" {
		elsewhere, err := h.uploadRouter.PeerMultipartUploads(r.Context(), bucketPath)
		if err != nil {
			h.writeError(w, "InternalError", err.Error(), bucketName, r)
			return
		}
		uploads = append(uploads, elsewhere...)
	}

	// Without the prefix filter a cleanup tool asking for its own namespace is
	// handed every in-progress upload in the bucket, including other workloads'.
	if prefix != "" {
		kept := uploads[:0]
		for _, u := range uploads {
			if strings.HasPrefix(u.Key, prefix) {
				kept = append(kept, u)
			}
		}
		uploads = kept
	}

	filteredUploads, commonPrefixes, isTruncated, nextKeyMarker, nextUploadIdMarker :=
		paginateMultipartUploads(uploads, prefix, delimiter, keyMarker, uploadIdMarker, maxUploads)
	owner := h.bucketOwner(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName)
	for i := range filteredUploads {
		filteredUploads[i].Initiator, filteredUploads[i].Owner = initiatorOr(filteredUploads[i].Initiator.ID, owner), owner
	}

	result := ListMultipartUploadsResult{
		Bucket:             bucketName,
		Prefix:             prefix,
		Delimiter:          delimiter,
		KeyMarker:          keyMarker,
		UploadIdMarker:     uploadIdMarker,
		NextKeyMarker:      nextKeyMarker,
		NextUploadIdMarker: nextUploadIdMarker,
		MaxUploads:         maxUploads,
		IsTruncated:        isTruncated,
		Uploads:            filteredUploads,
		CommonPrefixes:     commonPrefixes,
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

// UploadPart uploads a part for a multipart upload
func (h *Handler) UploadPart(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	uploadID := r.URL.Query().Get("uploadId")
	partNumberStr := r.URL.Query().Get("partNumber")

	if uploadID == "" {
		h.writeError(w, "InvalidArgument", "Upload ID is required", objectKey, r)
		return
	}

	partNumber, err := strconv.Atoi(partNumberStr)
	if err != nil || partNumber < 1 || partNumber > 10000 {
		h.writeError(w, "InvalidArgument", "Part number must be between 1 and 10000", objectKey, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":     bucketName,
		"object":     objectKey,
		"uploadId":   uploadID,
		"partNumber": partNumber,
	}).Debug("S3 API: UploadPart")

	if !h.requireUploadWrite(w, r, bucketName, objectKey) {
		return
	}

	// The permission above was checked against the URL's key; every operation
	// below acts on uploadID alone. This ties the two together.
	if !h.requireUploadTarget(w, r, uploadID, h.getBucketPath(r, bucketName), objectKey) {
		return
	}

	copySource := r.Header.Get("x-amz-copy-source")
	copySourceRange := r.Header.Get("x-amz-copy-source-range")

	if copySource != "" {
		logrus.WithFields(logrus.Fields{
			"bucket":      bucketName,
			"object":      objectKey,
			"uploadId":    uploadID,
			"partNumber":  partNumber,
			"copySource":  copySource,
			"sourceRange": copySourceRange,
		}).Debug("S3 API: UploadPartCopy detected")

		h.UploadPartCopy(w, r, uploadID, partNumber, copySource, copySourceRange)
		return
	}

	decodedContentLength := r.Header.Get("X-Amz-Decoded-Content-Length")

	var bodyReader io.Reader = r.Body

	if isAwsChunked(r) {
		logrus.WithFields(logrus.Fields{
			"bucket":     bucketName,
			"object":     objectKey,
			"uploadId":   uploadID,
			"partNumber": partNumber,
			"decodedLen": decodedContentLength,
		}).Info("AWS chunked encoding detected in UploadPart")

		chunked := NewAwsChunkedReader(r.Body).ChecksumTrailersInto(r.Header)
		if signing, ok := auth.ChunkSigningFrom(r.Context()); ok {
			chunked.VerifyingChunks(signing)
		}
		bodyReader = chunked

		if decodedContentLength != "" {
			if size, err := strconv.ParseInt(decodedContentLength, 10, 64); err == nil {
				chunked.declared = size
				r.ContentLength = size
				r.Header.Set("Content-Length", decodedContentLength)
			}
		}
		dropAwsChunkedCoding(r.Header)
	}

	bodyReader = bandwidth.ThrottleReader(r.Context(), bodyReader, h.tenantBandwidthLimiter(r.Context(), r, bucketName))
	// The part is stored only when its bytes are those its digests name.
	bodyReader, err = object.NewDigestCheckingReader(bodyReader, r.Header)
	if err != nil {
		h.writeError(w, "InvalidRequest", err.Error(), objectKey, r)
		return
	}

	customerKey, ok := h.writeCustomerKey(w, r, bucketName, objectKey)
	if !ok {
		return
	}
	part, err := h.objectManager.UploadPart(object.WithWriteKey(r.Context(), customerKey), uploadID, partNumber, bodyReader)
	if err != nil {
		if err == object.ErrUploadNotFound {
			h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
			return
		}
		h.writeObjectWriteError(w, r, err, bucketName, objectKey)
		return
	}

	// Return ETag in response header
	w.Header().Set("ETag", QuoteETag(part.ETag))
	setWriteKeyHeaders(w.Header(), customerKey)
	// Only the checksum the part was sent with, checked by now.
	if name := object.ChecksumHeader(object.ChecksumAlgorithm(r.Header)); r.Header.Get(name) != "" {
		w.Header().Set(name, r.Header.Get(name))
	}
	w.WriteHeader(http.StatusOK)
}

// ListParts lists parts that have been uploaded for a multipart upload
func (h *Handler) ListParts(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	uploadID := r.URL.Query().Get("uploadId")
	if uploadID == "" {
		h.writeError(w, "InvalidArgument", "Upload ID is required", objectKey, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":   bucketName,
		"object":   objectKey,
		"uploadId": uploadID,
	}).Debug("S3 API: ListParts")

	if !h.requireUploadAction(w, r, bucketName, objectKey, uploadID, auth.ActionListMultipartUploadParts) {
		return
	}

	// The permission above was checked against the URL's key; every operation
	// below acts on uploadID alone. This ties the two together.
	if !h.requireUploadTarget(w, r, uploadID, h.getBucketPath(r, bucketName), objectKey) {
		return
	}

	partNumberMarker, maxParts, refusal := partsPage(r.URL.Query())
	if refusal != "" {
		h.writeError(w, "InvalidArgument", refusal, uploadID, r)
		return
	}

	// List parts
	parts, err := h.objectManager.ListParts(r.Context(), uploadID)
	if err != nil {
		if errors.Is(err, object.ErrUploadNotFound) {
			h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), uploadID, r)
		return
	}

	filteredParts, isTruncated, nextPartNumberMarker := paginateMultipartParts(parts, partNumberMarker, maxParts)
	owner := h.bucketOwner(r.Context(), h.resolveBucketTenantID(r, bucketName), bucketName)
	checksumAlgorithm, checksumType := h.uploadChecksum(r, uploadID)

	result := ListPartsResult{
		Bucket:               bucketName,
		Key:                  objectKey,
		UploadId:             uploadID,
		Initiator:            initiatorOr(h.uploadInitiatorOf(r.Context(), uploadID).ARN, owner),
		Owner:                owner,
		StorageClass:         h.uploadStorageClass(r, uploadID),
		PartNumberMarker:     partNumberMarker,
		NextPartNumberMarker: nextPartNumberMarker,
		MaxParts:             maxParts,
		IsTruncated:          isTruncated,
		Parts:                filteredParts,
		ChecksumAlgorithm:    checksumAlgorithm,
		ChecksumType:         checksumType,
	}

	h.writeXMLResponse(w, http.StatusOK, result)
}

// partsPage is the page of an upload's parts a request asks for: after
// part-number-marker, max-parts at most, never more than 1000. refusal says
// what is wrong with them, "" when nothing.
func partsPage(q url.Values) (marker, maxParts int, refusal string) {
	maxParts = 1000
	if s := q.Get("part-number-marker"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return 0, 0, "Argument part-number-marker must be a non-negative integer"
		}
		marker = n
	}
	if s := q.Get("max-parts"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return 0, 0, "Argument max-parts must be a positive integer"
		}
		maxParts = min(n, 1000)
	}
	return marker, maxParts, ""
}

type multipartListItem struct {
	key          string
	uploadID     string
	upload       *object.MultipartUpload
	commonPrefix string
}

func paginateMultipartUploads(uploads []object.MultipartUpload, prefix, delimiter, keyMarker, uploadIDMarker string, maxUploads int) ([]MultipartUpload, []CommonPrefix, bool, string, string) {
	items := buildMultipartListItems(uploads, prefix, delimiter)
	sort.Slice(items, func(i, j int) bool {
		if items[i].key == items[j].key {
			return items[i].uploadID < items[j].uploadID
		}
		return items[i].key < items[j].key
	})

	filteredUploads := make([]MultipartUpload, 0, maxUploads)
	commonPrefixes := make([]CommonPrefix, 0)
	isTruncated := false
	var lastItem *multipartListItem

	for i := range items {
		item := &items[i]
		if !multipartListItemAfterMarker(item, keyMarker, uploadIDMarker) {
			continue
		}

		if len(filteredUploads)+len(commonPrefixes) >= maxUploads {
			isTruncated = true
			break
		}

		if item.commonPrefix != "" {
			commonPrefixes = append(commonPrefixes, CommonPrefix{Prefix: item.commonPrefix})
		} else if item.upload != nil {
			filteredUploads = append(filteredUploads, MultipartUpload{
				Key:          item.upload.Key,
				UploadId:     item.upload.UploadID,
				Initiator:    Initiator{ID: item.upload.Initiator.ARN},
				StorageClass: storageClassOrStandard(item.upload.StorageClass),
				Initiated:    s3Time(item.upload.Initiated),

				ChecksumAlgorithm: item.upload.ChecksumAlgorithm,
				ChecksumType:      item.upload.ChecksumType,
			})
		}
		lastItem = item
	}

	nextKeyMarker := ""
	nextUploadIDMarker := ""
	if isTruncated && lastItem != nil {
		nextKeyMarker = lastItem.key
		nextUploadIDMarker = lastItem.uploadID
	}

	return filteredUploads, commonPrefixes, isTruncated, nextKeyMarker, nextUploadIDMarker
}

func buildMultipartListItems(uploads []object.MultipartUpload, prefix, delimiter string) []multipartListItem {
	sort.Slice(uploads, func(i, j int) bool {
		if uploads[i].Key == uploads[j].Key {
			return uploads[i].UploadID < uploads[j].UploadID
		}
		return uploads[i].Key < uploads[j].Key
	})

	items := make([]multipartListItem, 0, len(uploads))
	seenCommonPrefixes := make(map[string]struct{})

	for i := range uploads {
		upload := &uploads[i]
		if delimiter != "" {
			remaining := strings.TrimPrefix(upload.Key, prefix)
			if idx := strings.Index(remaining, delimiter); idx >= 0 {
				commonPrefix := prefix + remaining[:idx+len(delimiter)]
				if _, ok := seenCommonPrefixes[commonPrefix]; ok {
					continue
				}
				seenCommonPrefixes[commonPrefix] = struct{}{}
				items = append(items, multipartListItem{
					key:          commonPrefix,
					commonPrefix: commonPrefix,
				})
				continue
			}
		}

		items = append(items, multipartListItem{
			key:      upload.Key,
			uploadID: upload.UploadID,
			upload:   upload,
		})
	}
	return items
}

func multipartListItemAfterMarker(item *multipartListItem, keyMarker, uploadIDMarker string) bool {
	if keyMarker == "" {
		return true
	}
	if item.key < keyMarker {
		return false
	}
	if item.key > keyMarker {
		return true
	}
	if item.commonPrefix != "" {
		return false
	}
	return uploadIDMarker != "" && item.uploadID > uploadIDMarker
}

// uploadStorageClass is the storage class an upload was created with,
// STANDARD when its metadata does not say.
func (h *Handler) uploadStorageClass(r *http.Request, uploadID string) string {
	if h.metadataStore == nil {
		return "STANDARD"
	}
	uploadMeta, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	if err != nil || uploadMeta == nil {
		return "STANDARD"
	}
	return storageClassOrStandard(uploadMeta.StorageClass)
}

// uploadChecksum is the checksum an upload was created to have.
func (h *Handler) uploadChecksum(r *http.Request, uploadID string) (algorithm, kind string) {
	if h.metadataStore == nil {
		return "", ""
	}
	upload, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	if err != nil {
		return "", ""
	}
	return upload.ChecksumAlgorithm, upload.ChecksumType
}

func paginateMultipartParts(parts []object.Part, partNumberMarker, maxParts int) ([]Part, bool, int) {
	sort.Slice(parts, func(i, j int) bool {
		return parts[i].PartNumber < parts[j].PartNumber
	})

	filteredParts := make([]Part, 0, maxParts)
	isTruncated := false

	for _, part := range parts {
		if part.PartNumber <= partNumberMarker {
			continue
		}
		if len(filteredParts) >= maxParts {
			isTruncated = true
			break
		}

		filteredParts = append(filteredParts, Part{
			PartNumber:   part.PartNumber,
			LastModified: s3Time(part.LastModified),
			ETag:         QuoteETag(part.ETag),
			Size:         part.Size,
			Checksums:    checksumsOf(part.ChecksumAlgorithm, part.ChecksumValue),
		})
	}

	nextPartNumberMarker := 0
	if isTruncated && len(filteredParts) > 0 {
		nextPartNumberMarker = filteredParts[len(filteredParts)-1].PartNumber
	}

	return filteredParts, isTruncated, nextPartNumberMarker
}

// CompleteMultipartUpload completes a multipart upload
// minPartSize is the least a part other than the last can hold.
const minPartSize = 5 << 20

// writePartTooSmall refuses the completion of an upload that names a part
// other than the last of under 5 MB. A part not stored is left to the
// completion to refuse.
func (h *Handler) writePartTooSmall(w http.ResponseWriter, r *http.Request, uploadID, objectKey string, parts []object.Part) bool {
	stored, err := h.objectManager.ListParts(r.Context(), uploadID)
	if err != nil {
		return false
	}
	sizes := make(map[int]int64, len(stored))
	for _, p := range stored {
		sizes[p.PartNumber] = p.Size
	}
	for _, p := range parts[:len(parts)-1] {
		if size, ok := sizes[p.PartNumber]; ok && size < minPartSize {
			h.writeError(w, "EntityTooSmall", "Your proposed upload is smaller than the minimum allowed object size.", objectKey, r)
			return true
		}
	}
	return false
}

// finishedUploadOf is the upload uploadID names once it is completed or
// aborted, when it was one of objectKey in bucketPath; nil otherwise.
func (h *Handler) finishedUploadOf(r *http.Request, uploadID, bucketPath, objectKey string) *metadata.FinishedUpload {
	if h.metadataStore == nil {
		return nil
	}
	finished, err := h.metadataStore.GetFinishedUpload(r.Context(), uploadID)
	if err != nil || finished == nil || finished.Bucket != bucketPath || finished.Key != objectKey {
		return nil
	}
	return finished
}

// writeFinishedCompletion answers a completion of an upload finished already,
// as AWS answers a client whose first answer was lost: the same completion
// gets the result the first one got, and anything else is NoSuchUpload.
func (h *Handler) writeFinishedCompletion(w http.ResponseWriter, r *http.Request, finished *metadata.FinishedUpload, parts []object.Part, bucketName, objectKey string) {
	if finished.Aborted || finished.Parts != object.PartsDigest(parts) {
		h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", objectKey, r)
		return
	}
	if finished.VersionID != "" {
		w.Header().Set("x-amz-version-id", finished.VersionID)
	}
	h.writeXMLResponse(w, http.StatusOK, CompleteMultipartUploadResult{
		Location: h.buildLocationURL(r, bucketName, objectKey),
		Bucket:   bucketName,
		Key:      objectKey,
		ETag:     QuoteETag(finished.ETag),

		Checksums:    checksumsOf(finished.ChecksumAlgorithm, finished.ChecksumValue),
		ChecksumType: finished.ChecksumType,
	})
}

func (h *Handler) CompleteMultipartUpload(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	uploadID := r.URL.Query().Get("uploadId")
	if uploadID == "" {
		h.writeError(w, "InvalidArgument", "Upload ID is required", objectKey, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":   bucketName,
		"object":   objectKey,
		"uploadId": uploadID,
	}).Debug("S3 API: CompleteMultipartUpload")

	bucketPath, parts, ok := h.partsToComplete(w, r, bucketName, objectKey, uploadID)
	if !ok {
		return
	}
	done := completedUpload{bucketName: bucketName, objectKey: objectKey, bucketPath: bucketPath, uploadID: uploadID,
		aclHeaders: h.uploadACLHeaders(r, uploadID)}

	// Run the heavy processing in the background.
	// Request values are preserved, but cancellation is tied to the server
	// lifecycle instead of the client connection. If the client times out and
	// reconnects, the file must already be assembled; if the server shuts down,
	// shutdown waits for this worker before closing the stores.
	resultCh := make(chan completionOutcome, 1)
	var versionID atomic.Pointer[string]
	bgCtx := h.backgroundJobContext(object.WithVersionNotice(object.WithCompletionChecksum(object.WithWriteConditions(r.Context(), r.Header), r.Header),
		func(id string) { versionID.Store(&id) }))
	if !h.runBackground("S3 complete multipart upload", func() {
		obj, err := h.objectManager.CompleteMultipartUpload(bgCtx, uploadID, parts)
		resultCh <- completionOutcome{obj, err}
	}) {
		h.writeError(w, "ServiceUnavailable", "server is shutting down", objectKey, r)
		return
	}
	res, started, ok := awaitCompletion(w, r, resultCh, &versionID)
	if !ok {
		return
	}
	if !started {
		h.writeCompletion(bgCtx, w, r, done, res)
		return
	}
	h.writeCompletionInBody(bgCtx, w, r, done, res, versionID.Load() != nil)
}

// partsToComplete are the parts a completion names, once the caller may
// complete the upload, and the path of its bucket. An upload finished
// already is answered here, and so is a refusal; false then.
func (h *Handler) partsToComplete(w http.ResponseWriter, r *http.Request, bucketName, objectKey, uploadID string) (string, []object.Part, bool) {
	if !h.requireUploadWrite(w, r, bucketName, objectKey) {
		return "", nil, false
	}

	// Nothing has been written yet, so this is an ordinary 404. The in-body
	// error further down exists only because the keep-alive path has already
	// committed a 200 by the time it can fail. An upload finished already is
	// answered once its parts are read.
	bucketPath := h.getBucketPath(r, bucketName)
	finished := h.finishedUploadOf(r, uploadID, bucketPath, objectKey)
	if finished == nil && !h.uploadMatchesTarget(r, uploadID, bucketPath, objectKey) {
		h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", objectKey, r)
		return "", nil, false
	}

	parts, ok := h.completionParts(w, r, objectKey)
	if !ok {
		return "", nil, false
	}
	if finished != nil {
		h.writeFinishedCompletion(w, r, finished, parts, bucketName, objectKey)
		return "", nil, false
	}
	if h.writePartTooSmall(w, r, uploadID, objectKey, parts) {
		return "", nil, false
	}
	// The conditions are decided here, while an error can still be its own
	// status, and again under the key's lock as the upload completes.
	if err := h.objectManager.CheckWriteConditions(r.Context(), bucketPath, objectKey, r.Header); err != nil {
		h.writeObjectWriteError(w, r, err, bucketName, objectKey)
		return "", nil, false
	}
	return bucketPath, parts, true
}

// completedUpload is an upload a request completes: the object it makes, and
// the headers of the ACL it was created with, applied to that object.
type completedUpload struct {
	bucketName, objectKey, bucketPath, uploadID string
	aclHeaders                                  http.Header
}

// result is the answer to the completion of the upload, which made obj.
func (u completedUpload) result(h *Handler, r *http.Request, obj *object.Object) CompleteMultipartUploadResult {
	return CompleteMultipartUploadResult{
		Location: h.buildLocationURL(r, u.bucketName, u.objectKey),
		Bucket:   u.bucketName,
		Key:      u.objectKey,
		ETag:     QuoteETag(obj.ETag),

		Checksums:    checksumsOf(obj.ChecksumAlgorithm, obj.ChecksumValue),
		ChecksumType: obj.ChecksumType,
	}
}

// writeCompletion answers a completion that ended before the first
// keepalive whole: its headers name its version, and a refusal has its own
// status.
func (h *Handler) writeCompletion(ctx context.Context, w http.ResponseWriter, r *http.Request, u completedUpload, res completionOutcome) {
	if res.err != nil {
		h.writeError(w, completionErrorCode(res.err), res.err.Error(), u.objectKey, r)
		return
	}
	h.applyHeaderACL(ctx, u.bucketPath, u.objectKey, u.aclHeaders)
	if res.obj.VersionID != "" {
		w.Header().Set("x-amz-version-id", res.obj.VersionID)
	}
	if res.obj.SSEAlgorithm != "" {
		w.Header().Set("x-amz-server-side-encryption", res.obj.SSEAlgorithm)
	}
	result := u.result(h, r, res.obj)
	h.writeXMLResponse(w, http.StatusOK, result)
	h.notifyCompletion(ctx, r, u.bucketName, u.objectKey, res.obj)
}

// writeCompletionInBody answers a completion after the 200 and its keepalives
// went: the result, or the error, is all the body can still say. noticed
// tells whether the version was known in time for its header.
func (h *Handler) writeCompletionInBody(ctx context.Context, w http.ResponseWriter, r *http.Request, u completedUpload, res completionOutcome, noticed bool) {
	if res.err != nil {
		writeCompletionErrorInBody(w, u.bucketName, u.objectKey, u.uploadID, res.err)
		return
	}
	if res.obj.VersionID != "" && !noticed {
		// Headers already sent; version ID can only be delivered in a trailer,
		// which most S3 clients don't support. Log it and move on.
		logrus.WithField("versionID", res.obj.VersionID).Debug("CompleteMultipartUpload: version ID set after early 200, cannot set header")
	}
	// Apply x-amz-acl originally set during CreateMultipartUpload (if any).
	h.applyHeaderACL(ctx, u.bucketPath, u.objectKey, u.aclHeaders)
	result := u.result(h, r, res.obj)
	if err := xml.NewEncoder(w).Encode(result); err != nil {
		logrus.WithError(err).Error("Failed to encode CompleteMultipartUpload response")
	}
	flush(w)
	h.notifyCompletion(ctx, r, u.bucketName, u.objectKey, res.obj)
}

// completionOutcome is what completing an upload gave.
type completionOutcome struct {
	obj *object.Object
	err error
}

// completionParts are the parts a completion names, in its order; it answers
// a document that names none, or is not XML, itself.
func (h *Handler) completionParts(w http.ResponseWriter, r *http.Request, objectKey string) ([]object.Part, bool) {
	var completeRequest CompleteMultipartUploadRequest
	if err := decodeS3ControlXML(w, r, &completeRequest); err != nil {
		h.writeError(w, "MalformedXML", "The XML is not well-formed", objectKey, r)
		return nil, false
	}
	defer r.Body.Close()
	if len(completeRequest.Parts) == 0 {
		h.writeError(w, "MalformedXML", "The XML you provided was not well-formed or did not validate against our published schema", objectKey, r)
		return nil, false
	}
	parts := make([]object.Part, len(completeRequest.Parts))
	for i, part := range completeRequest.Parts {
		parts[i] = object.Part{PartNumber: part.PartNumber, ETag: part.ETag}
		parts[i].ChecksumAlgorithm, parts[i].ChecksumValue = part.Checksums.given()
	}
	return parts, true
}

// uploadACLHeaders are the headers of the ACL an upload was started with.
func (h *Handler) uploadACLHeaders(r *http.Request, uploadID string) http.Header {
	if h.metadataStore == nil {
		return nil
	}
	uploadMeta, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	if err != nil || uploadMeta == nil {
		return nil
	}
	return object.UploadPolicyHeaders(uploadMeta.Metadata)
}

// awaitCompletion waits for a completion. One that takes longer than
// completionKeepalive is answered 200 at once and kept alive with a space
// every completionKeepalive, as AWS does: started says so. ok is false when
// the client went away; the completion goes on without it.
func awaitCompletion(w http.ResponseWriter, r *http.Request, results <-chan completionOutcome, versionID *atomic.Pointer[string]) (res completionOutcome, started, ok bool) {
	ticker := time.NewTicker(completionKeepalive)
	defer ticker.Stop()
	select {
	case res = <-results:
		return res, false, true
	case <-ticker.C:
	case <-r.Context().Done():
		return res, false, false
	}
	if id := versionID.Load(); id != nil {
		w.Header().Set("x-amz-version-id", *id)
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	for {
		w.Write([]byte(" ")) //nolint:errcheck
		flush(w)
		select {
		case res = <-results:
			return res, true, true
		case <-ticker.C:
		case <-r.Context().Done():
			// Client disconnected; the background completion finishes and the
			// deduplication layer answers a retried request.
			return res, true, false
		}
	}
}

// writeCompletionErrorInBody answers a completion that failed after its 200
// was sent: in the body, as AWS does, which compliant clients read. An
// internal error tells nothing of the server.
func writeCompletionErrorInBody(w http.ResponseWriter, bucketName, objectKey, uploadID string, err error) {
	code := completionErrorCode(err)
	logrus.WithFields(logrus.Fields{
		"bucket":   bucketName,
		"object":   objectKey,
		"uploadId": uploadID,
		"code":     code,
	}).WithError(err).Error("CompleteMultipartUpload failed after 200 OK was sent")
	message := err.Error()
	if code == "InternalError" {
		message = internalErrorMessage
	}
	w.Write([]byte(xml.Header))       //nolint:errcheck
	xml.NewEncoder(w).Encode(struct { //nolint:errcheck
		XMLName  xml.Name `xml:"Error"`
		Code     string   `xml:"Code"`
		Message  string   `xml:"Message"`
		Resource string   `xml:"Resource"`
	}{Code: code, Message: message, Resource: objectKey})
	flush(w)
}

// flush sends what w holds to the client, when it can.
func flush(w http.ResponseWriter) {
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// completionKeepalive is how often a completion still being assembled is sent
// a space, which keeps its connection open.
var completionKeepalive = 10 * time.Second

// completionErrors are the S3 errors of a completion that failed, by cause.
var completionErrors = []struct {
	cause error
	code  string
}{
	{object.ErrInvalidUploadID, "NoSuchUpload"},
	{object.ErrUploadNotFound, "NoSuchUpload"},
	{object.ErrInvalidPart, "InvalidPart"},
	{object.ErrInvalidPartOrder, "InvalidPartOrder"},
	{object.ErrBadDigest, "BadDigest"},
	{object.ErrInvalidChecksumRequest, "InvalidRequest"},
	{object.ErrPreconditionFailed, "PreconditionFailed"},
	{object.ErrMayOnlyCreate, "AccessDenied"},
	{object.ErrObjectNotFound, "NoSuchKey"},
	{object.ErrBucketNotFound, "NoSuchBucket"},
	{cluster.ErrClusterDegraded, "ServiceUnavailable"},
}

// completionErrorCode is the S3 error of a completion that failed.
func completionErrorCode(err error) string {
	for _, e := range completionErrors {
		if errors.Is(err, e.cause) {
			return e.code
		}
	}
	switch {
	case isQuotaExceeded(err):
		return "QuotaExceeded"
	case object.IsDiskFull(err):
		return "InsufficientStorage"
	}
	return "InternalError"
}

func (h *Handler) notifyCompletion(ctx context.Context, r *http.Request, bucketName, objectKey string, obj *object.Object) {
	tenantID := h.resolveBucketTenantID(r, bucketName)
	h.ObjectsChanged(ctx, tenantID, bucketName, ObjectChange{Key: objectKey, Event: "s3:ObjectCreated:CompleteMultipartUpload", ETag: obj.ETag, Size: obj.Size})
}

func (h *Handler) AbortMultipartUpload(w http.ResponseWriter, r *http.Request) {
	vars := mux.Vars(r)
	bucketName := vars["bucket"]
	objectKey := vars["object"]

	uploadID := r.URL.Query().Get("uploadId")
	if uploadID == "" {
		h.writeError(w, "InvalidArgument", "Upload ID is required", objectKey, r)
		return
	}

	logrus.WithFields(logrus.Fields{
		"bucket":   bucketName,
		"object":   objectKey,
		"uploadId": uploadID,
	}).Debug("S3 API: AbortMultipartUpload")

	if !h.requireUploadAction(w, r, bucketName, objectKey, uploadID, auth.ActionAbortMultipartUpload) {
		return
	}

	// An upload of this key finished already is aborted again, as in AWS,
	// with nothing left to do.
	if h.finishedUploadOf(r, uploadID, h.getBucketPath(r, bucketName), objectKey) != nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// The permission above was checked against the URL's key; every operation
	// below acts on uploadID alone. This ties the two together.
	if !h.requireUploadTarget(w, r, uploadID, h.getBucketPath(r, bucketName), objectKey) {
		return
	}

	// Abort the multipart upload
	if err := h.objectManager.AbortMultipartUpload(r.Context(), uploadID); err != nil {
		if err == object.ErrUploadNotFound {
			h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
			return
		}
		h.writeError(w, "InternalError", err.Error(), uploadID, r)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// UploadPartCopy implements S3 UploadPartCopy for copying parts of large files
// This is used by AWS CLI when copying files > 5MB between buckets
func (h *Handler) UploadPartCopy(w http.ResponseWriter, r *http.Request, uploadID string, partNumber int, copySource, copySourceRange string) {
	vars := mux.Vars(r)
	c := &objectCopy{destBucket: vars["bucket"], destKey: vars["object"]}
	var err error
	if c.sourceBucket, c.sourceKey, c.sourceVersionID, err = parseCopySourceHeader(copySource); err != nil {
		h.writeError(w, "InvalidArgument", "Invalid copy source format", uploadID, r)
		return
	}
	logrus.WithFields(logrus.Fields{
		"uploadId":     uploadID,
		"partNumber":   partNumber,
		"sourceBucket": c.sourceBucket,
		"sourceKey":    c.sourceKey,
		"sourceRange":  copySourceRange,
	}).Info("UploadPartCopy: Processing copy part")

	c.destTenantID = h.resolveBucketTenantID(r, c.destBucket)
	if !h.mayCopyInto(w, r, c) || !h.requireUploadExists(w, r, uploadID) || !h.withCustomerKeys(w, r, c) {
		return
	}
	sourceObj, reader, ok := h.openCopySource(w, r, c.sourceBucket, c.sourceKey, c.sourceVersionID, c.sourceCustomerKey)
	if !ok {
		return
	}
	defer reader.Close()
	partReader, ok := h.copyPartReader(w, r, reader, copySourceRange, sourceObj.Size, uploadID, partNumber)
	if !ok {
		return
	}

	logrus.WithFields(logrus.Fields{
		"uploadId":   uploadID,
		"partNumber": partNumber,
	}).Debug("UploadPartCopy: Uploading part with streaming")
	part, ok := h.uploadCopiedPart(w, r, c, uploadID, partNumber, partReader)
	if !ok {
		return
	}
	setWriteKeyHeaders(w.Header(), c.destCustomerKey)
	type CopyPartResult struct {
		XMLName      xml.Name `xml:"CopyPartResult"`
		LastModified s3Time   `xml:"LastModified"`
		ETag         string   `xml:"ETag"`
		Checksums
	}
	h.writeXMLResponse(w, http.StatusOK, CopyPartResult{LastModified: s3Time(time.Now()), ETag: QuoteETag(part.ETag),
		Checksums: checksumsOf(part.ChecksumAlgorithm, part.ChecksumValue)})
}

// uploadCopiedPart uploads what a part copy read as the part; it answers a
// refusal itself.
func (h *Handler) uploadCopiedPart(w http.ResponseWriter, r *http.Request, c *objectCopy, uploadID string, partNumber int, partReader io.Reader) (*object.Part, bool) {
	part, err := h.objectManager.UploadPart(object.WithWriteKey(r.Context(), c.destCustomerKey), uploadID, partNumber, partReader)
	switch {
	case err == nil:
		return part, true
	case errors.Is(err, object.ErrUploadNotFound):
		h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
	case h.writeCustomerKeyError(w, r, c.destKey, err):
	default:
		h.writeError(w, "InternalError", err.Error(), uploadID, r)
	}
	return nil, false
}

// requireUploadExists checks the multipart upload is there; it answers
// NoSuchUpload, or an internal error, itself.
func (h *Handler) requireUploadExists(w http.ResponseWriter, r *http.Request, uploadID string) bool {
	if h.metadataStore == nil {
		return true
	}
	_, err := h.metadataStore.GetMultipartUpload(r.Context(), uploadID)
	switch {
	case err == nil:
		return true
	case errors.Is(err, metadata.ErrUploadNotFound):
		h.writeError(w, "NoSuchUpload", "The specified multipart upload does not exist", uploadID, r)
	default:
		h.writeError(w, "InternalError", err.Error(), uploadID, r)
	}
	return false
}

// copyPartReader is what a part copies of its source: the range asked for,
// x-amz-copy-source-range, or all of it, streamed. It answers a range it
// cannot read itself.
func (h *Handler) copyPartReader(w http.ResponseWriter, r *http.Request, reader io.Reader, copySourceRange string, size int64, uploadID string, partNumber int) (io.Reader, bool) {
	if copySourceRange == "" {
		logrus.WithFields(logrus.Fields{
			"uploadId":   uploadID,
			"partNumber": partNumber,
			"sourceSize": size,
		}).Debug("UploadPartCopy: Streaming entire object")
		return reader, true
	}
	rangeStart, rangeEnd, err := parseCopySourceRange(copySourceRange, size)
	if errors.Is(err, errCopyRangeNotSatisfiable) {
		h.writeError(w, "InvalidRange", "The requested range is not satisfiable", uploadID, r)
		return nil, false
	}
	if err != nil {
		h.writeError(w, "InvalidArgument", fmt.Sprintf("Invalid copy source range: %v", err), uploadID, r)
		return nil, false
	}
	rangeSize := rangeEnd - rangeStart + 1
	logrus.WithFields(logrus.Fields{
		"uploadId":   uploadID,
		"partNumber": partNumber,
		"rangeStart": rangeStart,
		"rangeEnd":   rangeEnd,
		"rangeSize":  rangeSize,
	}).Debug("UploadPartCopy: Using range")
	if rangeStart > 0 {
		if _, err := io.CopyN(io.Discard, reader, rangeStart); err != nil {
			h.writeError(w, "InternalError", fmt.Sprintf("Failed to seek to range start: %v", err), uploadID, r)
			return nil, false
		}
	}
	return io.LimitReader(reader, rangeSize), true
}

// errCopyRangeNotSatisfiable is a copy range past the end of its source.
var errCopyRangeNotSatisfiable = errors.New("copy range not satisfiable")

// parseCopySourceRange parses S3 copy-source-range header
// Format: "bytes=start-end"
func parseCopySourceRange(rangeHeader string, objectSize int64) (int64, int64, error) {
	// Remove "bytes=" prefix
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, fmt.Errorf("invalid range format, must start with 'bytes='")
	}
	rangeSpec := strings.TrimPrefix(rangeHeader, "bytes=")

	// Split on dash
	parts := strings.Split(rangeSpec, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid range format, expected 'start-end'")
	}

	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid range start: %w", err)
	}

	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("invalid range end: %w", err)
	}

	if start < 0 || end < start {
		return 0, 0, fmt.Errorf("range out of bounds (start=%d, end=%d, size=%d)", start, end, objectSize)
	}
	if end >= objectSize {
		return 0, 0, errCopyRangeNotSatisfiable
	}

	return start, end, nil
}
