package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/replication"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A replication rule changed from the console keeps its destination secret
// when the console sends none, as it does when it switches a rule on or off:
// the console is never shown the secret. A new secret replaces it, and a
// change without a destination is refused and changes nothing.
func TestAReplicationRuleKeepsItsSecretWhenNoneIsSent(t *testing.T) {
	s := newClusterTestNode(t)
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	ctx := context.Background()
	require.NoError(t, s.replicationManager.CreateRule(ctx, testRule("rule-1", "src")))
	update := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rec := httptest.NewRecorder()
		s.handleUpdateReplicationRule(rec, mux.SetURLVars(consoleRequestWith(root, string(raw)), map[string]string{"ruleId": "rule-1"}))
		return rec
	}
	stored := func() *replication.ReplicationRule {
		t.Helper()
		rule, err := s.replicationManager.GetRule(ctx, "rule-1")
		require.NoError(t, err)
		return rule
	}
	// What the console sends to switch the rule off: the rule as it was shown.
	switchedOff := map[string]any{"destination_endpoint": "https://s3.example.com", "destination_bucket": "far",
		"destination_access_key": "ak", "enabled": false, "priority": 1, "mode": "realtime",
		"conflict_resolution": "last_write_wins", "replicate_deletes": true, "replicate_metadata": true}

	rec := update(switchedOff)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.NotContains(t, rec.Body.String(), "rule-secret", "the secret is never answered")
	assert.False(t, stored().Enabled)
	assert.Equal(t, "rule-secret", stored().DestinationSecretKey, "switched off, the rule keeps its secret")

	withSecret := maps.Clone(switchedOff)
	withSecret["destination_secret_key"] = "new-secret"
	require.Equal(t, http.StatusOK, update(withSecret).Code)
	assert.Equal(t, "new-secret", stored().DestinationSecretKey, "a new secret replaces it")

	for _, missing := range []string{"destination_endpoint", "destination_bucket", "destination_access_key"} {
		body := maps.Clone(switchedOff)
		delete(body, missing)
		assert.Equal(t, http.StatusBadRequest, update(body).Code, "without %s", missing)
	}
	assert.Equal(t, "https://s3.example.com", stored().DestinationEndpoint, "a refused change changes nothing")
	assert.Equal(t, "new-secret", stored().DestinationSecretKey)
}
