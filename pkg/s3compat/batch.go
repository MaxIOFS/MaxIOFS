package s3compat

import (
	"cmp"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// DeleteObjectsRequest represents the XML structure for batch delete requests
type DeleteObjectsRequest struct {
	XMLName xml.Name         `xml:"Delete"`
	Quiet   bool             `xml:"Quiet"`
	Objects []ObjectToDelete `xml:"Object"`
}

// ObjectToDelete represents an object to delete in batch operations
type ObjectToDelete struct {
	Key       string `xml:"Key"`
	VersionId string `xml:"VersionId,omitempty"`
	ETag      string `xml:"ETag,omitempty"`
}

// DeleteObjectsResult represents the XML response for batch delete
type DeleteObjectsResult struct {
	XMLName xml.Name        `xml:"DeleteResult"`
	Deleted []DeletedObject `xml:"Deleted,omitempty"`
	Errors  []DeleteError   `xml:"Error,omitempty"`
}

// DeletedObject represents a successfully deleted object
type DeletedObject struct {
	Key                   string `xml:"Key"`
	VersionId             string `xml:"VersionId,omitempty"`
	DeleteMarker          bool   `xml:"DeleteMarker,omitempty"`
	DeleteMarkerVersionId string `xml:"DeleteMarkerVersionId,omitempty"`
}

// DeleteError represents an error during batch delete
type DeleteError struct {
	Key       string `xml:"Key"`
	Code      string `xml:"Code"`
	Message   string `xml:"Message"`
	VersionId string `xml:"VersionId,omitempty"`
}

// deleteRefusal is the S3 error of an object that could not be deleted: one
// Object Lock protects is refused, a cluster short of nodes is told to retry,
// and the rest is an internal error.
func deleteRefusal(err error) (code, message string) {
	var retained *object.RetentionError
	switch {
	case errors.As(err, &retained):
		return "AccessDenied", retained.Error()
	case errors.Is(err, object.ErrObjectUnderLegalHold):
		return "AccessDenied", "Object is under legal hold and cannot be deleted"
	case errors.Is(err, cluster.ErrClusterDegraded):
		return "ServiceUnavailable", "Cluster degraded — replication quorum unavailable, retry later"
	case errors.Is(err, object.ErrPreconditionFailed):
		return "PreconditionFailed", "At least one of the pre-conditions you specified did not hold"
	case errors.Is(err, object.ErrNothingToMatch):
		return "NoSuchKey", "The specified key does not exist"
	}
	return "InternalError", err.Error()
}

// DeleteObjects handles batch delete operations (S3 POST /?delete)
func (h *Handler) DeleteObjects(w http.ResponseWriter, r *http.Request) {
	logrus.Debug("S3 API: DeleteObjects (batch)")

	vars := mux.Vars(r)
	bucketName := vars["bucket"]

	if bucketName == "" {
		h.writeError(w, "InvalidBucketName", "Bucket name is required", r.URL.Path, r)
		return
	}
	asked, ok := h.deletesAsked(w, r)
	if !ok {
		return
	}
	logrus.WithFields(logrus.Fields{
		"bucket":       bucketName,
		"object_count": len(asked.Objects),
	}).Debug("Batch delete request received")

	// A missing bucket answers for the whole request, as in S3 — not once per key.
	tenantID := h.resolveBucketTenantID(r, bucketName)
	if _, err := h.bucketManager.GetBucketInfo(r.Context(), tenantID, bucketName); err != nil {
		h.writeBucketError(w, r, bucketName, err)
		return
	}

	// Process deletions sequentially to avoid concurrent metadata update conflicts.
	// This is more reliable than parallel processing with retries, especially under high load
	var result DeleteObjectsResult
	var changes []ObjectChange
	for _, obj := range asked.Objects {
		deleted, change, refused := h.deleteInBatch(r, tenantID, bucketName, obj)
		if refused != nil {
			result.Errors = append(result.Errors, *refused)
			continue
		}
		if !asked.Quiet {
			result.Deleted = append(result.Deleted, deleted)
		}
		if change != nil {
			changes = append(changes, *change)
		}
	}

	h.writeXMLResponse(w, http.StatusOK, result)
	logrus.Debugf("Batch delete completed: %d deleted, %d errors", len(result.Deleted), len(result.Errors))
	h.ObjectsChanged(r.Context(), tenantID, bucketName, changes...)
}

// deletesAsked are the objects the request asks to delete. False when it
// answered one that is not valid.
func (h *Handler) deletesAsked(w http.ResponseWriter, r *http.Request) (DeleteObjectsRequest, bool) {
	var asked DeleteObjectsRequest
	body, err := readS3ControlBody(w, r)
	if err != nil {
		h.writeError(w, "InvalidRequest", "Failed to read request body", r.URL.Path, r)
		return asked, false
	}
	defer r.Body.Close()
	if err := xml.Unmarshal(body, &asked); err != nil {
		h.writeError(w, "MalformedXML", fmt.Sprintf("Failed to parse XML: %v", err), r.URL.Path, r)
		return asked, false
	}
	if len(asked.Objects) == 0 {
		h.writeError(w, "MalformedXML", "No objects specified for deletion", r.URL.Path, r)
		return asked, false
	}
	if len(asked.Objects) > 1000 {
		h.writeError(w, "MalformedXML", "Cannot delete more than 1000 objects in a single request", r.URL.Path, r)
		return asked, false
	}
	return asked, true
}

// deleteInBatch deletes an object of a batch, or a version of it, and gives
// what it changed, or why it could not. One that is not there is deleted, as
// in S3, and changes nothing.
func (h *Handler) deleteInBatch(r *http.Request, tenantID, bucketName string, obj ObjectToDelete) (DeletedObject, *ObjectChange, *DeleteError) {
	ctx := r.Context()
	refused := func(code, message string) (DeletedObject, *ObjectChange, *DeleteError) {
		return DeletedObject{}, nil, &DeleteError{Key: obj.Key, Code: code, Message: message, VersionId: obj.VersionId}
	}
	if obj.Key == "" {
		return refused("InvalidArgument", "Object key cannot be empty")
	}
	user, userExists := auth.GetUserFromContext(ctx)
	if !h.checkDeleteObjectPermission(ctx, user, userExists, tenantID, bucketName, obj.Key, obj.VersionId) {
		return refused("AccessDenied", "Access Denied")
	}
	// The bypass is decided for each key, as a policy may grant it for some.
	bypass := r.Header.Get("x-amz-bypass-governance-retention") == "true"
	if bypass {
		if err := h.validateBypassGovernance(ctx, user, userExists, tenantID, bucketName, obj.Key); err != nil {
			return refused("AccessDenied", err.Error())
		}
	}

	d, err := h.deleteObject(object.WithDeleteIfMatch(ctx, obj.ETag), h.getBucketPath(r, bucketName), obj.Key, obj.VersionId, bypass)
	if errors.Is(err, object.ErrObjectNotFound) {
		return DeletedObject{Key: obj.Key, VersionId: obj.VersionId}, nil, nil
	}
	if err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucketName,
			"key":    obj.Key,
		}).Warn("Failed to delete object in batch operation")
		code, message := deleteRefusal(err)
		if code == "InternalError" {
			message = internalErrorMessage
		}
		return refused(code, message)
	}
	change := d.change()
	return d.result(), &change, nil
}

// result is the deletion as a batch delete answers it.
func (d objectDeletion) result() DeletedObject {
	deleted := DeletedObject{Key: d.key, VersionId: d.versionID, DeleteMarker: d.markerID != "" || d.wasMarker}
	if deleted.DeleteMarker {
		deleted.DeleteMarkerVersionId = cmp.Or(d.markerID, d.versionID)
	}
	return deleted
}
