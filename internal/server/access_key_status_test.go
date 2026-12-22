package server

// An access key is turned off and on as AWS does it, with IAM UpdateAccessKey
// or in the console: turned off it opens nothing, and it still counts in its
// tenant's quota. GetAccessKeyLastUsed tells when a key was last used. In a
// cluster the latest change of a key's status wins on every node.

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listedKeyStatus is the status IAM ListAccessKeys gives the only key of user.
func listedKeyStatus(t *testing.T, s *Server, caller, user *auth.User) string {
	t.Helper()
	rec := postIAMFormTo(t, s, url.Values{"Action": {"ListAccessKeys"}, "UserName": {user.Username}}, caller)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var answer struct {
		Keys []struct {
			Status string `xml:"Status"`
		} `xml:"ListAccessKeysResult>AccessKeyMetadata>member"`
	}
	require.NoError(t, xml.Unmarshal(rec.Body.Bytes(), &answer))
	require.Len(t, answer.Keys, 1)
	return answer.Keys[0].Status
}

// A key turned off with IAM UpdateAccessKey opens nothing until it is turned
// on again; ListAccessKeys tells which it is. Both changes are audited as
// made by the caller.
func TestAnAccessKeyTurnedOffOpensNothingUntilTurnedOn(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	svc := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	key, err := s.authManager.GenerateAccessKey(ctx, svc.ID)
	require.NoError(t, err)
	turn := func(status string) *httptest.ResponseRecorder {
		return postIAMFormTo(t, s, url.Values{"Action": {"UpdateAccessKey"}, "AccessKeyId": {key.AccessKeyID},
			"Status": {status}, "UserName": {svc.Username}}, admin)
	}
	opens := func() bool {
		_, err := s.authManager.ValidateCredentials(ctx, key.AccessKeyID, key.SecretAccessKey)
		return err == nil
	}
	audited := func(kind string, count int) {
		events := auditedEvents(t, s, kind)
		require.Len(t, events, count, kind)
		if count > 0 {
			assert.Equal(t, key.AccessKeyID, events[0].ResourceID, kind)
			assert.Equal(t, admin.ID, events[0].UserID, kind)
		}
	}

	rec := turn("Inactive")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "<UpdateAccessKeyResponse")
	assert.False(t, opens(), "turned off")
	assert.Equal(t, "Inactive", listedKeyStatus(t, s, admin, svc))
	audited(audit.EventTypeAccessKeyDeactivated, 1)
	audited(audit.EventTypeAccessKeyActivated, 0)

	rec = turn("Active")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.True(t, opens(), "turned on again")
	assert.Equal(t, "Active", listedKeyStatus(t, s, admin, svc))
	audited(audit.EventTypeAccessKeyActivated, 1)
}

// IAM UpdateAccessKey names a key of the user it names, or of the caller when
// it names none, and a status as AWS spells it; a user of another tenant does
// not exist for the caller.
func TestIAMUpdateAccessKeyRefusals(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	key, err := s.authManager.GenerateAccessKey(ctx, admin.ID)
	require.NoError(t, err)
	svc := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	svcKey, err := s.authManager.GenerateAccessKey(ctx, svc.ID)
	require.NoError(t, err)
	tenantAdmin := iamTenantAdmin("t1-admin", "t1")
	form := func(id, status string, more ...string) url.Values {
		f := url.Values{"Action": {"UpdateAccessKey"}}
		if id != "" {
			f.Set("AccessKeyId", id)
		}
		if status != "" {
			f.Set("Status", status)
		}
		if len(more) > 0 {
			f.Set("UserName", more[0])
		}
		return f
	}

	for _, tc := range []struct {
		name   string
		caller *auth.User
		form   url.Values
		status int
		code   string
	}{
		{"no key", admin, form("", "Inactive"), http.StatusBadRequest, "ValidationError"},
		{"no status", admin, form(key.AccessKeyID, ""), http.StatusBadRequest, "ValidationError"},
		{"a status AWS does not spell so", admin, form(key.AccessKeyID, "inactive"), http.StatusBadRequest, "ValidationError"},
		{"no such key", admin, form("AKIANOSUCHKEY", "Inactive"), http.StatusNotFound, "NoSuchEntity"},
		{"a key of another user than the caller", admin, form(svcKey.AccessKeyID, "Inactive"), http.StatusNotFound, "NoSuchEntity"},
		{"a key of another tenant", tenantAdmin, form(key.AccessKeyID, "Inactive", admin.Username), http.StatusNotFound, "NoSuchEntity"},
	} {
		rec := postIAMFormTo(t, s, tc.form, tc.caller)
		assert.Equal(t, []any{tc.status, tc.code}, []any{rec.Code, iamErrorCodeOf(t, rec.Body.String())}, tc.name)
	}
	for _, k := range []*auth.AccessKey{key, svcKey} {
		stored, err := s.authManager.GetAccessKey(ctx, k.AccessKeyID)
		require.NoError(t, err)
		assert.Equal(t, auth.AccessKeyStatusActive, stored.Status, "unchanged")
	}
}

// GetAccessKeyLastUsed tells the key's user and when the key was last used:
// N/A for what MaxIOFS does not record. A key of another tenant does not
// exist for the caller.
func TestGetAccessKeyLastUsedTellsWhenAKeyWasLastUsed(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	svc := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	key, err := s.authManager.GenerateAccessKey(ctx, svc.ID)
	require.NoError(t, err)
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "t1", Name: "t1", Status: auth.TenantStatusActive}))
	tenantAdmin := iamTenantAdmin("t1-admin", "t1")
	t1User := consoleUserOf(t, s, "t1-user", "t1", auth.RoleUser)
	t1Key, err := s.authManager.GenerateAccessKey(ctx, t1User.ID)
	require.NoError(t, err)
	type lastUsed struct {
		UserName string `xml:"GetAccessKeyLastUsedResult>UserName"`
		Date     string `xml:"GetAccessKeyLastUsedResult>AccessKeyLastUsed>LastUsedDate"`
		Service  string `xml:"GetAccessKeyLastUsedResult>AccessKeyLastUsed>ServiceName"`
		Region   string `xml:"GetAccessKeyLastUsedResult>AccessKeyLastUsed>Region"`
	}
	askAs := func(caller *auth.User, id string) lastUsed {
		rec := postIAMFormTo(t, s, url.Values{"Action": {"GetAccessKeyLastUsed"}, "AccessKeyId": {id}}, caller)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var answer lastUsed
		require.NoError(t, xml.Unmarshal(rec.Body.Bytes(), &answer))
		return answer
	}
	ask := func() lastUsed { return askAs(admin, key.AccessKeyID) }

	assert.Equal(t, lastUsed{UserName: svc.Username, Service: "N/A", Region: "N/A"}, ask(), "never used")
	assert.Equal(t, t1User.Username, askAs(tenantAdmin, t1Key.AccessKeyID).UserName, "a key of its tenant")

	_, err = s.authManager.ValidateCredentials(ctx, key.AccessKeyID, key.SecretAccessKey)
	require.NoError(t, err)
	used := ask()
	at, err := time.Parse(time.RFC3339, used.Date)
	require.NoError(t, err, used.Date)
	assert.WithinDuration(t, time.Now(), at, 5*time.Second)
	assert.Equal(t, svc.Username, used.UserName)

	for _, tc := range []struct {
		name   string
		caller *auth.User
		form   url.Values
		status int
		code   string
	}{
		{"no key", admin, url.Values{}, http.StatusBadRequest, "ValidationError"},
		{"no such key", admin, url.Values{"AccessKeyId": {"AKIANOSUCHKEY"}}, http.StatusNotFound, "NoSuchEntity"},
		{"a key of another tenant", tenantAdmin, url.Values{"AccessKeyId": {key.AccessKeyID}}, http.StatusNotFound, "NoSuchEntity"},
	} {
		tc.form.Set("Action", "GetAccessKeyLastUsed")
		rec := postIAMFormTo(t, s, tc.form, tc.caller)
		assert.Equal(t, []any{tc.status, tc.code}, []any{rec.Code, iamErrorCodeOf(t, rec.Body.String())}, tc.name)
	}
}

// A key turned off still counts in its tenant's quota, as an inactive key
// counts in AWS: turning keys off makes no room for more.
func TestAnAccessKeyTurnedOffStillCountsInItsTenantsQuota(t *testing.T) {
	s := auditedNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "small", Name: "small", Status: "active", MaxAccessKeys: 1}))
	member := consoleUserOf(t, s, "small-user", "small", auth.RoleUser)
	create := func() *httptest.ResponseRecorder {
		return postIAMFormTo(t, s, url.Values{"Action": {"CreateAccessKey"}, "UserName": {member.Username}}, admin)
	}

	require.Equal(t, http.StatusOK, create().Code)
	keys, err := s.authManager.ListAccessKeys(ctx, member.ID)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	rec := postIAMFormTo(t, s, url.Values{"Action": {"UpdateAccessKey"}, "AccessKeyId": {keys[0].AccessKeyID},
		"Status": {"Inactive"}, "UserName": {member.Username}}, admin)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = create()
	assert.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
	assert.Equal(t, "LimitExceeded", iamErrorCodeOf(t, rec.Body.String()))
}

// The console turns a key off and on under its owner's path, for its owner or
// who administers it, as it deletes one.
func TestTheConsoleTurnsAKeyOffAndOn(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	tenantAdmin, member, betaUser, _ := userUpdateFixture(t, s)
	admin := storedUser(t, s, "admin")
	key := func(owner string) string {
		created, err := s.authManager.GenerateAccessKey(ctx, owner)
		require.NoError(t, err)
		return created.AccessKeyID
	}
	set := func(caller *auth.User, owner, id, status string) int {
		return consoleAs(caller, s.handleUpdateAccessKey, http.MethodPut,
			map[string]string{"user": owner, "accessKey": id}, `{"status":"`+status+`"}`).Code
	}
	status := func(id string) string {
		stored, err := s.authManager.GetAccessKey(ctx, id)
		require.NoError(t, err)
		return stored.Status
	}

	members, betas := key(member.ID), key(betaUser.ID)
	for _, tc := range []struct {
		name      string
		caller    *auth.User
		owner, id string
		status    string
		code      int
	}{
		{"nobody", nil, member.ID, members, "inactive", http.StatusForbidden},
		{"a user, a key of another", betaUser, member.ID, members, "inactive", http.StatusForbidden},
		{"a tenant's administrator, a key of another tenant", tenantAdmin, betaUser.ID, betas, "inactive", http.StatusForbidden},
		{"no such key", admin, admin.ID, "AKIANOSUCHKEY", "inactive", http.StatusNotFound},
		{"under another user's path", admin, betaUser.ID, members, "inactive", http.StatusNotFound},
		{"no such status", admin, member.ID, members, "off", http.StatusBadRequest},
	} {
		assert.Equal(t, tc.code, set(tc.caller, tc.owner, tc.id, tc.status), tc.name)
	}
	assert.Equal(t, auth.AccessKeyStatusActive, status(members), "unchanged")
	assert.Equal(t, auth.AccessKeyStatusActive, status(betas), "unchanged")

	assert.Equal(t, http.StatusOK, set(member, member.ID, members, "inactive"), "its owner")
	assert.Equal(t, auth.AccessKeyStatusInactive, status(members))
	assert.Equal(t, http.StatusOK, set(tenantAdmin, member.ID, members, "active"), "its tenant's administrator")
	assert.Equal(t, auth.AccessKeyStatusActive, status(members))
	assert.Equal(t, http.StatusOK, set(admin, betaUser.ID, betas, "inactive"), "a global administrator")
	assert.Equal(t, auth.AccessKeyStatusInactive, status(betas))

	// A key deleted while it was being turned is not found.
	assert.ErrorIs(t, s.authManager.SetAccessKeyStatus(ctx, "AKIANOSUCHKEY", auth.AccessKeyStatusInactive), auth.ErrAccessKeyNotFound)
}

// A key's status sent by another node is taken when changed later than the
// one here; at the same second turning it off wins, so the nodes agree. The
// last use known here is kept.
func TestAKeysStatusFromAnotherNodeIsTakenWhenChangedLater(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	key, err := s.authManager.GenerateAccessKey(ctx, user.ID)
	require.NoError(t, err)
	var storedSecret string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT secret_access_key FROM access_keys WHERE access_key_id = ?`,
		key.AccessKeyID).Scan(&storedSecret))
	_, err = s.db.ExecContext(ctx, `UPDATE access_keys SET last_used = 500 WHERE access_key_id = ?`, key.AccessKeyID)
	require.NoError(t, err)
	send := func(status string, at int64) {
		lastUsed := int64(10)
		body, err := json.Marshal(cluster.AccessKeyData{AccessKeyID: key.AccessKeyID, SecretAccessKey: storedSecret,
			UserID: user.ID, Status: status, CreatedAt: key.CreatedAt, LastUsed: &lastUsed, UpdatedAt: at})
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		s.handleReceiveAccessKeySync(rec, createClusterAuthenticatedRequest(http.MethodPost,
			"/api/internal/cluster/access-key-sync", bytes.NewReader(body), "node-b"))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	status := func() string {
		stored, err := s.authManager.GetAccessKey(ctx, key.AccessKeyID)
		require.NoError(t, err)
		return stored.Status
	}

	send(auth.AccessKeyStatusInactive, 100)
	assert.Equal(t, auth.AccessKeyStatusInactive, status(), "changed later than here")
	send(auth.AccessKeyStatusActive, 50)
	assert.Equal(t, auth.AccessKeyStatusInactive, status(), "changed before")
	send(auth.AccessKeyStatusActive, 100)
	assert.Equal(t, auth.AccessKeyStatusInactive, status(), "the same second: off wins")
	send(auth.AccessKeyStatusActive, 101)
	assert.Equal(t, auth.AccessKeyStatusActive, status(), "turned on later")
	send(auth.AccessKeyStatusInactive, 101)
	assert.Equal(t, auth.AccessKeyStatusInactive, status(), "the same second: off wins")

	stored, err := s.authManager.GetAccessKey(ctx, key.AccessKeyID)
	require.NoError(t, err)
	assert.Equal(t, int64(500), stored.LastUsed, "the last use known here")
	assert.Equal(t, key.SecretAccessKey, stored.SecretAccessKey)
}

// A key turned here is newer than the copy it changes, even one another node
// stamped with a clock ahead of this one: every node takes the change.
func TestAKeyTurnedHereIsNewerThanTheCopyItChanges(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	user := consoleUserOf(t, s, "svc", "", auth.RoleUser)
	key, err := s.authManager.GenerateAccessKey(ctx, user.ID)
	require.NoError(t, err)
	ahead := time.Now().Add(time.Minute).Unix()
	_, err = s.db.ExecContext(ctx, `UPDATE access_keys SET updated_at = ? WHERE access_key_id = ?`, ahead, key.AccessKeyID)
	require.NoError(t, err)

	last := ahead
	for _, status := range []string{auth.AccessKeyStatusInactive, auth.AccessKeyStatusActive} {
		require.NoError(t, s.authManager.SetAccessKeyStatus(ctx, key.AccessKeyID, status))
		var at int64
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT updated_at FROM access_keys WHERE access_key_id = ?`, key.AccessKeyID).Scan(&at))
		assert.Greater(t, at, last, status)
		last = at
	}
}
