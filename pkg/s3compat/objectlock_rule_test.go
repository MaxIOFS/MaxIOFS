package s3compat

import (
	"context"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lockSaves counts the changes of a bucket's Object Lock configuration, each
// of which the audit log keeps.
type lockSaves struct {
	bucket.Manager
	n int
}

func (l *lockSaves) SetObjectLockConfig(ctx context.Context, tenantID, name string, config *bucket.ObjectLockConfig) error {
	l.n++
	return l.Manager.SetObjectLockConfig(ctx, tenantID, name, config)
}

// A bucket's Object Lock configuration: a default retention set, then cleared
// by a configuration without a rule, as in AWS. A rule without a default
// retention, or with one that is not valid, is refused and changes nothing;
// a bucket that is not there is NoSuchBucket.
func TestObjectLockConfiguration_DefaultRetentionIsSetAndCleared(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "locked", env.userID))
	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "locked", &bucket.VersioningConfig{Status: "Enabled"}))
	const path = "/locked?object-lock"
	const withRule = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>` +
		`<Mode>GOVERNANCE</Mode><Days>3</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
	rule := func() *bucket.ObjectLockRule {
		t.Helper()
		info, err := env.bucketManager.GetBucketInfo(ctx, env.tenantID, "locked")
		require.NoError(t, err)
		require.NotNil(t, info.ObjectLock)
		return info.ObjectLock.Rule
	}

	saves := &lockSaves{Manager: env.bucketManager}
	env.handler.bucketManager = saves
	code, body := s3Call(t, env, "PUT", path, withRule)
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, 1, saves.n, "turned on with its rule in one change")
	require.NotNil(t, rule())
	assert.Equal(t, "GOVERNANCE", rule().DefaultRetention.Mode)

	for name, refused := range map[string]string{
		"a rule without a default retention": `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule></Rule></ObjectLockConfiguration>`,
		"a retention of no days":             `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>0</Days></DefaultRetention></Rule></ObjectLockConfiguration>`,
		"an unknown mode":                    `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention><Mode>FOREVER</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`,
	} {
		code, body := s3Call(t, env, "PUT", path, refused)
		assert.Equal(t, http.StatusBadRequest, code, name)
		assert.Contains(t, body, "MalformedXML", name)
	}
	require.NotNil(t, rule(), "a refused configuration changes nothing")

	code, body = s3Call(t, env, "PUT", path, `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`)
	require.Equal(t, http.StatusOK, code, body)
	assert.Nil(t, rule(), "a configuration without a rule clears the default retention")

	code, body = s3Call(t, env, "PUT", "/nowhere?object-lock", withRule)
	assert.Equal(t, http.StatusNotFound, code)
	assert.Contains(t, body, "NoSuchBucket")
}
