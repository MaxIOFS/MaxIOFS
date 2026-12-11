package s3compat

import (
	"bytes"
	"net/http"
	"regexp"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var s3TimeTag = regexp.MustCompile(`<(?:LastModified|CreationDate|Initiated)>([^<]*)</`)

// Every S3 document writes its times as AWS does: UTC, to the millisecond,
// whatever the server's time zone.
func TestS3TimesAreWrittenInUTCToTheMillisecond(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := t.Context()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "times", env.userID))
	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "times", &bucket.VersioningConfig{Status: "Enabled"}))
	obj, err := env.objectManager.PutObject(ctx, env.tenantID+"/times", "doc", bytes.NewReader([]byte("data")), http.Header{})
	require.NoError(t, err)
	want := obj.LastModified.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z")
	upload, err := env.objectManager.CreateMultipartUpload(ctx, env.tenantID+"/times", "parts", http.Header{})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/times/parts?partNumber=1&uploadId="+upload.UploadID, []byte("part"), nil).Code)
	copySource := map[string]string{"x-amz-copy-source": "/times/doc"}

	for name, c := range map[string]struct {
		method, path string
		headers      map[string]string
		exact        bool
	}{
		"ListObjectsV2":        {"GET", "/times/?list-type=2", nil, true},
		"ListObjectVersions":   {"GET", "/times?versions", nil, true},
		"ListParts":            {"GET", "/times/parts?uploadId=" + upload.UploadID, nil, false},
		"CopyObject":           {"PUT", "/times/zcopied", copySource, false},
		"UploadPartCopy":       {"PUT", "/times/parts?partNumber=2&uploadId=" + upload.UploadID, copySource, false},
		"ListBuckets":          {"GET", "/", nil, false},
		"ListMultipartUploads": {"GET", "/times?uploads", nil, false},
	} {
		w := env.sendSigned(c.method, c.path, nil, c.headers)
		require.Equal(t, http.StatusOK, w.Code, "%s: %s", name, w.Body.String())
		found := s3TimeTag.FindAllStringSubmatch(w.Body.String(), -1)
		require.NotEmpty(t, found, name)
		for _, m := range found {
			assert.Regexp(t, `^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z$`, m[1], name)
		}
		if c.exact {
			assert.Equal(t, want, found[0][1], name)
		}
	}

	// A retention sent in another zone is the same instant, given back in UTC.
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/locked", nil, map[string]string{"x-amz-bucket-object-lock-enabled": "true"}).Code)
	require.Equal(t, http.StatusOK, env.sendSigned("PUT", "/locked/held", []byte("x"), nil).Code)
	retention := []byte(`<Retention><Mode>GOVERNANCE</Mode><RetainUntilDate>2030-01-02T03:04:05.123-03:00</RetainUntilDate></Retention>`)
	w := env.sendSigned("PUT", "/locked/held?retention", retention, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	w = env.sendSigned("GET", "/locked/held?retention", nil, nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "<RetainUntilDate>2030-01-02T06:04:05.123Z</RetainUntilDate>")
}
