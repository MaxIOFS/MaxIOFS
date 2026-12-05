package auth

import (
	"net/http"
	"net/url"
	"strings"
)

// S3AuthHelper provides S3-specific authentication helpers
type S3AuthHelper struct {
	manager *authManager
}

// NewS3AuthHelper creates a new S3 auth helper
func NewS3AuthHelper(manager Manager) *S3AuthHelper {
	if am, ok := manager.(*authManager); ok {
		return &S3AuthHelper{manager: am}
	}
	return nil
}

// GetS3Action extracts S3 action from HTTP request.
func (s *S3AuthHelper) GetS3Action(r *http.Request) string {
	if action := S3ActionForRequest(r); action != "" {
		return action
	}
	return ActionGetObject
}

// GetResourceARN generates an ARN for the requested resource
func (s *S3AuthHelper) GetResourceARN(r *http.Request) string {
	return ResourceARNForRequest(r)
}

// S3ActionForRequest maps an S3 request to its IAM action name, or "" when the
// request is none it knows.
func S3ActionForRequest(r *http.Request) string {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		// Service level: GET / lists the caller's buckets.
		if r.Method == http.MethodGet {
			return ActionListAllMyBuckets
		}
		return ""
	}
	if _, key, _ := strings.Cut(path, "/"); key == "" {
		return bucketAction(r.Method, r.URL.Query())
	}
	return objectAction(r.Method, r.URL.Query())
}

// subresource is the action of each method on a subresource a query names:
// with value, only when the query gives it that value.
type subresource struct{ query, value, get, put, delete string }

func (s subresource) action(method string) string {
	switch method {
	case http.MethodGet:
		return s.get
	case http.MethodPut:
		return s.put
	case http.MethodDelete:
		return s.delete
	}
	return ""
}

// subresourceAction is the action of the first subresource of table that
// query names and method has an action on.
func subresourceAction(table []subresource, method string, query url.Values) string {
	for _, s := range table {
		if !query.Has(s.query) || (s.value != "" && query.Get(s.query) != s.value) {
			continue
		}
		if action := s.action(method); action != "" {
			return action
		}
	}
	return ""
}

func bucketAction(method string, query url.Values) string {
	if action := subresourceAction(bucketSubresourceActions, method, query); action != "" {
		return action
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		// HEAD bucket is an existence check, authorized as ListBucket
		// (same as AWS).
		return ActionListBucket
	case http.MethodPut:
		return ActionCreateBucket
	case http.MethodDelete:
		return ActionDeleteBucket
	case http.MethodPost:
		// POST /bucket?delete is the multi-object delete; a bare POST to a
		// bucket is a browser form upload.
		if query.Has("delete") {
			return ActionDeleteObject
		}
		return ActionPutObject
	}
	return ""
}

func objectAction(method string, query url.Values) string {
	if action := multipartAction(method, query); action != "" {
		return action
	}
	if action := subresourceAction(objectSubresourceActions, method, query); action != "" {
		return action
	}
	switch method {
	case http.MethodGet, http.MethodHead:
		if query.Has("versionId") {
			return ActionGetObjectVersion
		}
		return ActionGetObject
	case http.MethodPut:
		// Covers PutObject, UploadPart and UploadPartCopy — all writes of
		// object content, all authorized as PutObject.
		return ActionPutObject
	case http.MethodDelete:
		if query.Has("versionId") {
			return ActionDeleteObjectVersion
		}
		return ActionDeleteObject
	case http.MethodPost:
		return objectPostAction(query)
	}
	return ""
}

func objectPostAction(query url.Values) string {
	switch {
	case query.Has("uploads"):
		// CreateMultipartUpload writes object content, as
		// CompleteMultipartUpload (?uploadId) does.
		return ActionPutObject
	case query.Has("restore"):
		return ActionRestoreObject
	case query.Has("select"):
		return ActionGetObject
	}
	return ActionPutObject
}

// multipartAction is the action of a request on a multipart upload, "" for
// any other.
func multipartAction(method string, query url.Values) string {
	if method == http.MethodGet && query.Has("uploads") {
		return ActionListBucketMultipartUploads
	}
	if !query.Has("uploadId") {
		return ""
	}
	switch method {
	case http.MethodGet:
		return ActionListMultipartUploadParts
	case http.MethodDelete:
		return ActionAbortMultipartUpload
	case http.MethodPost:
		return ActionPutObject
	case http.MethodPut:
		if query.Has("partNumber") {
			return ActionPutObject
		}
	}
	return ""
}

// ResourceARNForRequest generates the S3 ARN of the resource a request targets.
func ResourceARNForRequest(r *http.Request) string {
	path := strings.TrimPrefix(r.URL.Path, "/")
	if path == "" {
		return "arn:aws:s3:::*"
	}

	pathParts := strings.Split(path, "/")
	if len(pathParts) == 1 || (len(pathParts) == 2 && pathParts[1] == "") {
		// Bucket resource
		return "arn:aws:s3:::" + pathParts[0]
	}

	// Object resource
	bucket := pathParts[0]
	object := strings.Join(pathParts[1:], "/")
	return "arn:aws:s3:::" + bucket + "/" + object
}

func isS3BatchDelete(r *http.Request) bool {
	path := strings.TrimPrefix(r.URL.Path, "/")
	return r.Method == http.MethodPost && r.URL.Query().Has("delete") &&
		!strings.Contains(strings.TrimSuffix(path, "/"), "/")
}

// Order matches the bucket routes, including requests with multiple subresources.
var bucketSubresourceActions = []subresource{
	{"location", "", ActionGetBucketLocation, "", ""},
	{"versioning", "", ActionGetBucketVersioning, ActionPutBucketVersioning, ""},
	{"policy", "", ActionGetBucketPolicy, ActionPutBucketPolicy, ActionDeleteBucketPolicy},
	{"policyStatus", "", ActionGetBucketPolicyStatus, "", ""},
	{"object-lock", "", ActionGetBucketObjectLockConfiguration, ActionPutBucketObjectLockConfiguration, ""},
	{"lifecycle", "", ActionGetBucketLifecycle, ActionPutBucketLifecycle, ActionDeleteBucketLifecycle},
	{"cors", "", ActionGetBucketCORS, ActionPutBucketCORS, ActionDeleteBucketCORS},
	{"tagging", "", ActionGetBucketTagging, ActionPutBucketTagging, ActionDeleteBucketTagging},
	{"acl", "", ActionGetBucketAcl, ActionPutBucketAcl, ""},
	{"versions", "", ActionListBucketVersions, "", ""},
	{"list-type", "2", ActionListBucket, "", ""},
	{"notification", "", ActionGetBucketNotification, ActionPutBucketNotification, ActionPutBucketNotification},
	{"website", "", ActionGetBucketWebsite, ActionPutBucketWebsite, ActionDeleteBucketWebsite},
	{"accelerate", "", ActionGetAccelerate, ActionPutAccelerate, ""},
	{"requestPayment", "", ActionGetRequestPayment, ActionPutRequestPayment, ""},
	{"encryption", "", ActionGetBucketEncryption, ActionPutBucketEncryption, ActionPutBucketEncryption},
	{"replication", "", ActionGetBucketReplication, ActionPutBucketReplication, ActionPutBucketReplication},
	{"logging", "", ActionGetBucketLogging, ActionPutBucketLogging, ""},
	{"publicAccessBlock", "", ActionGetBucketPublicAccess, ActionPutBucketPublicAccess, ActionPutBucketPublicAccess},
	{"ownershipControls", "", ActionGetBucketOwnership, ActionPutBucketOwnership, ActionPutBucketOwnership},
	{"inventory", "", ActionGetBucketInventory, ActionPutBucketInventory, ActionPutBucketInventory},
	{"uploads", "", ActionListBucketMultipartUploads, "", ""},
}

// Order matches the object routes' precedence.
var objectSubresourceActions = []subresource{
	{"retention", "", ActionGetObjectRetention, ActionPutObjectRetention, ""},
	{"legal-hold", "", ActionGetObjectLegalHold, ActionPutObjectLegalHold, ""},
	{"acl", "", ActionGetObjectAcl, ActionPutObjectAcl, ""},
	{"tagging", "", ActionGetObjectTagging, ActionPutObjectTagging, ActionDeleteObjectTagging},
}
