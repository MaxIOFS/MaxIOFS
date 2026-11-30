package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bucket's CORS from the console: none is an empty configuration; the rules
// set are read back with their IDs and max age; a configuration S3 refuses is
// refused and changes nothing; a bucket that does not exist is not found.
func TestABucketsCORSFromTheConsole(t *testing.T) {
	s := newClusterTestNode(t)
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(context.Background(), "", "web", ""))
	read := func(bucketName string) *httptest.ResponseRecorder {
		return settingCall(admin, s.handleGetBucketCors, bucketName, "", "")
	}

	rec := read("web")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "<CORSConfiguration")
	assert.NotContains(t, rec.Body.String(), "<CORSRule", "none set")

	const rules = `<CORSConfiguration><CORSRule><ID>app</ID><AllowedOrigin>https://app.example.com</AllowedOrigin>` +
		`<AllowedMethod>GET</AllowedMethod><MaxAgeSeconds>600</MaxAgeSeconds></CORSRule></CORSConfiguration>`
	require.Equal(t, http.StatusOK, settingCall(admin, s.handlePutBucketCors, "web", "", rules).Code)
	rec = read("web")
	for _, part := range []string{"<ID>app</ID>", "<AllowedOrigin>https://app.example.com</AllowedOrigin>",
		"<AllowedMethod>GET</AllowedMethod>", "<MaxAgeSeconds>600</MaxAgeSeconds>"} {
		assert.Contains(t, rec.Body.String(), part)
	}
	assert.Equal(t, "application/xml", rec.Header().Get("Content-Type"))

	for _, refused := range []string{
		`not xml`,
		`<CORSConfiguration></CORSConfiguration>`,
		`<CORSConfiguration><CORSRule><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>`,
		`<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin></CORSRule></CORSConfiguration>`,
	} {
		assert.Equal(t, http.StatusBadRequest, settingCall(admin, s.handlePutBucketCors, "web", "", refused).Code, refused)
	}
	assert.Contains(t, read("web").Body.String(), "<ID>app</ID>", "a refused configuration changes nothing")

	assert.Equal(t, http.StatusNotFound, read("nowhere").Code)
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handlePutBucketCors, "nowhere", "", rules).Code)
	require.Equal(t, http.StatusNoContent, settingCall(admin, s.handleDeleteBucketCors, "web", "", "").Code)
	assert.NotContains(t, read("web").Body.String(), "<CORSRule", "deleted")
}

// A bucket's Object Ownership is read from the console: "" for a bucket
// without one, the one set, not found for a bucket that does not exist, and
// refused to a user who may not read the bucket.
func TestABucketsObjectOwnershipIsRead(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "docs", ""))
	ownership := func(user *auth.User, bucketName, query string) map[string]string {
		t.Helper()
		return consoleData[map[string]string](t, settingCall(user, s.handleGetBucketOwnership, bucketName, query, ""), http.StatusOK)
	}

	assert.Equal(t, map[string]string{"objectOwnership": ""}, ownership(admin, "docs", "tenantId=acme"), "none set: ACLs on")
	member := consoleUserOf(t, s, "member", "acme", auth.RoleUser)
	require.Equal(t, http.StatusOK, settingCall(member, s.handlePutBucketOwnership, "docs", "",
		`{"objectOwnership":"ObjectWriter"}`).Code)
	assert.Equal(t, "ObjectWriter", ownership(member, "docs", "")["objectOwnership"], "a member allowed to read it")
	assert.Equal(t, "ObjectWriter", ownership(admin, "docs", "tenantId=acme")["objectOwnership"], "a global administrator, auditing")

	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handleGetBucketOwnership, "nowhere", "", "").Code)
	rec := httptest.NewRecorder()
	s.handleGetBucketOwnership(rec, mux.SetURLVars(consoleRequestWith(member, ""), map[string]string{"bucket": "docs"}))
	assert.Equal(t, http.StatusForbidden, rec.Code, "a member allowed nothing")
}
