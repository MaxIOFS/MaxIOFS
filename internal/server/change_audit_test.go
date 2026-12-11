package server

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// auditStep is a change made in the console and what the audit log keeps of
// it.
type auditStep struct {
	handler http.HandlerFunc
	vars    map[string]string
	query   string
	body    string
	want    string // event, action and resource
}

// makeAndAudit makes each change as admin and checks the audit log holds
// those, by admin, and no other.
func makeAndAudit(t *testing.T, s *Server, admin *auth.User, steps []auditStep) {
	t.Helper()
	s.auditManager.Flush()
	_, before, err := s.auditManager.GetLogs(context.Background(), &audit.AuditLogFilters{PageSize: 1})
	require.NoError(t, err)
	var want []string
	for _, step := range steps {
		req := mux.SetURLVars(consoleRequestWith(admin, step.body, "s3:*"), step.vars)
		req.URL.RawQuery = step.query
		req.Header.Set("x-amz-acl", "private")
		rec := httptest.NewRecorder()
		step.handler(rec, req)
		require.Less(t, rec.Code, 300, "%s: %s", step.want, rec.Body.String())
		want = append(want, step.want)
	}
	s.auditManager.Flush()
	logs, total, err := s.auditManager.GetLogs(context.Background(), &audit.AuditLogFilters{PageSize: 100})
	require.NoError(t, err)
	var got []string
	for _, e := range logs[:total-before] {
		got = append(got, e.EventType+" "+e.Action+" "+e.ResourceName)
		assert.Equal(t, admin.ID, e.UserID, e.EventType)
	}
	assert.ElementsMatch(t, want, got)
}

// Groups, identity providers, their mappings, the log targets and the keys of
// the encryption: each change is audited.
func TestEachAdministrativeChangeIsAudited(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	consoleUserOf(t, s, "member", "", auth.RoleUser)
	const directory = `"type":"ldap","status":"active","config":{"ldap":{"host":"127.0.0.1","port":389,"bind_dn":"cn=svc","bind_password":"x","user_search_base":"dc=example"}}}`

	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleCreateGroup, body: `{"name":"ops"}`, want: "group_created create ops"},
		{handler: s.handleCreateIDP, body: `{"name":"corp",` + directory, want: "identity_provider_created create corp"},
	})
	group, err := s.authManager.GetGroupByName(ctx, "ops", "")
	require.NoError(t, err)
	providers, err := s.idpManager.ListProviders(ctx, "")
	require.NoError(t, err)
	require.Len(t, providers, 1)
	ofGroup, ofProvider := map[string]string{"group": group.ID, "user": "member"}, map[string]string{"id": providers[0].ID}
	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleUpdateGroup, vars: ofGroup, body: `{"displayName":"Operations"}`, want: "group_updated update ops"},
		{handler: s.handleAddGroupMember, vars: ofGroup, body: `{"userId":"member"}`, want: "group_updated update ops"},
		{handler: s.handleRemoveGroupMember, vars: ofGroup, want: "group_updated update ops"},
		{handler: s.handleDeleteGroup, vars: ofGroup, want: "group_deleted delete ops"},
		{handler: s.handleUpdateIDP, vars: ofProvider, body: `{"name":"corporate",` + directory, want: "identity_provider_updated update corporate"},
		{handler: s.handleCreateGroupMapping, vars: ofProvider, body: `{"externalGroup":"cn=ops","role":"user"}`, want: "group_mapping_created create corporate"},
	})
	mappings, err := s.idpManager.ListGroupMappings(ctx, providers[0].ID)
	require.NoError(t, err)
	require.Len(t, mappings, 1)
	ofMapping := map[string]string{"id": providers[0].ID, "mapId": mappings[0].ID}
	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleUpdateGroupMapping, vars: ofMapping, body: `{"externalGroup":"cn=dev","role":"user"}`, want: "group_mapping_updated update corporate"},
		{handler: s.handleDeleteGroupMapping, vars: ofMapping, want: "group_mapping_deleted delete corporate"},
		{handler: s.handleDeleteIDP, vars: ofProvider, want: "identity_provider_deleted delete corporate"},
		{handler: s.handleCreateLoggingTarget, body: `{"name":"siem","type":"http","enabled":false,"url":"http://127.0.0.1:9/","filter_level":"info"}`, want: "setting_updated update siem"},
		{handler: s.handleRotateKEK, want: "encryption_key_rotated update "},
		{handler: s.handleDownloadRecoveryBundle, body: `{"passphrase":"a-strong-recovery-passphrase"}`, want: "recovery_bundle_downloaded update "},
	})
	var target string
	require.NoError(t, s.db.QueryRow("SELECT id FROM logging_targets WHERE name = 'siem'").Scan(&target))
	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleDeleteLoggingTarget, vars: map[string]string{"id": target}, want: "setting_updated update siem"},
	})
}

// Each change to the cluster and its nodes is audited.
func TestEachClusterChangeIsAudited(t *testing.T) {
	s := auditedNode(t)
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.clusterManager.AddNode(context.Background(), &cluster.Node{ID: "n2", Name: "east", Endpoint: "https://127.0.0.1:18083",
		APIURL: "https://127.0.0.1:18083", NodeToken: "t", Region: "us-east-1", Priority: 5}))
	class, node := map[string]string{"name": "GLACIER"}, map[string]string{"nodeId": "n2"}
	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleSetStorageClass, vars: class, body: `{"factor":1}`, want: "cluster_changed update cluster"},
		{handler: s.handleSetNodeStorageClass, vars: node, body: `{"storage_class":"GLACIER"}`, want: "cluster_node_updated update east"},
		{handler: s.handleDeleteStorageClass, vars: class, want: "cluster_changed update cluster"},
		{handler: s.handleUpdateClusterNode, vars: node, body: `{"name":"west","priority":3}`, want: "cluster_node_updated update west"},
		{handler: s.handleRemoveClusterNode, vars: node, want: "cluster_node_removed delete west"},
		{handler: s.handleLeaveCluster, want: "cluster_changed update cluster"},
	})
}

// Who owns a bucket and who may use it, and what the console changes of an
// object, are audited.
func TestAccessToABucketAndItsObjectsIsAudited(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	consoleUserOf(t, s, "member", "", auth.RoleUser)
	_, err := s.authManager.GenerateAccessKey(ctx, admin.ID)
	require.NoError(t, err)
	lockedBucket(t, s, "", "data")
	_, err = s.objectManager.PutObject(ctx, "data", "doc", bytes.NewReader([]byte("x")), http.Header{})
	require.NoError(t, err)
	doc := map[string]string{"bucket": "data", "object": "doc"}
	makeAndAudit(t, s, admin, []auditStep{
		{handler: s.handleUpdateBucketOwner, vars: doc, body: `{"ownerId":"member","ownerType":"user"}`, want: "bucket_owner_changed update data"},
		{handler: s.handleGrantBucketPermission, vars: doc, body: `{"userId":"member","permissionLevel":"read"}`, want: "permissions_changed update data"},
		{handler: s.handleRevokeBucketPermission, vars: doc, query: "userId=member", want: "permissions_changed update data"},
		{handler: s.handlePutObjectACL, vars: doc, want: "object_acl_changed update doc"},
		{handler: s.handlePutObjectLegalHold, vars: doc, body: `{"status":"ON"}`, want: "object_legal_hold_changed update doc"},
		{handler: s.handleShareObject, vars: doc, body: `{"expiresIn":60}`, want: "object_shared share doc"},
		{handler: s.handleDeleteShare, vars: doc, want: "object_share_deleted delete doc"},
	})
}
