package s3compat

import (
	"errors"
	"io"
	"net/http"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/object"
)

// requireCopySourceRead checks the caller may read a copy's source: the
// version asked for needs s3:GetObjectVersion, the latest s3:GetObject.
func (h *Handler) requireCopySourceRead(w http.ResponseWriter, r *http.Request, sourceBucket, sourceKey, versionID string) bool {
	action := auth.ActionGetObject
	if versionID != "" {
		action = auth.ActionGetObjectVersion
	}
	return h.requireObjectS3ActionOnVersion(w, r, sourceBucket, sourceKey, action, versionID)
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
	return obj, reader, true
}
