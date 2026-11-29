package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/logging"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A logging target is made, read, tested, changed and removed by a global
// administrator only. Its secrets are never shown: the console gets them
// masked, and a masked or empty secret sent back is the one stored, also when
// the console tests a target it edits.
func TestALoggingTargetKeepsItsSecrets(t *testing.T) {
	s := newClusterTestNode(t)
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	require.NoError(t, s.authManager.CreateTenant(context.Background(), &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	acmeAdmin := consoleUserOf(t, s, "acme-admin", "acme", auth.RoleTenantAdmin)
	var authorized, refused atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			refused.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authorized.Add(1)
	}))
	t.Cleanup(endpoint.Close)
	call := func(user *auth.User, handler http.HandlerFunc, id, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if user == nil {
			req = httptest.NewRequest(http.MethodPost, "/", nil)
		} else {
			req = consoleRequestWith(user, body)
		}
		rec := httptest.NewRecorder()
		handler(rec, mux.SetURLVars(req, map[string]string{"id": id}))
		return rec
	}
	type target struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Type      string `json:"type"`
		Enabled   bool   `json:"enabled"`
		URL       string `json:"url"`
		AuthToken string `json:"auth_token"`
		TLSKey    string `json:"tls_key"`
		Filter    string `json:"filter_level"`
	}

	made := consoleData[target](t, call(root, s.handleCreateLoggingTarget, "",
		`{"name":"web","type":"http","enabled":false,"url":"`+endpoint.URL+`","auth_token":"secret","tls_key":"KEY","filter_level":"info"}`), http.StatusCreated)
	require.NotEmpty(t, made.ID)
	listed := consoleData[struct {
		Targets []target `json:"targets"`
	}](t, call(root, s.handleListLoggingTargets, "", ""), http.StatusOK)
	require.Len(t, listed.Targets, 1)
	shown := listed.Targets[0]
	assert.Equal(t, "••••••••", shown.AuthToken, "masked")
	assert.Empty(t, shown.TLSKey, "never shown")
	assert.Equal(t, shown, consoleData[target](t, call(root, s.handleGetLoggingTarget, made.ID, ""), http.StatusOK))

	assert.Equal(t, http.StatusOK, call(root, s.handleTestLoggingTarget, made.ID, "").Code, "the stored target")
	edited, err := json.Marshal(shown)
	require.NoError(t, err)
	rec := call(root, s.handleTestLoggingTargetConfig, "", string(edited))
	assert.Equal(t, http.StatusOK, rec.Code, "the target edited, with its masked token: %s", rec.Body.String())
	assert.EqualValues(t, 2, authorized.Load())
	shown.ID = ""
	unsaved, err := json.Marshal(shown)
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, call(root, s.handleTestLoggingTargetConfig, "", string(unsaved)).Code,
		"a new target has no stored token to stand for")
	assert.EqualValues(t, 1, refused.Load())
	changedToken := &logging.TargetConfig{ID: made.ID, AuthToken: "other", TLSKey: "NEW"}
	withStoredSecrets(s.loggingManager.GetTargetStore(), changedToken)
	assert.Equal(t, "other", changedToken.AuthToken)
	assert.Equal(t, "NEW", changedToken.TLSKey)

	shown.ID, shown.Name = made.ID, "web-2"
	changed, err := json.Marshal(shown)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, call(root, s.handleUpdateLoggingTarget, made.ID, string(changed)).Code)
	stored, err := s.loggingManager.GetTargetStore().Get(made.ID)
	require.NoError(t, err)
	assert.Equal(t, "web-2", stored.Name)
	assert.Equal(t, "secret", stored.AuthToken, "the masked token sent back is the stored one")
	assert.Equal(t, "KEY", stored.TLSKey, "the key left empty is the stored one")
	assert.Equal(t, http.StatusBadRequest, call(root, s.handleUpdateLoggingTarget, made.ID, `not json`).Code)
	assert.Equal(t, http.StatusBadRequest, call(root, s.handleCreateLoggingTarget, "", `{"name":"","type":"nothing"}`).Code)

	for _, handler := range []http.HandlerFunc{s.handleListLoggingTargets, s.handleGetLoggingTarget, s.handleCreateLoggingTarget,
		s.handleUpdateLoggingTarget, s.handleDeleteLoggingTarget, s.handleTestLoggingTarget, s.handleTestLoggingTargetConfig} {
		assert.Equal(t, http.StatusForbidden, call(acmeAdmin, handler, made.ID, string(changed)).Code)
		assert.Equal(t, http.StatusForbidden, call(nil, handler, made.ID, string(changed)).Code)
	}

	require.Equal(t, http.StatusOK, call(root, s.handleDeleteLoggingTarget, made.ID, "").Code)
	assert.Equal(t, http.StatusNotFound, call(root, s.handleGetLoggingTarget, made.ID, "").Code)
	assert.Equal(t, http.StatusNotFound, call(root, s.handleDeleteLoggingTarget, made.ID, "").Code)
}
