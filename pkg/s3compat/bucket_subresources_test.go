package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// s3Call is the status and body of an S3 request to the test environment.
func s3Call(t *testing.T, env *s3TestEnv, method, path, body string) (int, string) {
	t.Helper()
	req, w := env.makeS3Request(method, path, []byte(body))
	env.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// A bucket's Public Access Block is set, read back and removed over S3; a
// bucket without one answers NoSuchPublicAccessBlockConfiguration.
func TestS3PublicAccessBlock(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "pab", env.userID))
	const path = "/pab?publicAccessBlock"

	code, body := s3Call(t, env, "GET", path, "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, body, "NoSuchPublicAccessBlockConfiguration")
	code, _ = s3Call(t, env, "PUT", path, `<PublicAccessBlockConfiguration><BlockPublicAcls>true</BlockPublicAcls>`+
		`<IgnorePublicAcls>false</IgnorePublicAcls><BlockPublicPolicy>true</BlockPublicPolicy>`+
		`<RestrictPublicBuckets>false</RestrictPublicBuckets></PublicAccessBlockConfiguration>`)
	require.Equal(t, http.StatusOK, code)
	code, body = s3Call(t, env, "GET", path, "")
	require.Equal(t, http.StatusOK, code)
	for _, part := range []string{"<BlockPublicAcls>true</BlockPublicAcls>", "<IgnorePublicAcls>false</IgnorePublicAcls>",
		"<BlockPublicPolicy>true</BlockPublicPolicy>", "<RestrictPublicBuckets>false</RestrictPublicBuckets>"} {
		assert.Contains(t, body, part)
	}
	code, _ = s3Call(t, env, "PUT", path, "not xml")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = s3Call(t, env, "PUT", "/nowhere?publicAccessBlock", `<PublicAccessBlockConfiguration/>`)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = s3Call(t, env, "DELETE", path, "")
	require.Equal(t, http.StatusNoContent, code)
	code, _ = s3Call(t, env, "GET", path, "")
	assert.Equal(t, http.StatusNotFound, code, "removed")
}

// A bucket's website is set over S3 and read back as set: its index and error
// documents and its routing rules, with and without a condition. One without
// an index document is refused; a bucket without one answers
// NoSuchWebsiteConfiguration.
func TestS3BucketWebsite(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "site", env.userID))
	const path = "/site?website"
	const doc = `<WebsiteConfiguration><IndexDocument><Suffix>index.html</Suffix></IndexDocument>` +
		`<ErrorDocument><Key>error.html</Key></ErrorDocument><RoutingRules>` +
		`<RoutingRule><Condition><KeyPrefixEquals>docs/</KeyPrefixEquals></Condition>` +
		`<Redirect><ReplaceKeyPrefixWith>documents/</ReplaceKeyPrefixWith></Redirect></RoutingRule>` +
		`<RoutingRule><Redirect><HostName>www.example.test</HostName><HttpRedirectCode>301</HttpRedirectCode>` +
		`<Protocol>https</Protocol></Redirect></RoutingRule></RoutingRules></WebsiteConfiguration>`

	code, body := s3Call(t, env, "GET", path, "")
	assert.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, body, "NoSuchWebsiteConfiguration")
	code, body = s3Call(t, env, "PUT", path, `<WebsiteConfiguration><ErrorDocument><Key>e.html</Key></ErrorDocument></WebsiteConfiguration>`)
	assert.Equal(t, http.StatusBadRequest, code, "no index document")
	assert.Contains(t, body, "InvalidArgument")
	code, body = s3Call(t, env, "PUT", path, doc)
	require.Equal(t, http.StatusOK, code, body)
	code, body = s3Call(t, env, "GET", path, "")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, doc, body, "read back as set")

	code, _ = s3Call(t, env, "PUT", "/nowhere?website", doc)
	assert.Equal(t, http.StatusNotFound, code)
	code, _ = s3Call(t, env, "DELETE", path, "")
	require.Equal(t, http.StatusNoContent, code)
	code, _ = s3Call(t, env, "GET", path, "")
	assert.Equal(t, http.StatusNotFound, code, "removed")
}

// A bucket's inventory configurations are listed over S3 to whoever may read
// them.
func TestS3InventoryConfigurationsAreListed(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "inv-src", env.userID))
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "inv-dst", env.userID))
	env.handler.SetInventoryManager(&storedInventories{})
	const config = `<InventoryConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Id>daily</Id><IsEnabled>true</IsEnabled>` +
		`<Destination><S3BucketDestination><Bucket>arn:aws:s3:::inv-dst</Bucket><Format>CSV</Format></S3BucketDestination></Destination>` +
		`<Schedule><Frequency>Daily</Frequency></Schedule><IncludedObjectVersions>Current</IncludedObjectVersions></InventoryConfiguration>`

	code, body := s3Call(t, env, "GET", "/inv-src?inventory", "")
	require.Equal(t, http.StatusOK, code, body)
	assert.NotContains(t, body, "<InventoryConfiguration>", "none yet")
	code, body = s3Call(t, env, "PUT", "/inv-src?inventory&id=daily", config)
	require.Equal(t, http.StatusOK, code, body)
	code, body = s3Call(t, env, "GET", "/inv-src?inventory", "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "<Id>daily</Id>")
	assert.Contains(t, body, "<IsTruncated>false</IsTruncated>")
}

// The client webhooks are sent with refuses this machine and private
// networks, whatever the name resolves to.
func TestTheWebhookClientRefusesThisMachine(t *testing.T) {
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer inside.Close()
	resp, err := notifSSRFBlockingClient().Get(inside.URL)
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SSRF")
}
