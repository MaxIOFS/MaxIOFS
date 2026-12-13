package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// settingCall is handler's answer to user, allowed every S3 action, changing
// a setting of bucketName with body.
func settingCall(user *auth.User, handler http.HandlerFunc, bucketName, query, body string) *httptest.ResponseRecorder {
	req := mux.SetURLVars(consoleRequestWith(user, body, "s3:*"), map[string]string{"bucket": bucketName})
	req.URL.RawQuery = query
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

// lockedBucket is a bucket of tenantID with versioning and Object Lock on.
func lockedBucket(t *testing.T, s *Server, tenantID, name string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.bucketManager.CreateBucket(ctx, tenantID, name, ""))
	require.NoError(t, s.bucketManager.SetVersioning(ctx, tenantID, name, &bucket.VersioningConfig{Status: "Enabled"}))
	require.NoError(t, s.bucketManager.SetObjectLockConfig(ctx, tenantID, name, &bucket.ObjectLockConfig{ObjectLockEnabled: true}))
}

// Each change of a bucket's settings is in the audit log, set or removed,
// with who made it and from where. What a bucket is created with is not a
// change, nor is one refused.
func TestABucketsSettingsChangesAreAudited(t *testing.T) {
	s := newClusterTestNodeWith(t, func(cfg *config.Config) { cfg.Audit.Enable = true })
	admin := storedUser(t, s, "admin")
	ask := func(handler http.HandlerFunc, body string, actions ...string) *httptest.ResponseRecorder {
		req := mux.SetURLVars(consoleRequestWith(admin, body, actions...), map[string]string{"bucket": "settings"})
		req.RemoteAddr = "198.51.100.7:4000"
		req.Header.Set("x-amz-acl", "public-read")
		rec := httptest.NewRecorder()
		s.policyRequestFacts(handler).ServeHTTP(rec, req)
		return rec
	}
	rec := ask(s.handleCreateBucket, `{"name":"settings","versioning":{"Status":"Enabled"},"objectLock":{"enabled":true},"publicAccessBlock":{}}`, "s3:*")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, http.StatusConflict, ask(s.handlePutBucketVersioning, `{"status":"Suspended"}`, "s3:*").Code)
	const (
		policy    = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::settings/*"}]}`
		tags      = `<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>`
		cors      = `<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>`
		lifecycle = `<LifecycleConfiguration><Rule><ID>a</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter><Expiration><Days>3</Days></Expiration></Rule></LifecycleConfiguration>`
		hook      = `{"rules":[{"id":"r1","enabled":true,"webhookUrl":"https://hooks.example.test/x","events":["s3:ObjectCreated:*"]}]}`
		inventory = `{"enabled":true,"frequency":"daily","format":"csv","destination_bucket":"reports","schedule_time":"06:15"}`
	)
	require.NoError(t, s.bucketManager.CreateBucket(context.Background(), "", "reports", ""))
	want := []string{"bucket_created create"}
	for _, tc := range []struct {
		event    string
		put, del http.HandlerFunc
		body     string
	}{
		{"bucket_ownership_controls_changed", s.handlePutBucketOwnership, nil, `{"objectOwnership":"ObjectWriter"}`},
		{"bucket_acl_changed", s.handlePutBucketACL, nil, ``},
		{"bucket_encryption_changed", s.handlePutBucketEncryption, s.handleDeleteBucketEncryption, `{"type":"AES256"}`},
		{"bucket_policy_changed", s.handlePutBucketPolicy, s.handleDeleteBucketPolicy, policy},
		{"bucket_public_access_block_changed", s.handlePutPublicAccessBlock, s.handleDeletePublicAccessBlock, `{"ignorePublicAcls":true}`},
		{"bucket_notification_changed", s.handlePutBucketNotification, s.handleDeleteBucketNotification, hook},
		{"bucket_object_lock_changed", s.handlePutObjectLockConfiguration, nil, `{"mode":"GOVERNANCE","days":2}`},
		{"bucket_versioning_changed", s.handlePutBucketVersioning, nil, `{"status":"Enabled"}`},
		{"bucket_lifecycle_changed", s.handlePutBucketLifecycle, s.handleDeleteBucketLifecycle, lifecycle},
		{"bucket_cors_changed", s.handlePutBucketCors, s.handleDeleteBucketCors, cors},
		{"bucket_website_changed", s.handlePutBucketWebsite, s.handleDeleteBucketWebsite, `{"indexDocument":"index.html"}`},
		{"bucket_quota_changed", s.handlePutBucketQuota, s.handleDeleteBucketQuota, `{"maxSizeBytes":1000000}`},
		{"bucket_tagging_changed", s.handlePutBucketTagging, s.handleDeleteBucketTagging, tags},
		{"bucket_inventory_changed", s.handlePutBucketInventory, s.handleDeleteBucketInventory, inventory},
	} {
		rec := ask(tc.put, tc.body, "s3:*")
		require.Less(t, rec.Code, 300, "%s: %s", tc.event, rec.Body.String())
		want = append(want, tc.event+" update")
		if tc.del != nil {
			rec := ask(tc.del, "", "s3:*")
			require.Less(t, rec.Code, 300, "%s: %s", tc.event, rec.Body.String())
			want = append(want, tc.event+" delete")
		}
	}
	var got []string
	s.auditManager.Flush()
	logs, _, err := s.auditManager.GetLogs(context.Background(), &audit.AuditLogFilters{PageSize: 100})
	require.NoError(t, err)
	for _, e := range logs {
		got = append(got, e.EventType+" "+e.Action)
		assert.Equal(t, "settings", e.ResourceName, e.EventType)
		assert.Equal(t, audit.ResourceTypeBucket, e.ResourceType, e.EventType)
		assert.Equal(t, admin.ID, e.UserID, e.EventType)
		assert.Equal(t, "198.51.100.7", e.IPAddress, e.EventType)
		if e.EventType == "bucket_object_lock_changed" {
			assert.Equal(t, map[string]any{"enabled": true, "mode": "GOVERNANCE", "days": 2.0}, e.Details)
		}
	}
	assert.ElementsMatch(t, want, got)
}

// The administrator of a tenant changes the default retention of its
// tenant's bucket, a global administrator does not; a retention AWS would
// refuse is refused, and so are a shorter one and one of another mode.
func TestARetentionIsChangedByTheTenantsAdministrator(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	tenantAdmin, _, _, _ := userUpdateFixture(t, s)
	admin := storedUser(t, s, "admin")
	lockedBucket(t, s, "acme", "worm")

	assert.Equal(t, http.StatusForbidden,
		settingCall(admin, s.handlePutObjectLockConfiguration, "worm", "tenantId=acme", `{"mode":"COMPLIANCE","days":5}`).Code)
	rec := settingCall(tenantAdmin, s.handlePutObjectLockConfiguration, "worm", "", `{"mode":"COMPLIANCE","days":5}`)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	acme, err := s.bucketManager.GetObjectLockConfig(ctx, "acme", "worm")
	require.NoError(t, err)
	require.NotNil(t, acme.Rule)
	assert.Equal(t, "COMPLIANCE", acme.Rule.DefaultRetention.Mode)
	require.NotNil(t, acme.Rule.DefaultRetention.Days)
	assert.Equal(t, 5, *acme.Rule.DefaultRetention.Days)

	for _, body := range []string{
		`{"mode":"COMPLIANCE","days":-1,"years":1}`,
		`{"mode":"COMPLIANCE","days":0}`,
		`{"mode":"FOO","days":9}`,
		`{"mode":"COMPLIANCE","days":4}`,
		`{"mode":"GOVERNANCE","days":9}`,
	} {
		assert.Equal(t, http.StatusBadRequest, settingCall(tenantAdmin, s.handlePutObjectLockConfiguration, "worm", "", body).Code, body)
	}
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handlePutObjectLockConfiguration, "nope", "", `{"mode":"COMPLIANCE","days":5}`).Code)
	acme, err = s.bucketManager.GetObjectLockConfig(ctx, "acme", "worm")
	require.NoError(t, err)
	assert.Equal(t, 5, *acme.Rule.DefaultRetention.Days, "refused changes change nothing")
}

// aclUnreadable is a bucket manager that cannot read a bucket's ACL.
type aclUnreadable struct {
	bucket.Manager
}

func (aclUnreadable) GetBucketACL(context.Context, string, string) (interface{}, error) {
	return nil, errors.New("the ACL could not be read")
}

// ACLs are not turned off for a bucket whose ACL cannot be read: it may grant
// others access.
func TestACLsAreNotTurnedOffBlind(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "acl-blind", ""))
	require.NoError(t, s.bucketManager.SetOwnershipControls(ctx, "", "acl-blind",
		&bucket.OwnershipControlsConfig{ObjectOwnership: bucket.ObjectOwnershipObjectWriter}))
	working := s.bucketManager
	s.bucketManager = aclUnreadable{working}

	rec := settingCall(admin, s.handlePutBucketOwnership, "acl-blind", "", `{"objectOwnership":"BucketOwnerEnforced"}`)
	assert.NotEqual(t, http.StatusOK, rec.Code, rec.Body.String())
	s.bucketManager = working
	ownership, err := working.GetOwnershipControls(ctx, "", "acl-blind")
	require.NoError(t, err)
	assert.Equal(t, bucket.ObjectOwnershipObjectWriter, ownership.ObjectOwnership)
}
