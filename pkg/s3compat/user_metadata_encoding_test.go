package s3compat

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// User metadata that is not US-ASCII is read and answered as AWS documents it
// (UsingMetadata): a raw byte is the ISO-8859-1 character it names, an RFC 2047
// encoded word is decoded, and a value that is not US-ASCII comes back RFC 2047
// encoded. The raw value and its answer are AWS's own example.
func TestUserMetadataIsReadAndAnsweredAsAWSDocumentsIt(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(t.Context(), env.tenantID, "meta", env.userID))
	const raw, answered = "ÄMÄZÕÑ S3", "=?UTF-8?B?w4PChE3Dg8KEWsODwpXDg8KRIFMz?="

	write := func(method, path string, body []byte, headers map[string]string) {
		t.Helper()
		w := env.sendSigned(method, path, body, headers)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	}
	metaOf := func(path string) []string {
		t.Helper()
		got := env.sendSigned("GET", path, nil, nil)
		require.Equal(t, http.StatusOK, got.Code, got.Body.String())
		return got.Header()["x-amz-meta-nonascii"]
	}

	write("PUT", "/meta/raw", []byte("data"), map[string]string{"X-Amz-Meta-Nonascii": raw})
	assert.Equal(t, []string{answered}, metaOf("/meta/raw"), "raw bytes, as in AWS's example")
	write("PUT", "/meta/encoded", []byte("data"), map[string]string{"X-Amz-Meta-Nonascii": "=?UTF-8?B?w6k=?="})
	assert.Equal(t, []string{"=?UTF-8?B?w6k=?="}, metaOf("/meta/encoded"), "an encoded word is decoded, and encoded again")
	stored, err := env.objectManager.GetObjectMetadata(t.Context(), env.tenantID+"/meta", "encoded")
	require.NoError(t, err)
	assert.Equal(t, "é", stored.Metadata["nonascii"], "kept decoded, as the console shows it")
	write("PUT", "/meta/ascii", []byte("data"), map[string]string{"X-Amz-Meta-Nonascii": "plain"})
	assert.Equal(t, []string{"plain"}, metaOf("/meta/ascii"), "US-ASCII as is")
	// AWS's answers to raw UTF-8 (checked against it on Dec 13 2026): Q when
	// most characters are US-ASCII, and a long value split in encoded words.
	for raw, answered := range map[string]string{
		"Hello Worldé":                "=?UTF-8?Q?Hello_World=C3=83=C2=A9?=",
		strings.Repeat("a", 80) + "é": "=?UTF-8?Q?" + strings.Repeat("a", 41) + "?= =?UTF-8?Q?" + strings.Repeat("a", 39) + "=C3=83=C2=A9?=",
		strings.Repeat("é", 40):       strings.TrimSuffix(strings.Repeat("=?UTF-8?B?w4PCqcODwqnDg8Kpw4PCqcODwqnDg8Kpw4PCqcODwqnDg8Kpw4PCqQ==?= ", 4), " "),
	} {
		write("PUT", "/meta/long", []byte("data"), map[string]string{"X-Amz-Meta-Nonascii": raw})
		assert.Equal(t, []string{answered}, metaOf("/meta/long"), "AWS's answer to %q", raw)
	}

	write("PUT", "/meta/replaced", nil, map[string]string{"X-Amz-Copy-Source": "/meta/ascii",
		"X-Amz-Metadata-Directive": "REPLACE", "X-Amz-Meta-Nonascii": raw})
	assert.Equal(t, []string{answered}, metaOf("/meta/replaced"), "a copy given metadata reads it once")
	write("PUT", "/meta/copied", nil, map[string]string{"X-Amz-Copy-Source": "/meta/raw"})
	assert.Equal(t, []string{answered}, metaOf("/meta/copied"), "a copy keeps the metadata as stored")

	done := env.uploadInParts(t, "/meta/parts", map[string]string{"X-Amz-Meta-Nonascii": raw}, []byte("data"))
	require.Equal(t, http.StatusOK, done.Code, done.Body.String())
	assert.Equal(t, []string{answered}, metaOf("/meta/parts"), "an upload in parts")
}
