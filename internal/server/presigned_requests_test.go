package server

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // G505: what a V2 signature is
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// presignedV4 is rawURL presigned for method as an SDK presigns it: header is
// what the signature covers besides the host.
func presignedV4(t *testing.T, c *s3.Client, method, rawURL string, header http.Header) string {
	t.Helper()
	ctx := context.Background()
	creds, err := c.Options().Credentials.Retrieve(ctx)
	require.NoError(t, err)
	req, err := http.NewRequest(method, rawURL, nil)
	require.NoError(t, err)
	for name, values := range header {
		req.Header[name] = values
	}
	q := req.URL.Query()
	q.Set("X-Amz-Expires", "300")
	req.URL.RawQuery = q.Encode()
	signed, _, err := v4.NewSigner().PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now(),
		func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true; o.DisableHeaderHoisting = true })
	require.NoError(t, err)
	return signed
}

// presignedV2 is the URL of resource (a path and the query a V2 signature
// covers) presigned for method; amzHeaders is their canonical form.
func presignedV2(t *testing.T, c *s3.Client, method, resource, amzHeaders string) string {
	t.Helper()
	creds, err := c.Options().Credentials.Retrieve(context.Background())
	require.NoError(t, err)
	expires := strconv.FormatInt(time.Now().Add(5*time.Minute).Unix(), 10)
	mac := hmac.New(sha1.New, []byte(creds.SecretAccessKey))
	fmt.Fprintf(mac, "%s\n\n\n%s\n%s%s", method, expires, amzHeaders, resource)
	q := url.Values{"AWSAccessKeyId": {creds.AccessKeyID}, "Expires": {expires},
		"Signature": {base64.StdEncoding.EncodeToString(mac.Sum(nil))}}
	sep := "?"
	if strings.Contains(resource, "?") {
		sep = "&"
	}
	return aws.ToString(c.Options().BaseEndpoint) + resource + sep + q.Encode()
}

// sendTo sends a request and gives its status, headers and body.
func sendTo(t *testing.T, method, rawURL, body string, header http.Header) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, strings.NewReader(body))
	require.NoError(t, err)
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close() //nolint:errcheck
	out, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, resp.Header, string(out)
}

// presignedBucket is a node with the versioned bucket "bkt", as its
// administrator's client.
func presignedBucket(t *testing.T, tweak func(*config.Config)) (*Server, *s3.Client) {
	t.Helper()
	s := newClusterTestNodeWith(t, tweak)
	c := sdkClient(t, s)
	ctx := context.Background()
	_, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("bkt")})
	require.NoError(t, err)
	_, err = c.PutBucketVersioning(ctx, &s3.PutBucketVersioningInput{Bucket: aws.String("bkt"),
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}})
	require.NoError(t, err)
	return s, c
}

// A multipart upload is done whole with presigned URLs, as a browser that
// uploads a large file does it.
func TestAMultipartUploadIsDoneWithPresignedURLs(t *testing.T) {
	_, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint) + "/bkt/large.bin"
	send := func(method, query, body string) (int, http.Header, string) {
		return sendTo(t, method, presignedV4(t, c, method, base+"?"+query, nil), body, nil)
	}

	status, _, out := send(http.MethodPost, "uploads=", "")
	require.Equal(t, http.StatusOK, status, out)
	var created struct{ UploadId string }
	require.NoError(t, xml.Unmarshal([]byte(out), &created))
	require.NotEmpty(t, created.UploadId)

	first := strings.Repeat("a", 5<<20)
	var complete bytes.Buffer
	complete.WriteString("<CompleteMultipartUpload>")
	for n, body := range []string{first, "the end"} {
		status, header, out := send(http.MethodPut, fmt.Sprintf("partNumber=%d&uploadId=%s", n+1, created.UploadId), body)
		require.Equal(t, http.StatusOK, status, out)
		require.NotEmpty(t, header.Get("ETag"))
		fmt.Fprintf(&complete, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", n+1, header.Get("ETag"))
	}
	complete.WriteString("</CompleteMultipartUpload>")

	status, _, out = send(http.MethodGet, "uploadId="+created.UploadId, "")
	require.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, 2, strings.Count(out, "<PartNumber>"), out)

	status, _, out = send(http.MethodPost, "uploadId="+created.UploadId, complete.String())
	require.Equal(t, http.StatusOK, status, out)
	got, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String("bkt"), Key: aws.String("large.bin")})
	require.NoError(t, err)
	body, err := io.ReadAll(got.Body)
	require.NoError(t, err)
	assert.Equal(t, first+"the end", string(body))

	status, _, out = send(http.MethodPost, "uploads=", "")
	require.Equal(t, http.StatusOK, status, out)
	require.NoError(t, xml.Unmarshal([]byte(out), &created))
	status, _, out = send(http.MethodDelete, "uploadId="+created.UploadId, "")
	assert.Equal(t, http.StatusNoContent, status, out)
}

// A presigned URL does what it was signed for, whatever request it is of.
func TestAPresignedURLServesAnyRequest(t *testing.T) {
	_, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint)
	put, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt"), Body: strings.NewReader("one")})
	require.NoError(t, err)

	tagging := "<Tagging><TagSet><Tag><Key>team</Key><Value>blue</Value></Tag></TagSet></Tagging>"
	for _, tc := range []struct {
		method, target, body string
		status               int
		contains             string
	}{
		{http.MethodGet, "/", "", 200, "<Name>bkt</Name>"},
		{http.MethodGet, "/bkt?list-type=2", "", 200, "<Key>k.txt</Key>"},
		{http.MethodGet, "/bkt?versions=", "", 200, "<Key>k.txt</Key>"},
		{http.MethodHead, "/bkt", "", 200, ""},
		{http.MethodGet, "/bkt?versioning=", "", 200, "Enabled"},
		{http.MethodPut, "/bkt/k.txt?tagging=", tagging, 200, ""},
		{http.MethodGet, "/bkt/k.txt?tagging=", "", 200, "blue"},
		{http.MethodGet, "/bkt/k.txt", "", 200, "one"},
		{http.MethodHead, "/bkt/k.txt", "", 200, ""},
		{http.MethodPut, "/bkt/new.txt", "new", 200, ""},
		{http.MethodDelete, "/bkt/k.txt?versionId=" + aws.ToString(put.VersionId), "", 204, ""},
		{http.MethodDelete, "/bkt/new.txt", "", 204, ""},
		{http.MethodPut, "/bkt2", "", 200, ""},
		{http.MethodDelete, "/bkt2", "", 204, ""},
	} {
		name := tc.method + " " + tc.target
		status, _, out := sendTo(t, tc.method, presignedV4(t, c, tc.method, base+tc.target, nil), tc.body, nil)
		assert.Equal(t, tc.status, status, "%s: %s", name, out)
		assert.Contains(t, out, tc.contains, name)
	}
	_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt"), VersionId: put.VersionId})
	assert.Error(t, err, "the version named is deleted")
}

// A presigned URL serves what it was signed for and nothing else: changed,
// expired, or signed by a user without the permission, it is refused.
func TestAPresignedURLOfASubresourceIsRefusedWhenItIsNotItsSigners(t *testing.T) {
	s, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint)
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt"), Body: strings.NewReader("one")})
	require.NoError(t, err)
	upload, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("bkt"), Key: aws.String("up.bin")})
	require.NoError(t, err)
	part := base + "/bkt/up.bin?partNumber=1&uploadId=" + aws.ToString(upload.UploadId)

	refused := func(name, method, rawURL string) {
		t.Helper()
		status, _, out := sendTo(t, method, rawURL, "x", nil)
		assert.Equal(t, http.StatusForbidden, status, "%s: %s", name, out)
	}
	signedPart := presignedV4(t, c, http.MethodPut, part, nil)
	refused("another part", http.MethodPut, strings.Replace(signedPart, "partNumber=1", "partNumber=2", 1))
	refused("another method", http.MethodGet, signedPart)
	refused("a subresource added", http.MethodGet, presignedV4(t, c, http.MethodGet, base+"/bkt/k.txt", nil)+"&tagging=")

	outsider := &auth.User{ID: "outsider", Username: "outsider", Status: auth.UserStatusActive,
		Roles: []string{auth.RoleUser}, CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}
	require.NoError(t, s.authManager.CreateUser(ctx, outsider))
	key, err := s.authManager.GenerateAccessKey(ctx, outsider.ID)
	require.NoError(t, err)
	theirs := s3.New(s3.Options{BaseEndpoint: c.Options().BaseEndpoint, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, "")})
	refused("an outsider's part", http.MethodPut, presignedV4(t, theirs, http.MethodPut, part, nil))
	refused("an outsider's listing", http.MethodGet, presignedV4(t, theirs, http.MethodGet, base+"/bkt?list-type=2", nil))

	expired, err := url.Parse(signedPart)
	require.NoError(t, err)
	q := expired.Query()
	q.Set("X-Amz-Date", time.Now().UTC().Add(-time.Hour).Format("20060102T150405Z"))
	expired.RawQuery = q.Encode()
	refused("an expired one", http.MethodPut, expired.String())

	parts, err := c.ListParts(ctx, &s3.ListPartsInput{Bucket: aws.String("bkt"), Key: aws.String("up.bin"), UploadId: upload.UploadId})
	require.NoError(t, err)
	assert.Empty(t, parts.Parts)
}

// Who holds a presigned URL adds no header to what was signed: with
// x-amz-copy-source it would read any object its signer reads.
func TestAPresignedURLTakesNoHeaderItsSignatureDoesNotCover(t *testing.T) {
	_, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint)
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("secret.txt"), Body: strings.NewReader("classified-content")})
	require.NoError(t, err)
	upload, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("bkt"), Key: aws.String("up.bin")})
	require.NoError(t, err)
	part := "/bkt/up.bin?partNumber=1&uploadId=" + aws.ToString(upload.UploadId)
	copySource := http.Header{"X-Amz-Copy-Source": {"/bkt/secret.txt"}}

	for name, signed := range map[string]string{
		"an object":           presignedV4(t, c, http.MethodPut, base+"/bkt/mine.txt", nil),
		"a part":              presignedV4(t, c, http.MethodPut, base+part, nil),
		"an object, by V2":    presignedV2(t, c, http.MethodPut, "/bkt/mine.txt", ""),
		"a part, signed V2":   presignedV2(t, c, http.MethodPut, part, ""),
		"a canned ACL's, V4":  presignedV4(t, c, http.MethodPut, base+"/bkt/mine.txt", nil),
		"a header signed not": presignedV4(t, c, http.MethodPut, base+"/bkt/mine.txt", http.Header{"X-Amz-Meta-A": {"1"}}),
	} {
		header := copySource.Clone()
		if strings.Contains(name, "ACL") {
			header = http.Header{"X-Amz-Acl": {"public-read"}}
		}
		if strings.Contains(name, "signed not") {
			header.Set("X-Amz-Meta-A", "1")
		}
		status, _, out := sendTo(t, http.MethodPut, signed, "", header)
		assert.Equal(t, http.StatusForbidden, status, "%s: %s", name, out)
	}
	_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("bkt"), Key: aws.String("mine.txt")})
	assert.Error(t, err, "nothing was written")

	// Signed, it is part of what the signer asked for.
	status, _, out := sendTo(t, http.MethodPut, presignedV4(t, c, http.MethodPut, base+"/bkt/copy4.txt", copySource), "", copySource)
	assert.Equal(t, http.StatusOK, status, out)
	status, _, out = sendTo(t, http.MethodPut, presignedV2(t, c, http.MethodPut, "/bkt/copy2.txt", "x-amz-copy-source:/bkt/secret.txt\n"), "", copySource)
	assert.Equal(t, http.StatusOK, status, out)
	for _, key := range []string{"copy4.txt", "copy2.txt"} {
		head, err := c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("bkt"), Key: aws.String(key)})
		require.NoError(t, err, key)
		assert.EqualValues(t, len("classified-content"), aws.ToInt64(head.ContentLength), key)
	}
	// What a client or a proxy adds to any request changes nothing of it.
	status, _, out = sendTo(t, http.MethodPut, presignedV4(t, c, http.MethodPut, base+"/bkt/plain.txt", nil), "x",
		http.Header{"X-Amz-Content-Sha256": {"UNSIGNED-PAYLOAD"}, "X-Amz-Cf-Id": {"abc"}, "Content-Type": {"text/plain"}})
	assert.Equal(t, http.StatusOK, status, out)
}

// A V2 signature does not cover every query parameter: what it leaves out
// does not turn the request into another one.
func TestAV2PresignedURLIsNotTurnedIntoAnotherRequest(t *testing.T) {
	_, c := presignedBucket(t, nil)
	ctx := context.Background()
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt"), Body: strings.NewReader("one"),
		Tagging: aws.String("team=blue")})
	require.NoError(t, err)
	upload, err := c.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("bkt"), Key: aws.String("up.bin")})
	require.NoError(t, err)

	for _, tc := range []struct{ method, resource, added string }{
		{http.MethodGet, "/bkt/k.txt", "tagging="},
		{http.MethodGet, "/bkt/k.txt", "attributes="},
		{http.MethodGet, "/bkt/k.txt", "retention="},
		{http.MethodGet, "/bkt/k.txt", "acl="},
		{http.MethodPut, "/bkt/k.txt", "legal-hold="},
		{http.MethodPut, "/bkt/k.txt", "retention="},
		{http.MethodPut, "/bkt/k.txt", "tagging="},
		{http.MethodDelete, "/bkt/k.txt", "tagging="},
		{http.MethodGet, "/bkt", "encryption="},
		{http.MethodGet, "/bkt", "ownershipControls="},
		{http.MethodDelete, "/bkt", "publicAccessBlock="},
		{http.MethodPut, "/bkt", "object-lock="},
	} {
		status, _, out := sendTo(t, tc.method, presignedV2(t, c, tc.method, tc.resource, "")+"&"+tc.added, "<x/>", nil)
		assert.Equal(t, http.StatusForbidden, status, "%s %s + %s: %s", tc.method, tc.resource, tc.added, out)
	}

	// What it covers is served.
	status, header, out := sendTo(t, http.MethodPut, presignedV2(t, c, http.MethodPut,
		"/bkt/up.bin?partNumber=1&uploadId="+aws.ToString(upload.UploadId), ""), "part", nil)
	assert.Equal(t, http.StatusOK, status, out)
	assert.NotEmpty(t, header.Get("ETag"))
	status, _, out = sendTo(t, http.MethodGet, presignedV2(t, c, http.MethodGet, "/bkt/k.txt?tagging", ""), "", nil)
	assert.Equal(t, http.StatusOK, status, out)
	assert.Contains(t, out, "blue")
	status, _, out = sendTo(t, http.MethodGet, presignedV2(t, c, http.MethodGet, "/bkt/k.txt", "")+"&download=1", "", nil)
	assert.Equal(t, http.StatusOK, status, "a parameter that asks for nothing is let be: %s", out)
}

// A presigned URL of a bucket named in its host is served: its signature is
// of the path without the bucket.
func TestAPresignedURLOfABucketNamedInItsHostIsServed(t *testing.T) {
	_, c := presignedBucket(t, func(cfg *config.Config) { cfg.PublicAPIURL = "http://s3.example.test:8080" })
	base := strings.TrimPrefix(aws.ToString(c.Options().BaseEndpoint), "http://")
	_, err := c.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("dir/k 1.txt"), Body: strings.NewReader("one")})
	require.NoError(t, err)

	get := func(host, target string) (int, string) {
		signed, err := url.Parse(presignedV4(t, c, http.MethodGet, "http://"+host+target, nil))
		require.NoError(t, err)
		req, err := http.NewRequest(http.MethodGet, "http://"+base+signed.RequestURI(), nil)
		require.NoError(t, err)
		req.Host = host
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close() //nolint:errcheck
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	status, out := get("bkt.s3.example.test:8080", "/dir/k%201.txt")
	assert.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, "one", out)
	status, out = get("s3.example.test:8080", "/bkt/dir/k%201.txt")
	assert.Equal(t, http.StatusOK, status, out)
}

// A browser's preflight carries the query of the presigned URL it is for, and
// no signature of its own: the bucket's CORS rules answer it.
func TestAPreflightOfAPresignedURLIsTheBucketsCORS(t *testing.T) {
	_, c := presignedBucket(t, nil)
	signed := presignedV4(t, c, http.MethodPut, aws.ToString(c.Options().BaseEndpoint)+"/bkt/k.txt", nil)
	preflight := http.Header{"Origin": {"https://app.example"}, "Access-Control-Request-Method": {"PUT"}}
	status, _, out := sendTo(t, http.MethodOptions, signed, "", preflight)
	assert.Equal(t, http.StatusForbidden, status)
	assert.Contains(t, out, "CORSResponse", "refused by its CORS rules, not by a signature")

	_, err := c.PutBucketCors(context.Background(), &s3.PutBucketCorsInput{Bucket: aws.String("bkt"), CORSConfiguration: &types.CORSConfiguration{
		CORSRules: []types.CORSRule{{AllowedOrigins: []string{"https://app.example"}, AllowedMethods: []string{"PUT"}, AllowedHeaders: []string{"*"}}}}})
	require.NoError(t, err)
	status, header, out := sendTo(t, http.MethodOptions, signed, "", preflight)
	assert.Equal(t, http.StatusOK, status, out)
	assert.Equal(t, "https://app.example", header.Get("Access-Control-Allow-Origin"))
}

// A key or a bucket is signed for like any other, whatever it is named after.
func TestARequestIsAuthenticatedWhateverItsKeyIsNamed(t *testing.T) {
	s, c := presignedBucket(t, nil)
	ctx := context.Background()
	for _, key := range []string{"health", "app/health.json", "site/auth/login", "auth/register/index.html"} {
		_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String(key), Body: strings.NewReader("one")})
		require.NoError(t, err, key)
		_, err = c.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String("bkt"), Key: aws.String(key)})
		require.NoError(t, err, key)
	}
	_, err := c.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String("health-data")})
	require.NoError(t, err)
	_, err = c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("health-data")})
	require.NoError(t, err)

	api := httptest.NewServer(s.httpServer.Handler)
	defer api.Close()
	status, _, _ := sendTo(t, http.MethodGet, api.URL+"/health", "", nil)
	assert.Equal(t, http.StatusOK, status, "the health check asks for no credentials")
}

// A presigned URL is its signer's: naming another access key beside the one
// that signed it, as either signature version names it, gives nobody else's
// access.
func TestAPresignedURLIsOfTheKeyThatSignedIt(t *testing.T) {
	s, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint)
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("secret.txt"), Body: strings.NewReader("classified-content")})
	require.NoError(t, err)
	admin, err := c.Options().Credentials.Retrieve(ctx)
	require.NoError(t, err)

	outsider := &auth.User{ID: "outsider", Username: "outsider", Status: auth.UserStatusActive,
		Roles: []string{auth.RoleUser}, CreatedAt: time.Now().Unix(), UpdatedAt: time.Now().Unix()}
	require.NoError(t, s.authManager.CreateUser(ctx, outsider))
	key, err := s.authManager.GenerateAccessKey(ctx, outsider.ID)
	require.NoError(t, err)
	theirs := s3.New(s3.Options{BaseEndpoint: c.Options().BaseEndpoint, Region: "us-east-1",
		Credentials: credentials.NewStaticCredentialsProvider(key.AccessKeyID, key.SecretAccessKey, "")})

	named := "X-Amz-Credential=" + url.QueryEscape(admin.AccessKeyID+"/20261210/us-east-1/s3/aws4_request")
	for name, signed := range map[string]string{
		"V2 naming a V4 key":           presignedV2(t, theirs, http.MethodGet, "/bkt/secret.txt", "") + "&" + named,
		"V2 naming another V2 key":     presignedV2(t, theirs, http.MethodGet, "/bkt/secret.txt", "") + "&AWSAccessKeyId=" + admin.AccessKeyID,
		"V4 naming a V2 key, signed":   presignedV4(t, theirs, http.MethodGet, base+"/bkt/secret.txt?AWSAccessKeyId="+admin.AccessKeyID, nil),
		"V4 naming a V2 key, unsigned": presignedV4(t, theirs, http.MethodGet, base+"/bkt/secret.txt", nil) + "&AWSAccessKeyId=" + admin.AccessKeyID,
	} {
		status, _, out := sendTo(t, http.MethodGet, signed, "", nil)
		assert.Equal(t, http.StatusForbidden, status, "%s: %s", name, out)
		assert.NotContains(t, out, "classified-content", name)
	}
}

// A presigned request about a multipart upload is made on the node the upload
// was started on, whichever node it reaches, as its signer's: the node it is
// sent on to takes the user of the first.
func TestAPresignedMultipartUploadWorksWhicheverNodeEachRequestReaches(t *testing.T) {
	c := newHACluster(t, 2, 2)
	a, b := c.nodes[0], c.nodes[1]
	ctx := context.Background()
	require.NoError(t, a.bucketManager.CreateBucket(ctx, "", "uploads", routingAdminID))
	upload, err := a.s3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String("uploads"), Key: aws.String("big")})
	require.NoError(t, err)

	base := aws.ToString(b.s3.Options().BaseEndpoint) + "/uploads/big?"
	id := "uploadId=" + url.QueryEscape(*upload.UploadId)
	status, header, out := sendTo(t, http.MethodPut, presignedV4(t, b.s3, http.MethodPut, base+"partNumber=1&"+id, nil), "the part", nil)
	require.Equal(t, http.StatusOK, status, out)
	body := "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" + header.Get("ETag") + "</ETag></Part></CompleteMultipartUpload>"
	status, _, out = sendTo(t, http.MethodPost, presignedV4(t, b.s3, http.MethodPost, base+id, nil), body, nil)
	require.Equal(t, http.StatusOK, status, out)
	for _, n := range c.nodes {
		assert.Equal(t, "the part", readBody(t, n.Server, "uploads", "big"))
	}
}

// A presigned URL whose query its signature and the router read differently is
// refused: a ";" separates parameters for the router alone, and a parameter
// added so would be another request, as its signer.
func TestAPresignedURLIsNotTurnedIntoAnotherRequestByItsQuery(t *testing.T) {
	_, c := presignedBucket(t, nil)
	ctx := context.Background()
	base := aws.ToString(c.Options().BaseEndpoint)
	_, err := c.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt"), Body: strings.NewReader("one"),
		Tagging: aws.String("team=blue")})
	require.NoError(t, err)

	const tags = `<Tagging><TagSet><Tag><Key>team</Key><Value>red</Value></Tag></TagSet></Tagging>`
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::bkt/*"}]}`
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/bkt/k.txt", ""},
		{http.MethodPut, "/bkt/k.txt", tags},
		{http.MethodDelete, "/bkt/k.txt", ""},
		{http.MethodPut, "/bkt", policy},
	} {
		for version, signed := range map[string]string{
			"V4": presignedV4(t, c, tc.method, base+tc.path, nil),
			"V2": presignedV2(t, c, tc.method, tc.path, ""),
		} {
			path, query, _ := strings.Cut(signed, "?")
			for _, added := range []string{"x;tagging", "x;tagging=", "x;acl", "x;policy", "x;a=%zz&y"} {
				for _, rawURL := range []string{signed + "&" + added, path + "?" + added + "&" + query} {
					status, _, out := sendTo(t, tc.method, rawURL, tc.body, nil)
					assert.Equal(t, http.StatusBadRequest, status, "%s %s %s + %s: %s", version, tc.method, tc.path, added, out)
				}
			}
		}
	}
	got, err := c.GetObjectTagging(ctx, &s3.GetObjectTaggingInput{Bucket: aws.String("bkt"), Key: aws.String("k.txt")})
	require.NoError(t, err)
	require.Len(t, got.TagSet, 1)
	assert.Equal(t, "blue", aws.ToString(got.TagSet[0].Value))
	_, err = c.GetBucketPolicy(ctx, &s3.GetBucketPolicyInput{Bucket: aws.String("bkt")})
	assert.Error(t, err, "no policy was set")
}
