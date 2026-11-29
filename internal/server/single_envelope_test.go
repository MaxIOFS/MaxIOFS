package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The list of tenants and the API root come in one envelope, as every
// console answer does: their data is what they hold.
func TestTenantsAndTheAPIRootComeInOneEnvelope(t *testing.T) {
	s := newClusterTestNode(t)
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	for handler, want := range map[string]func(*httptest.ResponseRecorder, *http.Request){
		"tenants": func(rec *httptest.ResponseRecorder, req *http.Request) { s.handleListTenants(rec, req) },
		"root":    func(rec *httptest.ResponseRecorder, req *http.Request) { s.handleAPIRoot(rec, req) },
	} {
		rec := httptest.NewRecorder()
		want(rec, consoleRequestWith(root, "", "*"))
		require.Equal(t, http.StatusOK, rec.Code, handler)
		var answer struct {
			Success bool            `json:"success"`
			Data    json.RawMessage `json:"data"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
		assert.True(t, answer.Success)
		var inner map[string]json.RawMessage
		if json.Unmarshal(answer.Data, &inner) == nil {
			_, wrapped := inner["success"]
			assert.False(t, wrapped, "%s: the data is not a second envelope: %s", handler, answer.Data)
		}
	}
}
