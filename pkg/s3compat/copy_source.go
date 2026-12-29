package s3compat

import (
	"errors"
	"io"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
)

// requireCopySourceRead decides a copy's source as a GET of it; never anonymous.
func (h *Handler) requireCopySourceRead(w http.ResponseWriter, r *http.Request, sourceBucket, sourceKey, versionID string) bool {
	action := auth.ActionGetObject
	if versionID != "" {
		action = auth.ActionGetObjectVersion
	}
	ctx := bucket.WithVersion(r.Context(), versionID)
	tenantID := h.resolveBucketTenantID(r, sourceBucket)
	user, signed := auth.GetUserFromContext(ctx)
	if signed && h.userMayDo(ctx, user, tenantID, action, objectARN(sourceBucket, sourceKey), func() bool {
		return h.publicObjectRead(ctx, tenantID, sourceBucket, sourceKey, versionID)
	}) {
		return true
	}
	h.writeError(w, "AccessDenied", "Access Denied", sourceKey, r)
	return false
}

// objectCopy is a copy a request asks for: its source, read with
// sourceCustomerKey, and its destination, written with destCustomerKey.
// sourcePath and destPath are the paths of their buckets.
type objectCopy struct {
	sourceBucket, sourceKey, sourceVersionID string
	destBucket, destKey, destTenantID        string
	sourcePath, destPath                     string
	sourceCustomerKey, destCustomerKey       []byte
}

// mayCopyInto checks the caller may read the copy's source and write its
// destination; it answers a refusal itself.
func (h *Handler) mayCopyInto(w http.ResponseWriter, r *http.Request, c *objectCopy) bool {
	auth.NoteCopySource(r.Context(), auth.CopySource{Bucket: c.sourceBucket, Key: c.sourceKey})
	if !h.requireCopySourceRead(w, r, c.sourceBucket, c.sourceKey, c.sourceVersionID) {
		return false
	}
	user, userExists := auth.GetUserFromContext(r.Context())
	if !h.validateBucketWritePermission(r, user, userExists, c.destTenantID, c.destBucket, c.destKey) {
		h.writeError(w, "AccessDenied", "Access Denied", c.destKey, r)
		return false
	}
	return true
}

// withCustomerKeys gives the copy the customer keys of its source and of its
// destination the request sends; it answers a refusal itself.
func (h *Handler) withCustomerKeys(w http.ResponseWriter, r *http.Request, c *objectCopy) bool {
	var ok bool
	if c.sourceCustomerKey, ok = h.customerKey(w, r, copySourceKeyHeaders, c.sourceKey); !ok {
		return false
	}
	c.destCustomerKey, ok = h.writeCustomerKey(w, r, c.destBucket, c.destKey)
	return ok
}

// openCopySource opens the object a copy reads: the version asked for, or the
// latest, read with its customer key and held to the copy's
// x-amz-copy-source-if-* conditions. A source that is not there is NoSuchKey,
// a version that is not there NoSuchVersion, as in AWS. It answers a refusal
// itself; the caller closes the reader.
func (h *Handler) openCopySource(w http.ResponseWriter, r *http.Request, sourceBucket, sourceKey, versionID string, customerKey []byte) (*object.Object, io.ReadCloser, bool) {
	var versions []string
	if versionID != "" {
		versions = append(versions, versionID)
	}
	obj, reader, err := h.objectManager.GetObject(object.WithReadKey(r.Context(), customerKey), h.getBucketPath(r, sourceBucket), sourceKey, versions...)
	switch {
	case err == nil:
	case errors.Is(err, object.ErrObjectNotFound) && versionID != "":
		h.writeError(w, "NoSuchVersion", "The specified version does not exist", sourceKey, r)
		return nil, nil, false
	case errors.Is(err, object.ErrObjectNotFound):
		h.writeError(w, "NoSuchKey", "The specified source key does not exist", sourceKey, r)
		return nil, nil, false
	default:
		if !h.writeCustomerKeyError(w, r, sourceKey, err) && !h.writeDataUnavailable(w, r, sourceKey, err) {
			h.writeError(w, "InternalError", err.Error(), sourceKey, r)
		}
		return nil, nil, false
	}
	if h.writeCustomerKeyError(w, r, sourceKey, object.CheckCustomerKey(obj, customerKey)) || !h.validateCopySourceConditionals(w, r, obj, sourceKey) {
		reader.Close()
		return nil, nil, false
	}
	auth.NoteCopySource(r.Context(), auth.CopySource{Bucket: sourceBucket, Key: sourceKey, Read: true})
	return obj, reader, true
}
