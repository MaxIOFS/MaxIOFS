package s3compat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingBuckets cannot read or write the access logs or the notifications of
// a bucket.
type failingBuckets struct{ bucket.Manager }

// unreadableBuckets cannot read a bucket.
type unreadableBuckets struct{ bucket.Manager }

var errStore = errors.New("the metadata store is closed")

func (unreadableBuckets) GetBucketInfo(ctx context.Context, tenantID, name string) (*bucket.Bucket, error) {
	return nil, errStore
}

func (failingBuckets) GetLogging(ctx context.Context, tenantID, name string) (*bucket.LoggingConfig, error) {
	return nil, errStore
}
func (failingBuckets) SetLogging(ctx context.Context, tenantID, name string, config *bucket.LoggingConfig) error {
	return errStore
}
func (failingBuckets) DeleteLogging(ctx context.Context, tenantID, name string) error {
	return errStore
}
func (failingBuckets) DeleteWebsite(ctx context.Context, tenantID, name string) error {
	return errStore
}
func (failingBuckets) DeleteNotification(ctx context.Context, tenantID, name string) error {
	return errStore
}

// loggingCall sends a request about the access logs of a bucket, as a user
// who may configure them and write to the bucket.
func loggingCall(env *s3TestEnv, method, name, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/"+name+"?logging", strings.NewReader(body))
	w := httptest.NewRecorder()
	call := env.handler.GetBucketLogging
	if method == http.MethodPut {
		call = env.handler.PutBucketLogging
	}
	call(w, env.asOwnerWith(req, name, "", auth.ActionGetBucketLogging, auth.ActionPutBucketLogging, auth.ActionPutObject))
	return w
}

func loggingTo(target string) string {
	return "<BucketLoggingStatus><LoggingEnabled><TargetBucket>" + target + "</TargetBucket><TargetPrefix>p/</TargetPrefix></LoggingEnabled></BucketLoggingStatus>"
}

// The access logs of a bucket are configured, read and turned off. A
// configuration without a target is refused, as in AWS, and leaves the one
// there was.
func TestBucketLogging(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "src", env.userID))

	none := loggingCall(env, http.MethodGet, "src", "")
	assert.Equal(t, http.StatusOK, none.Code)
	assert.NotContains(t, none.Body.String(), "LoggingEnabled", "none configured")

	require.Equal(t, http.StatusOK, loggingCall(env, http.MethodPut, "src", loggingTo("src")).Code)
	for name, body := range map[string]string{"no target": loggingTo(""), "not XML": "<BucketLoggingStatus>"} {
		w := loggingCall(env, http.MethodPut, "src", body)
		assert.Equal(t, http.StatusBadRequest, w.Code, name)
		assert.Contains(t, w.Body.String(), "<Code>MalformedXML</Code>", name)
	}
	got := loggingCall(env, http.MethodGet, "src", "")
	assert.Equal(t, http.StatusOK, got.Code)
	assert.Contains(t, got.Body.String(), "<TargetBucket>src</TargetBucket><TargetPrefix>p/</TargetPrefix>")

	for range 2 {
		assert.Equal(t, http.StatusOK, loggingCall(env, http.MethodPut, "src", "<BucketLoggingStatus/>").Code, "turned off, twice")
	}
	assert.NotContains(t, loggingCall(env, http.MethodGet, "src", "").Body.String(), "LoggingEnabled")

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		w := loggingCall(env, method, "missing", "<BucketLoggingStatus/>")
		assert.Equal(t, http.StatusNotFound, w.Code, method)
		assert.Contains(t, w.Body.String(), "<Code>NoSuchBucket</Code>", method)
	}
}

// A failure of the store is an internal error, not a bucket without access
// logs.
func TestBucketLogging_AFailingStore(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "src", env.userID))
	env.handler.bucketManager = failingBuckets{env.bucketManager}

	for name, w := range map[string]*httptest.ResponseRecorder{
		"read":       loggingCall(env, http.MethodGet, "src", ""),
		"configure":  loggingCall(env, http.MethodPut, "src", loggingTo("src")),
		"turned off": loggingCall(env, http.MethodPut, "src", "<BucketLoggingStatus/>"),
	} {
		assert.Equal(t, http.StatusInternalServerError, w.Code, name)
		assert.NotContains(t, w.Body.String(), errStore.Error(), name)
	}
}

// A bucket the store cannot read is not a missing one: a client told that
// would create it again.
func TestABucketThatCannotBeReadIsNotMissing(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "src", env.userID))
	require.NoError(t, env.bucketManager.SetVersioning(ctx, env.tenantID, "src", &bucket.VersioningConfig{Status: "Enabled"}))
	require.NoError(t, env.bucketManager.SetObjectLockConfig(ctx, env.tenantID, "src", &bucket.ObjectLockConfig{ObjectLockEnabled: true}))
	env.handler.bucketManager = unreadableBuckets{env.bucketManager}

	for _, tc := range []struct {
		name string
		call http.HandlerFunc
		body string
	}{
		{"head", env.handler.HeadBucket, ""},
		{"put an object", env.handler.PutObject, "data"},
		{"delete objects", env.handler.DeleteObjects, "<Delete><Object><Key>k</Key></Object></Delete>"},
		{"suspend versioning", env.handler.PutBucketVersioning, "<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>"},
		{"retain an object", env.handler.PutObjectRetention, ""},
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/src/key", strings.NewReader(tc.body))
		tc.call(w, env.asOwnerWith(req, "src", "key", auth.ActionListBucket, auth.ActionPutObject, auth.ActionPutBucketVersioning,
			auth.ActionPutObjectRetention))
		assert.Equal(t, http.StatusInternalServerError, w.Code, tc.name+": "+w.Body.String())
	}
	versioning, err := env.bucketManager.GetVersioning(ctx, env.tenantID, "src")
	require.NoError(t, err)
	assert.Equal(t, "Enabled", versioning.Status, "Object Lock keeps its versions")
}

// DELETE of a bucket's notifications leaves it without them.
func TestDeleteBucketNotification(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "events", env.userID))
	require.NoError(t, env.bucketManager.SetNotification(ctx, env.tenantID, "events", &bucket.NotificationConfig{
		TopicConfigurations: []bucket.NotificationTarget{{ID: "all", Endpoint: "https://hooks.example.com/", Events: []string{"s3:ObjectCreated:*"}}},
	}))
	del := func(name string, actions ...string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/"+name+"?notification", nil)
		env.handler.DeleteBucketNotification(w, env.asOwnerWith(req, name, "", actions...))
		return w
	}

	assert.Equal(t, http.StatusForbidden, del("events", auth.ActionGetObject).Code)
	assert.Equal(t, http.StatusNoContent, del("events", auth.ActionPutBucketNotification).Code)
	left, err := env.bucketManager.GetNotification(ctx, env.tenantID, "events")
	require.NoError(t, err)
	assert.Empty(t, left.TopicConfigurations)
	assert.Equal(t, http.StatusNotFound, del("missing", auth.ActionPutBucketNotification).Code)

	env.handler.bucketManager = failingBuckets{env.bucketManager}
	assert.Equal(t, http.StatusInternalServerError, del("events", auth.ActionPutBucketNotification).Code)
}

// A bucket setting the store could not delete is not reported as deleted, nor
// as one the bucket does not have.
func TestASettingThatCannotBeDeletedIsNotGone(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "web", env.userID))
	inventories := &storedInventories{}
	env.handler.SetInventoryManager(inventories)
	del := func(call http.HandlerFunc, action string) int {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/web?id=daily", nil)
		call(w, env.asOwnerWith(req, "web", "", action))
		return w.Code
	}
	assert.Equal(t, http.StatusForbidden, del(env.handler.DeleteBucketWebsite, auth.ActionGetObject))
	assert.Equal(t, http.StatusNoContent, del(env.handler.DeleteBucketWebsite, auth.ActionDeleteBucketWebsite))
	inventories.refusal = inventory.ErrConfigNotFound
	assert.Equal(t, http.StatusNotFound, del(env.handler.DeleteBucketInventoryConfiguration, auth.ActionPutBucketInventory))

	inventories.refusal = errStore
	env.handler.bucketManager = failingBuckets{env.bucketManager}
	assert.Equal(t, http.StatusInternalServerError, del(env.handler.DeleteBucketWebsite, auth.ActionDeleteBucketWebsite))
	assert.Equal(t, http.StatusInternalServerError, del(env.handler.DeleteBucketInventoryConfiguration, auth.ActionPutBucketInventory))
}
