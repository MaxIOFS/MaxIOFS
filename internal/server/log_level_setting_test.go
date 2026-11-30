package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A log level changed in the console applies at once, on the node it is
// changed on, one setting or many at a time: no restart.
func TestALogLevelChangedInTheConsoleAppliesAtOnce(t *testing.T) {
	s := newClusterTestNode(t)
	root := consoleUserOf(t, s, "root", "", auth.RoleAdmin)
	previous := logrus.GetLevel()
	t.Cleanup(func() { logrus.SetLevel(previous) })

	req := mux.SetURLVars(consoleRequestWith(root, `{"value":"debug"}`, "*"), map[string]string{"key": "logging.level"})
	rec := httptest.NewRecorder()
	s.handleUpdateSetting(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, logrus.DebugLevel, logrus.GetLevel(), "one setting")

	rec = httptest.NewRecorder()
	s.handleBulkUpdateSettings(rec, consoleRequestWith(root, `{"settings":{"logging.level":"warn"}}`, "*"))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, logrus.WarnLevel, logrus.GetLevel(), "many at a time")
}
