package s3compat

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeErrorTo answers code for r as a handler does, and gives the response
// and its body.
func writeErrorTo(t *testing.T, r *http.Request, code, message, resource string) (*httptest.ResponseRecorder, Error) {
	t.Helper()
	w := httptest.NewRecorder()
	(&Handler{}).writeError(w, code, message, resource, r)
	var body Error
	if w.Body.Len() > 0 {
		require.NoError(t, xml.Unmarshal(w.Body.Bytes(), &body), w.Body.String())
	}
	return w, body
}

// Each S3 error answers its status, as AWS does; a code S3 does not name is a
// 500. Every code a handler answers is here.
func TestWriteErrorAnswersTheStatusOfEachCode(t *testing.T) {
	statuses := map[string]int{
		"AccessControlListNotSupported":                  http.StatusBadRequest,
		"AuthorizationQueryParametersError":              http.StatusBadRequest,
		"BadDigest":                                      http.StatusBadRequest,
		"EntityTooLarge":                                 http.StatusBadRequest,
		"EntityTooSmall":                                 http.StatusBadRequest,
		"IllegalVersioningConfigurationException":        http.StatusBadRequest,
		"InvalidArgument":                                http.StatusBadRequest,
		"InvalidBucketAclWithObjectOwnership":            http.StatusBadRequest,
		"InvalidBucketName":                              http.StatusBadRequest,
		"InvalidCompressionFormat":                       http.StatusBadRequest,
		"InvalidDigest":                                  http.StatusBadRequest,
		"InvalidEncryptionAlgorithmError":                http.StatusBadRequest,
		"InvalidPart":                                    http.StatusBadRequest,
		"InvalidPartOrder":                               http.StatusBadRequest,
		"InvalidPolicyDocument":                          http.StatusBadRequest,
		"InvalidRequest":                                 http.StatusBadRequest,
		"InvalidStorageClass":                            http.StatusBadRequest,
		"InvalidTag":                                     http.StatusBadRequest,
		"InvalidTargetBucketForLogging":                  http.StatusBadRequest,
		"InvalidURI":                                     http.StatusBadRequest,
		"KeyTooLongError":                                http.StatusBadRequest,
		"MalformedPOSTRequest":                           http.StatusBadRequest,
		"MalformedPolicy":                                http.StatusBadRequest,
		"MalformedXML":                                   http.StatusBadRequest,
		"MetadataTooLarge":                               http.StatusBadRequest,
		"OverMaxRecordSize":                              http.StatusBadRequest,
		"XAmzContentSHA256Mismatch":                      http.StatusBadRequest,
		"BucketAlreadyExists":                            http.StatusConflict,
		"BucketAlreadyOwnedByYou":                        http.StatusConflict,
		"BucketNotEmpty":                                 http.StatusConflict,
		"InvalidBucketState":                             http.StatusConflict,
		"OperationAborted":                               http.StatusConflict,
		"RestoreAlreadyInProgress":                       http.StatusConflict,
		"AccessDenied":                                   http.StatusForbidden,
		"AccountProblem":                                 http.StatusForbidden,
		"AllAccessDisabled":                              http.StatusForbidden,
		"InvalidAccessKeyId":                             http.StatusForbidden,
		"QuotaExceeded":                                  http.StatusForbidden,
		"RequestExpired":                                 http.StatusForbidden,
		"SignatureDoesNotMatch":                          http.StatusForbidden,
		"InsufficientStorage":                            http.StatusInsufficientStorage,
		"InternalError":                                  http.StatusInternalServerError,
		"NoSuchThing":                                    http.StatusInternalServerError,
		"MethodNotAllowed":                               http.StatusMethodNotAllowed,
		"NoSuchBucket":                                   http.StatusNotFound,
		"NoSuchBucketPolicy":                             http.StatusNotFound,
		"NoSuchCORSConfiguration":                        http.StatusNotFound,
		"NoSuchConfiguration":                            http.StatusNotFound,
		"NoSuchKey":                                      http.StatusNotFound,
		"NoSuchLifecycleConfiguration":                   http.StatusNotFound,
		"NoSuchObjectLockConfiguration":                  http.StatusNotFound,
		"NoSuchPublicAccessBlockConfiguration":           http.StatusNotFound,
		"NoSuchUpload":                                   http.StatusNotFound,
		"NoSuchVersion":                                  http.StatusNotFound,
		"NoSuchWebsiteConfiguration":                     http.StatusNotFound,
		"ObjectLockConfigurationNotFoundError":           http.StatusNotFound,
		"OwnershipControlsNotFoundError":                 http.StatusNotFound,
		"ReplicationConfigurationNotFoundError":          http.StatusNotFound,
		"ServerSideEncryptionConfigurationNotFoundError": http.StatusNotFound,
		"NotImplemented":                                 http.StatusNotImplemented,
		"PreconditionFailed":                             http.StatusPreconditionFailed,
		"InvalidPartNumber":                              http.StatusRequestedRangeNotSatisfiable,
		"InvalidRange":                                   http.StatusRequestedRangeNotSatisfiable,
		"ServiceUnavailable":                             http.StatusServiceUnavailable,
		"SlowDown":                                       http.StatusServiceUnavailable,
		"Unauthorized":                                   http.StatusUnauthorized,
	}
	for code, status := range statuses {
		w, body := writeErrorTo(t, httptest.NewRequest(http.MethodGet, "/b/k", nil), code, "m", "k")
		assert.Equal(t, status, w.Code, code)
		want := code
		if code == "RequestExpired" {
			want = "AccessDenied" // as AWS answers an expired URL
		}
		assert.Equal(t, want, body.Code)
		assert.Equal(t, "application/xml", w.Header().Get("Content-Type"), code)
		assert.NotEmpty(t, w.Header().Get("X-Amz-Request-Id"), code)
		assert.Equal(t, w.Header().Get("X-Amz-Request-Id"), body.RequestId, code)
	}
}

// The body names what the error is about as AWS does: the key of a key
// error, the bucket of a bucket error, else the resource.
func TestWriteErrorNamesWhatItIsAbout(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/b/k", nil)
	_, body := writeErrorTo(t, r, "NoSuchKey", "m", "photos/cat.jpg")
	assert.Equal(t, "photos/cat.jpg", body.Key)
	assert.Empty(t, body.BucketName+body.Resource)

	_, body = writeErrorTo(t, r, "NoSuchBucket", "m", "photos")
	assert.Equal(t, "photos", body.BucketName)
	assert.Empty(t, body.Key+body.Resource)

	_, body = writeErrorTo(t, r, "NoSuchCORSConfiguration", "m", "photos")
	assert.Equal(t, "photos", body.BucketName)

	_, body = writeErrorTo(t, r, "InvalidArgument", "m", "photos/cat.jpg")
	assert.Equal(t, "photos/cat.jpg", body.Resource)
	assert.Empty(t, body.Key+body.BucketName)
}

// An internal error tells the client nothing of the server: its detail stays
// in the log.
func TestWriteErrorTellsNothingOfAnInternalError(t *testing.T) {
	_, body := writeErrorTo(t, httptest.NewRequest(http.MethodGet, "/b/k", nil), "InternalError",
		"open /srv/maxiofs/data/b/k: permission denied", "k")
	assert.Equal(t, internalErrorMessage, body.Message)
}

// A HEAD is answered its status without a body, as HTTP requires.
func TestWriteErrorAnswersAHeadWithoutABody(t *testing.T) {
	w, _ := writeErrorTo(t, httptest.NewRequest(http.MethodHead, "/b/k", nil), "NoSuchKey", "m", "k")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Zero(t, w.Body.Len())
	assert.NotEmpty(t, w.Header().Get("X-Amz-Request-Id"))
}

// An auth error names the access key the request was signed with, from a V2
// or V4 presigned URL or a V2 header.
func TestWriteErrorNamesTheAccessKeyOfAnAuthError(t *testing.T) {
	cases := map[string]*http.Request{
		"AKV2QUERY": httptest.NewRequest(http.MethodGet, "/b/k?AWSAccessKeyId=AKV2QUERY&Signature=x", nil),
		"AKV4QUERY": httptest.NewRequest(http.MethodGet, "/b/k?X-Amz-Credential=AKV4QUERY%2F20260101%2Fus-east-1%2Fs3%2Faws4_request", nil),
	}
	header := httptest.NewRequest(http.MethodGet, "/b/k", nil)
	header.Header.Set("Authorization", "AWS AKV2HEADER:signature")
	cases["AKV2HEADER"] = header
	for want, r := range cases {
		_, body := writeErrorTo(t, r, "SignatureDoesNotMatch", "m", "k")
		assert.Equal(t, want, body.AWSAccessKeyId)
	}
	_, body := writeErrorTo(t, httptest.NewRequest(http.MethodGet, "/b/k", nil), "InvalidAccessKeyId", "m", "k")
	assert.Empty(t, body.AWSAccessKeyId, "none signed")
}

// An expired presigned URL is AccessDenied with when it expired, as AWS
// answers it.
func TestWriteErrorAnswersAnExpiredURLAsAWS(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/b/k?X-Amz-Date=20260101T000000Z&X-Amz-Expires=60", nil)
	w, body := writeErrorTo(t, r, "RequestExpired", "m", "k")
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Equal(t, "AccessDenied", body.Code)
	assert.Equal(t, "Request has expired", body.Message)
	assert.Equal(t, "60", body.XAmzExpires)
	assert.Equal(t, "2026-01-01T00:01:00Z", body.ExpiresDate)
	assert.NotEmpty(t, body.ServerTime)

	_, body = writeErrorTo(t, httptest.NewRequest(http.MethodGet, "/b/k?Expires=1767225600", nil), "RequestExpired", "m", "k")
	assert.Equal(t, "2026-01-01T00:00:00Z", body.ExpiresDate, "a V2 URL")
}
