package bucket

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bucket's setting changed by a user is audited, as that user's and from
// their address: not one the server changes itself, one refused, nor one the
// bucket is created with.
func TestASettingIsAuditedWhenAUserChangesIt(t *testing.T) {
	manager, cleanup := setupBucketTest(t)
	defer cleanup()
	logger, _ := logtest.NewNullLogger()
	logger.SetLevel(logrus.ErrorLevel)
	store, err := audit.NewSQLiteStore(filepath.Join(t.TempDir(), "audit.db"), logger)
	require.NoError(t, err)
	log := audit.NewManager(store, logger)
	defer log.Close()
	manager.(*badgerBucketManager).SetAuditManager(log)

	ctx := context.Background()
	require.NoError(t, manager.CreateBucket(ctx, "acme", "data", ""))
	asUser := audit.WithClientIP(context.WithValue(ctx, "user", &auth.User{ID: "u1", Username: "ana", TenantID: "acme"}), "198.51.100.7")
	enabled := &VersioningConfig{Status: "Enabled"}

	require.NoError(t, manager.SetVersioning(ctx, "acme", "data", enabled))
	require.NoError(t, manager.SetVersioning(WithinCreation(asUser), "acme", "data", enabled))
	require.Error(t, manager.SetVersioning(asUser, "acme", "nowhere", enabled))
	require.NoError(t, manager.SetVersioning(asUser, "acme", "data", &VersioningConfig{Status: "Suspended"}))

	log.Flush()
	logs, total, err := log.GetLogs(ctx, &audit.AuditLogFilters{PageSize: 10})
	require.NoError(t, err)
	require.Equal(t, 1, total)
	got := logs[0]
	assert.Equal(t, []string{"bucket_versioning_changed", "update", "data", "acme", "u1", "ana", "198.51.100.7"},
		[]string{got.EventType, got.Action, got.ResourceName, got.TenantID, got.UserID, got.Username, got.IPAddress})
	assert.Equal(t, "Suspended", got.Details["status"])
}
