package audit

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// auditSettings are the audit toggles set; the others are not set.
type auditSettings map[string]bool

func (s auditSettings) GetBool(key string) (bool, error) {
	if v, ok := s[key]; ok {
		return v, nil
	}
	return false, errors.New("not set")
}

func (auditSettings) GetInt(string) (int, error) { return 0, errors.New("not set") }

type failingStore struct{ Store }

func (failingStore) LogEvent(context.Context, *AuditEvent) error { return errors.New("disk full") }

func newLoggingManager(t *testing.T) (*Manager, *logtest.Hook) {
	t.Helper()
	logger, hook := logtest.NewNullLogger()
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "audit.db"), logger)
	require.NoError(t, err)
	m := NewManager(store, logger)
	t.Cleanup(func() { _ = m.Close() })
	return m, hook
}

func event(resourceType string) *AuditEvent {
	return &AuditEvent{UserID: "u", Username: "ana", EventType: EventTypeLoginSuccess, Action: ActionLogin,
		Status: StatusSuccess, ResourceType: resourceType}
}

func stored(t *testing.T, m *Manager) int {
	t.Helper()
	m.Flush()
	_, total, err := m.GetLogs(context.Background(), &AuditLogFilters{Page: 1, PageSize: 10})
	require.NoError(t, err)
	return total
}

// An event is kept unless the audit, or its kind (S3 object operations or
// the console's), is turned off; a toggle not set keeps it.
func TestAnEventIsKeptUnlessItsAuditIsOff(t *testing.T) {
	for _, tc := range []struct {
		settings        auditSettings
		object, console bool
	}{
		{nil, true, true},
		{auditSettings{}, true, true},
		{auditSettings{"audit.enabled": false}, false, false},
		{auditSettings{"audit.enabled": true, "audit.log_s3_operations": false}, false, true},
		{auditSettings{"audit.log_console_operations": false}, true, false},
	} {
		for resourceType, kept := range map[string]bool{ResourceTypeObject: tc.object, ResourceTypeUser: tc.console} {
			m, _ := newLoggingManager(t)
			if tc.settings != nil {
				m.SetSettingsManager(tc.settings)
			}
			require.NoError(t, m.LogEvent(context.Background(), event(resourceType)))
			assert.Equal(t, kept, stored(t, m) == 1, "%v %s", tc.settings, resourceType)
		}
	}
}

// An event without a user, a type, an action or a status is not kept, and is
// warned of; nil is too.
func TestAnIncompleteEventIsNotKept(t *testing.T) {
	for name, incomplete := range map[string]func(*AuditEvent){
		"user": func(e *AuditEvent) { e.UserID = "" }, "type": func(e *AuditEvent) { e.EventType = "" },
		"action": func(e *AuditEvent) { e.Action = "" }, "status": func(e *AuditEvent) { e.Status = "" },
	} {
		m, hook := newLoggingManager(t)
		e := event(ResourceTypeUser)
		incomplete(e)
		require.NoError(t, m.LogEvent(context.Background(), e))
		assert.Zero(t, stored(t, m), name)
		require.NotNil(t, hook.LastEntry(), name)
		assert.Equal(t, logrus.WarnLevel, hook.LastEntry().Level, name)
	}
	m, hook := newLoggingManager(t)
	require.NoError(t, m.LogEvent(context.Background(), nil))
	assert.Equal(t, logrus.WarnLevel, hook.LastEntry().Level)
}

// A kept event goes to the log too, for the external targets, with its tenant
// and details when it has them; one the store refuses is an error.
func TestAKeptEventIsLogged(t *testing.T) {
	m, hook := newLoggingManager(t)
	e := event(ResourceTypeUser)
	require.NoError(t, m.LogEvent(context.Background(), e))
	last := hook.LastEntry()
	require.NotNil(t, last)
	assert.Equal(t, "audit", last.Message)
	assert.Equal(t, logrus.InfoLevel, last.Level)
	assert.Equal(t, true, last.Data["audit"], "the line is marked as audit")
	assert.Equal(t, "ana", last.Data["username"])
	assert.NotContains(t, last.Data, "tenant_id")
	assert.NotContains(t, last.Data, "details")

	e.TenantID, e.Details = "t1", map[string]interface{}{"k": "v"}
	require.NoError(t, m.LogEvent(context.Background(), e))
	assert.Equal(t, "t1", hook.LastEntry().Data["tenant_id"])
	assert.Equal(t, e.Details, hook.LastEntry().Data["details"])

	refusing := NewManager(failingStore{}, m.logger)
	assert.Error(t, refusing.LogEvent(context.Background(), e))
	assert.Equal(t, logrus.ErrorLevel, hook.LastEntry().Level)
}

// An event without an address has the one its request came from; one that
// names its own keeps it.
func TestAnEventHasTheAddressOfItsRequest(t *testing.T) {
	m, _ := newLoggingManager(t)
	ctx := WithClientIP(context.Background(), "198.51.100.7")
	unnamed, named := event(ResourceTypeUser), event(ResourceTypeUser)
	named.IPAddress = "203.0.113.9"
	require.NoError(t, m.LogEvent(ctx, unnamed))
	require.NoError(t, m.LogEvent(ctx, named))
	m.Flush()
	logs, _, err := m.GetLogs(context.Background(), &AuditLogFilters{Page: 1, PageSize: 10})
	require.NoError(t, err)
	var got []string
	for _, l := range logs {
		got = append(got, l.IPAddress)
	}
	assert.ElementsMatch(t, []string{"198.51.100.7", "203.0.113.9"}, got)
}
