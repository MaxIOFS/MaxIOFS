package object

import (
	"net/http"
	"net/url"
	"strings"
)

// A multipart upload keeps, in one map until it completes, the object's storage
// fields, the client's user metadata and internal state. User metadata keeps its
// header prefix and internal state uses keys no header name can have (':'), so
// none of them can stand in for another.
const (
	uploadUserMetaPrefix = "x-amz-meta-"
	uploadCannedACL      = "acl:canned"
	uploadTagging        = "tagging:query"
	uploadPolicyPrefix   = "policy:"
)

// uploadStorageKeys are the storage fields an upload keeps: its content type,
// its class and the headers an object keeps.
var uploadStorageKeys = func() map[string]bool {
	keys := map[string]bool{"content-type": true, "storage-class": true}
	for _, h := range StoredHeaders {
		keys[strings.ToLower(h)] = true
	}
	return keys
}()

// uploadMetadata builds the map an upload keeps.
func uploadMetadata(storage, user map[string]string, cannedACL string) map[string]string {
	m := make(map[string]string, len(storage)+len(user)+1)
	for k, v := range storage {
		m[k] = v
	}
	for k, v := range user {
		m[uploadUserMetaPrefix+k] = v
	}
	if cannedACL != "" {
		m[uploadCannedACL] = cannedACL
	}
	return m
}

// uploadUserMetadata is the user metadata an upload keeps. An upload created
// before user metadata kept its prefix holds it under the bare name; its
// canned ACL was then kept as "x-amz-acl", which is not user metadata.
func uploadUserMetadata(m map[string]string) map[string]string {
	out := make(map[string]string)
	for k, v := range m {
		switch {
		case strings.HasPrefix(k, uploadUserMetaPrefix):
			out[strings.TrimPrefix(k, uploadUserMetaPrefix)] = v
		case uploadStorageKeys[k], strings.Contains(k, ":"), k == "x-amz-acl":
		default:
			out[k] = v
		}
	}
	return out
}

// uploadStorageMetadata is the storage fields an upload keeps.
func uploadStorageMetadata(m map[string]string) map[string]string {
	out := make(map[string]string, len(uploadStorageKeys))
	for k := range uploadStorageKeys {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// uploadTags are the tags the upload was started with, in its x-amz-tagging;
// nil when none.
func uploadTags(m map[string]string) *TagSet {
	values, err := url.ParseQuery(m[uploadTagging])
	if err != nil || len(values) == 0 {
		return nil
	}
	tags := &TagSet{Tags: make([]Tag, 0, len(values))}
	for key, vals := range values {
		tags.Tags = append(tags.Tags, Tag{Key: key, Value: vals[0]})
	}
	return tags
}

// uploadPolicyHeaders are the headers of its creation a bucket policy may test
// that an upload keeps for nothing else.
var uploadPolicyHeaders = []string{"x-amz-server-side-encryption", "x-amz-grant-full-control",
	"x-amz-grant-read", "x-amz-grant-write", "x-amz-grant-read-acp", "x-amz-grant-write-acp",
	"x-amz-server-side-encryption-customer-algorithm", "x-amz-storage-class"}

// UploadPolicyHeaders are the headers of its creation a bucket policy may
// test: its parts and its completion are decided with them too.
func UploadPolicyHeaders(m map[string]string) http.Header {
	headers := http.Header{}
	set := func(name, value string) {
		if value != "" {
			headers.Set(name, value)
		}
	}
	set("x-amz-acl", m[uploadCannedACL])
	set("x-amz-tagging", m[uploadTagging])
	for _, name := range uploadPolicyHeaders {
		set(name, m[uploadPolicyPrefix+name])
	}
	return headers
}
