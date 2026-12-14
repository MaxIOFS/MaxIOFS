package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tombstones is how many deletions of kind this node tells the others of.
func tombstones(t *testing.T, s *Server, kind, id string) int {
	t.Helper()
	var n int
	require.NoError(t, s.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM cluster_deletion_log WHERE entity_type = ? AND entity_id = ?`, kind, id).Scan(&n))
	return n
}

// A bucket is given to a user of its tenant, and to nobody else. Who had it
// loses its owner policy, on every node.
func TestABucketChangesOwner(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	_, member, _, _ := userUpdateFixture(t, s)
	before := consoleUserOf(t, s, "before", "", auth.RoleUser)
	after := consoleUserOf(t, s, "after", "", auth.RoleUser)
	for _, u := range []*auth.User{before, after} {
		require.NoError(t, s.authManager.(interface {
			PutIAMInlinePolicy(ctx context.Context, targetType, targetID, name, document string) error
		}).PutIAMInlinePolicy(ctx, auth.IAMTargetUser, u.ID, "all",
			`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`))
	}
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "moved", before.ID))
	s.backfillBucketOwnerPolicies(ctx)
	policies := func(user *auth.User) int {
		var n int
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM iam_inline_policies WHERE target_id = ? AND name = 'owner-moved'`, user.ID).Scan(&n))
		return n
	}
	require.Equal(t, 1, policies(before))
	owner := func() string {
		info, err := s.bucketManager.GetBucketInfo(ctx, "", "moved")
		require.NoError(t, err)
		return info.OwnerID
	}

	for body, why := range map[string]string{
		`{`:                              "not JSON",
		`{"ownerId":"` + after.ID + `"}`: "no type",
		`{"ownerType":"user"}`:           "nobody named",
		`{"ownerId":"acme","ownerType":"tenant"}`:            "a tenant",
		`{"ownerId":"nobody","ownerType":"user"}`:            "a user that does not exist",
		`{"ownerId":"` + member.ID + `","ownerType":"user"}`: "a user of another tenant",
	} {
		rec := settingCall(admin, s.handleUpdateBucketOwner, "moved", "", body)
		assert.Equal(t, http.StatusBadRequest, rec.Code, "%s: %s", why, rec.Body.String())
		assert.Equal(t, before.ID, owner(), why)
		if why == "no type" || why == "nobody named" {
			assert.Contains(t, rec.Body.String(), "ownerId and ownerType are required", why)
		}
	}
	body := `{"ownerId":"` + after.ID + `","ownerType":"user"}`
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handleUpdateBucketOwner, "nowhere", "", body).Code)
	rec := httptest.NewRecorder()
	s.handleUpdateBucketOwner(rec, mux.SetURLVars(consoleRequestWith(before, body), map[string]string{"bucket": "moved"}))
	assert.Equal(t, http.StatusForbidden, rec.Code, "without s3:PutBucketAcl")

	rec = settingCall(admin, s.handleUpdateBucketOwner, "moved", "", body)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, map[string]string{"bucketName": "moved", "ownerId": after.ID, "ownerType": "user"}, consoleData[map[string]string](t, rec, http.StatusOK))
	assert.Equal(t, after.ID, owner())
	assert.Zero(t, policies(before))
	assert.Equal(t, 1, policies(after))
	assert.Equal(t, 1, tombstones(t, s, cluster.EntityTypeIAMInlinePolicy,
		cluster.IAMInlinePolicyID(auth.IAMTargetUser, before.ID, "owner-moved")), "a node that still has it does not bring it back")

	require.Equal(t, http.StatusOK, settingCall(admin, s.handleUpdateBucketOwner, "moved", "", body).Code, "to who has it")
	assert.Equal(t, 1, policies(after))
	assert.Zero(t, tombstones(t, s, cluster.EntityTypeIAMInlinePolicy,
		cluster.IAMInlinePolicyID(auth.IAMTargetUser, after.ID, "owner-moved")))
	assert.Error(t, s.moveBucketOwnerPolicy(ctx, "moved", "", "nobody"), "a policy that cannot be written")
}

// A permission whose record cannot be read is not revoked: no tombstone would
// be written, and another node would bring it back.
func TestAPermissionIsRevokedOnlyWithItsTombstone(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	_, member, _, _ := userUpdateFixture(t, s)
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "shared", ""))
	require.NoError(t, s.authManager.GrantBucketAccess(ctx, "shared", member.ID, "", "read", admin.ID, 0))
	var id string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT id FROM bucket_permissions WHERE user_id = ?`, member.ID).Scan(&id))
	revoke := func(query string) int {
		req := mux.SetURLVars(requestAs(admin, map[string]string{"method": http.MethodDelete}, nil, ""), map[string]string{"bucket": "shared"})
		req.URL.RawQuery = query
		rec := httptest.NewRecorder()
		s.handleRevokeBucketPermission(rec, req)
		return rec.Code
	}

	_, err := s.db.ExecContext(ctx, `ALTER TABLE bucket_permissions RENAME COLUMN id TO id_gone`)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, revoke("userId="+member.ID))
	_, err = s.db.ExecContext(ctx, `ALTER TABLE bucket_permissions RENAME COLUMN id_gone TO id`)
	require.NoError(t, err)
	var left int
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM bucket_permissions WHERE id = ?`, id).Scan(&left))
	assert.Equal(t, 1, left, "still held")

	_, err = s.clusterManager.InitializeCluster(ctx, "n1", "", "https://127.0.0.1:8082")
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, revoke("userId="+member.ID))
	assert.Equal(t, 1, tombstones(t, s, cluster.EntityTypeBucketPermission, id))
	assert.Equal(t, http.StatusNoContent, revoke("userId="+member.ID), "already revoked")
}

// The access log names the operation by the parameters a request has, not by
// what their values hold.
func TestTheAccessLogNamesTheOperation(t *testing.T) {
	for _, tc := range []struct {
		method, target string
		object         bool
		copied         bool
		want           string
	}{
		{"GET", "/b", false, false, "REST.GET.BUCKET"},
		{"GET", "/b?uploads", false, false, "REST.GET.BUCKET.LISTMULTIPARTUPLOADS"},
		{"GET", "/b?versions&prefix=x", false, false, "REST.GET.BUCKET.VERSIONS"},
		{"GET", "/b?prefix=uploads/", false, false, "REST.GET.BUCKET"},
		{"GET", "/b?prefix=versions", false, false, "REST.GET.BUCKET"},
		{"HEAD", "/b", false, false, "REST.HEAD.BUCKET"},
		{"PUT", "/b", false, false, "REST.PUT.BUCKET"},
		{"DELETE", "/b", false, false, "REST.DELETE.BUCKET"},
		{"POST", "/b?delete", false, false, "REST.POST.BUCKET.DELETE"},
		{"POST", "/b?x=delete", false, false, "REST.POST.BUCKET"},
		{"OPTIONS", "/b", false, false, "OPTIONS"},
		{"GET", "/b/k", true, false, "REST.GET.OBJECT"},
		{"GET", "/b/k?response-content-disposition=select.txt", true, false, "REST.GET.OBJECT"},
		{"HEAD", "/b/k", true, false, "REST.HEAD.OBJECT"},
		{"PUT", "/b/k", true, false, "REST.PUT.OBJECT"},
		{"PUT", "/b/k", true, true, "REST.COPY.OBJECT"},
		{"PUT", "/b/k?partNumber=1&uploadId=u", true, true, "REST.PUT.PART"},
		{"DELETE", "/b/k", true, false, "REST.DELETE.OBJECT"},
		{"POST", "/b/k?restore", true, false, "REST.POST.OBJECT.RESTORE"},
		{"POST", "/b/k?uploads", true, false, "REST.INIT.UPLOAD"},
		{"POST", "/b/k?uploadId=restore", true, false, "REST.COMPLETE.UPLOAD"},
		{"POST", "/b/k?select&select-type=2", true, false, "REST.SELECT.OBJECT"},
		{"POST", "/b/k", true, false, "REST.POST.OBJECT"},
		{"OPTIONS", "/b/k?uploads", true, false, "OPTIONS"},
	} {
		req := httptest.NewRequest(tc.method, tc.target, nil)
		if tc.copied {
			req.Header.Set("x-amz-copy-source", "/a/k")
		}
		assert.Equal(t, tc.want, inferS3Operation(req, tc.object), "%s %s", tc.method, tc.target)
	}
}

// What a request gets wrong is not answered as an error of the server's.
func TestABucketThatDoesNotExistIsNotAServerError(t *testing.T) {
	s := newClusterTestNode(t)
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(context.Background(), "", "real", ""))
	for name, handler := range map[string]http.HandlerFunc{
		"folder size":   s.handleFolderSize,
		"zip":           s.handleDownloadZip,
		"recalculation": s.handleRecalculateBucketStats,
		"inventory":     s.handleDeleteBucketInventory,
	} {
		rec := settingCall(admin, handler, "nowhere", "", "")
		assert.Equal(t, http.StatusNotFound, rec.Code, "%s: %s", name, rec.Body.String())
	}
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handleDeleteBucketInventory, "real", "", "").Code, "an inventory never set")
	rec := httptest.NewRecorder()
	s.handleGeneratePresignedURL(rec, mux.SetURLVars(consoleRequestWith(admin, `{}`, "s3:*"), map[string]string{"bucket": "real", "object": "k"}))
	assert.Equal(t, http.StatusBadRequest, rec.Code, "no access key to sign with: %s", rec.Body.String())
}

// A replication rule is read and run by who may on the bucket it copies, in
// the rule's own tenant.
func TestAReplicationRuleIsReachedThroughItsBucket(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	_, member, _, _ := userUpdateFixture(t, s)
	require.NoError(t, s.replicationManager.CreateRule(ctx, testRule("mine", "src")))
	theirs := testRule("theirs", "other")
	theirs.TenantID = "acme"
	require.NoError(t, s.replicationManager.CreateRule(ctx, theirs))
	ask := func(user *auth.User, handler http.HandlerFunc, rule string, actions ...string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handler(rec, mux.SetURLVars(consoleRequestWith(user, `{`, actions...), map[string]string{"bucket": "src", "ruleId": rule}))
		return rec
	}

	for name, handler := range map[string]http.HandlerFunc{
		"read": s.handleGetReplicationRule, "update": s.handleUpdateReplicationRule, "delete": s.handleDeleteReplicationRule,
		"metrics": s.handleGetReplicationMetrics, "sync": s.handleTriggerReplicationSync,
	} {
		rec := httptest.NewRecorder()
		handler(rec, mux.SetURLVars(httptest.NewRequest(http.MethodGet, "/", nil), map[string]string{"ruleId": "mine"}))
		assert.Equal(t, http.StatusUnauthorized, rec.Code, name)
		assert.Equal(t, http.StatusNotFound, ask(admin, handler, "none").Code, name)
		assert.Equal(t, http.StatusForbidden, ask(admin, handler, "theirs").Code, "%s: a rule of a tenant", name)
		assert.Equal(t, http.StatusForbidden, ask(member, handler, "theirs").Code, "%s: without the permission", name)
	}

	assert.Equal(t, "src", consoleData[ReplicationRuleResponse](t, ask(admin, s.handleGetReplicationRule, "mine"), http.StatusOK).SourceBucket)
	assert.Equal(t, "other", consoleData[ReplicationRuleResponse](t,
		ask(member, s.handleGetReplicationRule, "theirs", auth.ActionGetBucketReplication), http.StatusOK).SourceBucket)
	metrics := func() map[string]any {
		return consoleData[map[string]any](t, ask(admin, s.handleGetReplicationMetrics, "mine"), http.StatusOK)
	}
	numbers := func(total, pending, completed, failed, bytes float64) map[string]any {
		return map[string]any{"rule_id": "mine", "total_objects": total, "pending_objects": pending,
			"completed_objects": completed, "failed_objects": failed, "bytes_replicated": bytes}
	}
	assert.Equal(t, numbers(0, 0, 0, 0, 0), metrics(), "a rule that has copied nothing")
	for status, bytes := range map[string]int{"pending": 0, "completed": 7, "failed": 0} {
		_, err := s.db.ExecContext(ctx, `INSERT INTO replication_queue (rule_id, tenant_id, bucket, object_key, action, status, bytes_replicated)
			VALUES ('mine', '', 'src', ?, 'PUT', ?, ?)`, status, status, bytes)
		require.NoError(t, err)
	}
	assert.Equal(t, numbers(3, 1, 1, 1, 7), metrics())

	require.Equal(t, http.StatusNoContent, ask(admin, s.handleDeleteReplicationRule, "mine").Code)
	assert.Equal(t, http.StatusNotFound, ask(admin, s.handleGetReplicationRule, "mine").Code)
}

// A folder's download token opens that folder's archive and no other.
func TestAFolderDownloadTokenOpensThatFolder(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	rec := settingCall(admin, s.handleCreateDownloadZipToken, "files", "tenantId=acme&prefix=docs/", "")
	token, _ := consoleData[map[string]any](t, rec, http.StatusOK)["token"].(string)
	user, err := s.authManager.ValidateDownloadToken(ctx, token, downloadZipResource("acme", "files", "docs/"))
	require.NoError(t, err)
	assert.Equal(t, admin.ID, user.ID)
	_, err = s.authManager.ValidateDownloadToken(ctx, token, downloadZipResource("acme", "files", ""))
	assert.Error(t, err, "the whole bucket")

	_, member, _, _ := userUpdateFixture(t, s)
	rec = httptest.NewRecorder()
	s.handleCreateDownloadZipToken(rec, mux.SetURLVars(consoleRequestWith(member, ""), map[string]string{"bucket": "files"}))
	assert.Equal(t, http.StatusForbidden, rec.Code)
}

// A bucket's encryption keeps what a request leaves out.
func TestABucketsEncryptionKeepsWhatIsLeftOut(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "enc", ""))
	put := func(body string, status int) {
		t.Helper()
		rec := settingCall(admin, s.handlePutBucketEncryption, "enc", "", body)
		require.Equal(t, status, rec.Code, rec.Body.String())
	}
	stored := func() *bucket.EncryptionConfig {
		info, err := s.bucketManager.GetBucketInfo(ctx, "", "enc")
		require.NoError(t, err)
		return info.Encryption
	}
	encryption := func(kind, key string, customerKeys bool) *bucket.EncryptionConfig {
		return &bucket.EncryptionConfig{Type: kind, KMSKeyID: key, CustomerKeysAllowed: customerKeys}
	}

	put(`{"customerKeysAllowed":true}`, http.StatusOK)
	assert.Equal(t, encryption("AES256", "", true), stored(), "of a bucket without one")
	put(`{"type":"aws:kms","kmsKeyId":"k1"}`, http.StatusOK)
	assert.Equal(t, encryption("aws:kms", "k1", true), stored())
	put(`{"customerKeysAllowed":false}`, http.StatusOK)
	assert.Equal(t, encryption("aws:kms", "k1", false), stored())
	for _, body := range []string{`{`, `{"type":"rot13"}`, `{"type":"aws:kms"}`} {
		put(body, http.StatusBadRequest)
	}
	assert.Equal(t, encryption("aws:kms", "k1", false), stored(), "a request refused changes nothing")
	put(`{"type":"AES256"}`, http.StatusOK)
	assert.Equal(t, encryption("AES256", "", false), stored())
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handlePutBucketEncryption, "nowhere", "", `{}`).Code)
	require.Equal(t, http.StatusNoContent, settingCall(admin, s.handleDeleteBucketEncryption, "enc", "", "").Code)
	assert.Nil(t, stored())
	assert.Equal(t, http.StatusNotFound, settingCall(admin, s.handleDeleteBucketEncryption, "nowhere", "", "").Code)
}

// A link is signed with a key that opens it: not with one turned off.
func TestALinkIsSignedWithAnActiveKey(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := consoleUserOf(t, s, "linker", "", auth.RoleUser)
	old, err := s.authManager.GenerateAccessKey(ctx, user.ID)
	require.NoError(t, err)
	off, err := s.authManager.GenerateAccessKey(ctx, user.ID)
	require.NoError(t, err)
	turn := func(id, status string) {
		_, err := s.db.ExecContext(ctx, `UPDATE access_keys SET status = ? WHERE access_key_id = ?`, status, id)
		require.NoError(t, err)
	}
	secrets := map[string]string{old.AccessKeyID: old.SecretAccessKey, off.AccessKeyID: off.SecretAccessKey}
	for id := range secrets {
		turn(old.AccessKeyID, auth.AccessKeyStatusInactive)
		turn(off.AccessKeyID, auth.AccessKeyStatusInactive)
		turn(id, auth.AccessKeyStatusActive)
		key, err := s.linkSigningKey(ctx, user.ID)
		require.NoError(t, err)
		assert.Equal(t, id, key.AccessKeyID)
		assert.Equal(t, secrets[id], key.SecretAccessKey, "the secret its owner signs with")
	}
	turn(old.AccessKeyID, auth.AccessKeyStatusInactive)
	turn(off.AccessKeyID, auth.AccessKeyStatusInactive)
	_, err = s.linkSigningKey(ctx, user.ID)
	assert.ErrorContains(t, err, "No active access key")
}

// The owner policies of a start: a bucket whose owner is gone does not stop
// the others, and a policy that gives more than its owner holds is cut.
func TestOwnerPoliciesAreWrittenPastOneThatFails(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	owner := consoleUserOf(t, s, "keeper", "", auth.RoleUser)
	const reads = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"*"}]}`
	const all = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:*","Resource":"*"}]}`
	for name, document := range map[string]string{"reads": reads, "owner-cut": all} {
		_, err := s.db.ExecContext(ctx, `INSERT INTO iam_inline_policies (target_type, target_id, name, document, created_at, updated_at)
			VALUES ('user', ?, ?, ?, 0, 0)`, owner.ID, name, document)
		require.NoError(t, err)
	}
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "gone", "nobody"))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "kept", owner.ID))

	s.backfillBucketOwnerPolicies(ctx)
	document := func(name string) string {
		var d string
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COALESCE(MAX(document), '') FROM iam_inline_policies WHERE name = ?`, name).Scan(&d))
		return d
	}
	assert.Contains(t, document("owner-kept"), "s3:GetObject")
	assert.Empty(t, document("owner-gone"))
	assert.NotContains(t, document("owner-cut"), "s3:*")
}

// A quota that makes no sense, or no bucket can have, is refused.
func TestABucketQuotaIsChecked(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active", MaxStorageBytes: 100}))
	tenantAdmin := consoleUserOf(t, s, "chief", "acme", auth.RoleTenantAdmin)
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "held", ""))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "free", ""))
	put := func(user *auth.User, name, body string, status int) bucketQuotaResponse {
		t.Helper()
		req := mux.SetURLVars(consoleRequestWith(user, body, auth.ActionPutBucketQuota), map[string]string{"bucket": name})
		rec := httptest.NewRecorder()
		s.handlePutBucketQuota(rec, req)
		require.Equal(t, status, rec.Code, "%s: %s", body, rec.Body.String())
		if status != http.StatusOK {
			return bucketQuotaResponse{}
		}
		return consoleData[bucketQuotaResponse](t, rec, status)
	}

	for _, body := range []string{"{", `{"maxSizeBytes":-1}`, `{"maxObjectCount":-1}`, `{"maxSizeBytes":101}`} {
		put(tenantAdmin, "held", body, http.StatusBadRequest)
	}
	info, err := s.bucketManager.GetBucketInfo(ctx, "acme", "held")
	require.NoError(t, err)
	assert.Nil(t, info.Quota)
	assert.Equal(t, &bucketQuotaPayload{MaxSizeBytes: 100}, put(tenantAdmin, "held", `{"maxSizeBytes":100}`, http.StatusOK).Quota, "all its tenant has")
	assert.Equal(t, &bucketQuotaPayload{MaxObjectCount: 3}, put(tenantAdmin, "held", `{"maxObjectCount":3}`, http.StatusOK).Quota)
	assert.Nil(t, put(tenantAdmin, "held", `{}`, http.StatusOK).Quota, "cleared")
	put(tenantAdmin, "nowhere", `{"maxSizeBytes":1}`, http.StatusNotFound)
	assert.Equal(t, &bucketQuotaPayload{MaxSizeBytes: 101}, put(admin, "free", `{"maxSizeBytes":101}`, http.StatusOK).Quota, "of no tenant")
}

// ACLs are turned off once the bucket's ACL grants others nothing.
func TestACLsGoOffOnlyOnAPrivateBucket(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "shown", ""))
	put := func(name, body string) int {
		return settingCall(admin, s.handlePutBucketOwnership, name, "", body).Code
	}
	assert.Equal(t, http.StatusBadRequest, put("shown", `{`))
	assert.Equal(t, http.StatusBadRequest, put("shown", `{"objectOwnership":"Everyone"}`))
	assert.Equal(t, http.StatusNotFound, put("nowhere", `{"objectOwnership":"ObjectWriter"}`))
	assert.Equal(t, http.StatusNotFound, put("nowhere", `{"objectOwnership":"BucketOwnerEnforced"}`))

	require.Equal(t, http.StatusOK, put("shown", `{"objectOwnership":"ObjectWriter"}`))
	require.NoError(t, s.bucketManager.SetBucketACL(ctx, "", "shown", &acl.ACL{Owner: acl.Owner{ID: "admin"}, Grants: acl.GetCannedACLGrants("public-read", "admin", "")}))
	assert.Equal(t, http.StatusBadRequest, put("shown", `{"objectOwnership":"BucketOwnerEnforced"}`), "it grants READ to everyone")
	require.NoError(t, s.bucketManager.SetBucketACL(ctx, "", "shown", &acl.ACL{Owner: acl.Owner{ID: "admin"}, Grants: acl.GetCannedACLGrants("private", "admin", "")}))
	assert.Equal(t, http.StatusOK, put("shown", `{"objectOwnership":"BucketOwnerEnforced"}`))
}

// The console reaches a bucket's settings only for who may: anyone else gets
// the refusal and nothing more, and changes nothing.
func TestABucketSettingIsReachedOnlyByWhoMay(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	stranger := consoleUserOf(t, s, "stranger", "", auth.RoleUser)
	lockedBucket(t, s, "", "guarded")
	require.NoError(t, s.bucketManager.SetOwnershipControls(ctx, "", "guarded",
		&bucket.OwnershipControlsConfig{ObjectOwnership: bucket.ObjectOwnershipObjectWriter}))
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":"*"},"Action":"s3:GetObject","Resource":"arn:aws:s3:::guarded/*"}]}`
	const tags = `<Tagging><TagSet><Tag><Key>a</Key><Value>b</Value></Tag></TagSet></Tagging>`
	const cors = `<CORSConfiguration><CORSRule><AllowedOrigin>*</AllowedOrigin><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>`
	const lifecycle = `<LifecycleConfiguration><Rule><ID>a</ID><Status>Enabled</Status><Filter><Prefix></Prefix></Filter><Expiration><Days>3</Days></Expiration></Rule></LifecycleConfiguration>`
	ask := func(handler http.HandlerFunc, user *auth.User, body string, actions ...string) *httptest.ResponseRecorder {
		req := mux.SetURLVars(consoleRequestWith(user, body, actions...), map[string]string{"bucket": "guarded"})
		req.Header.Set("x-amz-acl", "authenticated-read")
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}
	for _, setting := range []struct {
		name             string
		get, put, remove http.HandlerFunc
		body             string
	}{
		{"policy", s.handleGetBucketPolicy, s.handlePutBucketPolicy, s.handleDeleteBucketPolicy, policy},
		{"tags", s.handleGetBucketTagging, s.handlePutBucketTagging, s.handleDeleteBucketTagging, tags},
		{"CORS", s.handleGetBucketCors, s.handlePutBucketCors, s.handleDeleteBucketCors, cors},
		{"lifecycle", s.handleGetBucketLifecycle, s.handlePutBucketLifecycle, s.handleDeleteBucketLifecycle, lifecycle},
		{"encryption", s.handleGetBucketEncryption, s.handlePutBucketEncryption, s.handleDeleteBucketEncryption, `{"customerKeysAllowed":true}`},
		{"public access", s.handleGetPublicAccessBlock, s.handlePutPublicAccessBlock, s.handleDeletePublicAccessBlock, `{"ignorePublicAcls":true}`},
		{"ACL", s.handleGetBucketACL, s.handlePutBucketACL, nil, ""},
		{"ownership", s.handleGetBucketOwnership, s.handlePutBucketOwnership, nil, `{"objectOwnership":"BucketOwnerPreferred"}`},
		{"versioning", s.handleGetBucketVersioning, s.handlePutBucketVersioning, nil, `{"status":"Enabled"}`},
		{"Object Lock", s.handleGetObjectLockConfiguration, s.handlePutObjectLockConfiguration, nil, `{"mode":"GOVERNANCE","days":2}`},
		{"objects", s.handleListObjects, nil, nil, ""},
		{"search", s.handleSearchObjects, nil, nil, ""},
	} {
		show := func() string {
			rec := ask(setting.get, admin, "", "s3:*")
			require.Equal(t, http.StatusOK, rec.Code, "%s: %s", setting.name, rec.Body.String())
			require.NotEmpty(t, rec.Body.String(), setting.name)
			return rec.Body.String()
		}
		before := show()
		for _, handler := range []http.HandlerFunc{setting.get, setting.put, setting.remove} {
			if handler == nil {
				continue
			}
			rec := ask(handler, stranger, setting.body)
			assert.Equal(t, http.StatusForbidden, rec.Code, setting.name)
			assert.Equal(t, 1, strings.Count(rec.Body.String(), `"success"`), "%s: %s", setting.name, rec.Body.String())
		}
		assert.Equal(t, before, show(), "%s: unchanged", setting.name)
		if setting.put == nil {
			continue
		}
		rec := ask(setting.put, admin, setting.body, "s3:*")
		require.Less(t, rec.Code, 300, "%s: %s", setting.name, rec.Body.String())
		after := show()
		if setting.name != "versioning" {
			assert.NotEqual(t, before, after, setting.name)
		}
		if setting.remove != nil {
			rec := ask(setting.remove, admin, "", "s3:*")
			require.Equal(t, http.StatusNoContent, rec.Code, "%s: %s", setting.name, rec.Body.String())
			assert.Equal(t, before, show(), "%s: removed", setting.name)
		}
	}

	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "loose", ""))
	require.Equal(t, http.StatusOK, settingCall(admin, s.handlePutBucketVersioning, "loose", "", `{"status":"Suspended"}`).Code)
	versioning, err := s.bucketManager.GetVersioning(ctx, "", "loose")
	require.NoError(t, err)
	assert.Equal(t, "Suspended", versioning.Status)
}
