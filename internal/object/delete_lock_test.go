package object

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureInfoLog keeps, until the test ends, what the standard logger logs at
// Info and above.
func captureInfoLog(t *testing.T) *logtest.Hook {
	t.Helper()
	logger := logrus.StandardLogger()
	hook := new(logtest.Hook)
	formerHooks, formerLevel := logger.ReplaceHooks(logrus.LevelHooks{}), logger.GetLevel()
	logger.AddHook(hook)
	logger.SetLevel(logrus.InfoLevel)
	t.Cleanup(func() {
		logger.ReplaceHooks(formerHooks)
		logger.SetLevel(formerLevel)
	})
	return hook
}

// bypassLogged reports whether a delete of key was logged as bypassing a
// GOVERNANCE retention.
func bypassLogged(hook *logtest.Hook, key string) bool {
	for _, e := range hook.AllEntries() {
		if strings.HasPrefix(e.Message, "Bypassing GOVERNANCE retention") && e.Data["key"] == key {
			return true
		}
	}
	return false
}

// A lock in force refuses a delete: a legal hold, a COMPLIANCE retention, and a
// GOVERNANCE one the delete does not bypass. The log says when a GOVERNANCE
// retention was bypassed, and only then. Of a version and of an object without
// versioning alike.
func TestALockInForceRefusesTheDelete(t *testing.T) {
	ctx := context.Background()
	inAnHour := time.Now().Add(time.Hour)
	type lock func(om *objectManager, bucket, key string, versionID ...string) error
	retention := func(mode string) lock {
		return func(om *objectManager, bucket, key string, versionID ...string) error {
			return om.SetObjectRetention(ctx, bucket, key, &RetentionConfig{Mode: mode, RetainUntilDate: inAnHour}, versionID...)
		}
	}
	legalHold := func(om *objectManager, bucket, key string, versionID ...string) error {
		return om.SetObjectLegalHold(ctx, bucket, key, &LegalHoldConfig{Status: LegalHoldStatusOn}, versionID...)
	}
	cases := []struct {
		name    string
		lock    lock
		bypass  bool
		refusal string // "" when the delete goes ahead
		logged  bool
	}{
		{"no lock", nil, true, "", false},
		{"a legal hold", legalHold, true, "legal hold", false},
		{"a COMPLIANCE retention", retention(RetentionModeCompliance), true, "COMPLIANCE", false},
		{"a GOVERNANCE retention", retention(RetentionModeGovernance), false, "GOVERNANCE", false},
		{"a GOVERNANCE retention bypassed", retention(RetentionModeGovernance), true, "", true},
	}
	for _, versioned := range []bool{true, false} {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s, versioned %t", tc.name, versioned), func(t *testing.T) {
				om, store, cleanup := setupTestManagerWithStore(t)
				defer cleanup()
				bucket := &metadata.BucketMetadata{Name: "locked", OwnerID: "u"}
				if versioned {
					bucket.Versioning = &metadata.VersioningMetadata{Status: "Enabled"}
				}
				require.NoError(t, store.CreateBucket(ctx, bucket))
				obj, err := om.PutObject(ctx, "locked", "k", strings.NewReader("data"), http.Header{})
				require.NoError(t, err)
				var version []string
				if versioned {
					version = []string{obj.VersionID}
				}
				if tc.lock != nil {
					require.NoError(t, tc.lock(om, "locked", "k", version...))
				}
				hook := captureInfoLog(t)

				_, err = om.DeleteObject(ctx, "locked", "k", tc.bypass, version...)

				_, getErr := om.GetObjectMetadata(ctx, "locked", "k", version...)
				if tc.refusal == "" {
					require.NoError(t, err)
					assert.ErrorIs(t, getErr, ErrObjectNotFound, "deleted")
				} else {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.refusal)
					assert.NoError(t, getErr, "kept")
				}
				assert.Equal(t, tc.logged, bypassLogged(hook, "k"), "bypass logged")
			})
		}
	}
}

// Deleting a version that is not there finds no object, whether its key has
// other versions or none.
func TestDeletingAVersionThatIsNotThereFindsNoObject(t *testing.T) {
	om, store, cleanup := setupTestManagerWithStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "v", OwnerID: "u",
		Versioning: &metadata.VersioningMetadata{Status: "Enabled"}}))
	_, err := om.PutObject(ctx, "v", "k", strings.NewReader("kept"), http.Header{})
	require.NoError(t, err)
	gone, err := om.PutObject(ctx, "v", "k", strings.NewReader("deleted"), http.Header{})
	require.NoError(t, err)
	_, err = om.DeleteObject(ctx, "v", "k", false, gone.VersionID)
	require.NoError(t, err)

	for _, key := range []string{"k", "none"} {
		_, err := om.DeleteObject(ctx, "v", key, false, gone.VersionID)
		assert.ErrorIs(t, err, ErrObjectNotFound, key)
	}
}
