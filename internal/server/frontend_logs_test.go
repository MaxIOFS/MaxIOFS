package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/sirupsen/logrus"
	logrustest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A frontend log is written at its level when it reaches the level set, with
// who sent it as the server knows them: what the client says of itself never
// stands for the signed-in user.
func TestAFrontendLogNamesWhoTheServerKnows(t *testing.T) {
	s := newClusterTestNode(t)
	member := consoleUserOf(t, s, "member", "", auth.RoleUser)
	hook := logrustest.NewGlobal()
	post := func(body string) int {
		rec := httptest.NewRecorder()
		s.handlePostFrontendLogs(rec, consoleRequestWith(member, body))
		return rec.Code
	}
	frontend := func() []*logrus.Entry {
		var found []*logrus.Entry
		for _, e := range hook.AllEntries() {
			if e.Data["component"] == "frontend" {
				found = append(found, e)
			}
		}
		return found
	}

	require.NoError(t, s.settingsManager.Set("logging.frontend_level", "warn"))
	assert.Equal(t, http.StatusNoContent, post(`{"level":"info","message":"below the level"}`))
	assert.Empty(t, frontend())
	assert.Equal(t, http.StatusNoContent, post(`{"level":"warning","message":"a warning","context":{"userId":"admin","username":"admin","component":"backend","page":"buckets"}}`))
	logged := frontend()
	require.Len(t, logged, 1, "warning is warn")
	assert.Equal(t, logrus.WarnLevel, logged[0].Level)
	assert.Equal(t, "member", logged[0].Data["userId"], "the user signed in, not the one the client names")
	assert.Equal(t, "member", logged[0].Data["username"])
	assert.Equal(t, "buckets", logged[0].Data["page"], "the client's own context is kept")
	assert.Equal(t, http.StatusNoContent, post(`{"level":"error","message":"an error"}`))
	assert.Len(t, frontend(), 2)
	assert.Equal(t, logrus.ErrorLevel, frontend()[1].Level)

	assert.Equal(t, http.StatusBadRequest, post(`not json`))
	require.NoError(t, s.settingsManager.Set("logging.frontend_enabled", "false"))
	assert.Equal(t, http.StatusForbidden, post(`{"level":"error","message":"off"}`))
}
