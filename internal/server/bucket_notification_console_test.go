package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/notifications"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A bucket's notifications are one configuration, whichever way they are set:
// the rules saved in the console are what S3 reads and sends from, with their
// state and headers; what S3 sets is what the console shows, and saved again
// from the console a rule keeps its kind. A webhook to this machine or a
// private network is refused.
func TestBucketNotificationsAreOneConfiguration(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "", "events", ""))
	stored := func() *bucket.NotificationConfig {
		t.Helper()
		cfg, err := s.bucketManager.GetNotification(ctx, "", "events")
		require.NoError(t, err)
		require.NotNil(t, cfg)
		return cfg
	}

	rules := `{"rules":[{"id":"hook","enabled":false,"webhookUrl":"https://hooks.example.test/in",` +
		`"events":["s3:ObjectCreated:*"],"filterPrefix":"in/","customHeaders":{"X-Token":"t"}}]}`
	rec := settingCall(admin, s.handlePutBucketNotification, "events", "", rules)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, stored().TopicConfigurations, 1, "what S3 reads")
	hook := stored().TopicConfigurations[0]
	assert.Equal(t, "https://hooks.example.test/in", hook.Endpoint)
	assert.Equal(t, []string{"s3:ObjectCreated:*"}, hook.Events)
	assert.True(t, hook.Disabled)
	assert.Equal(t, map[string]string{"X-Token": "t"}, hook.Headers)
	require.NotNil(t, hook.Filter)
	assert.Equal(t, "in/", hook.Filter.Prefix)

	require.NoError(t, s.bucketManager.SetNotification(ctx, "", "events", &bucket.NotificationConfig{
		QueueConfigurations: []bucket.NotificationTarget{{ID: "q", Endpoint: "https://queue.example.test/", Events: []string{"s3:ObjectRemoved:*"}}}}))
	// The console reads the configuration under data, as it always has.
	shown := consoleData[struct {
		Data notifications.NotificationConfiguration `json:"data"`
	}](t, settingCall(admin, s.handleGetBucketNotification, "events", "", ""), http.StatusOK).Data
	require.Len(t, shown.Rules, 1, "what the console shows")
	assert.Equal(t, notifications.NotificationRule{ID: "q", Enabled: true, WebhookURL: "https://queue.example.test/",
		Events: []notifications.EventType{"s3:ObjectRemoved:*"}}, shown.Rules[0])
	raw, err := json.Marshal(shown)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, settingCall(admin, s.handlePutBucketNotification, "events", "", string(raw)).Code)
	assert.Len(t, stored().QueueConfigurations, 1, "saved again, a rule keeps its kind")
	assert.Empty(t, stored().TopicConfigurations)

	refused := `{"rules":[{"id":"inside","enabled":true,"webhookUrl":"http://127.0.0.1/x","events":["s3:ObjectCreated:*"]}]}`
	assert.Equal(t, http.StatusBadRequest, settingCall(admin, s.handlePutBucketNotification, "events", "", refused).Code)
	assert.Len(t, stored().QueueConfigurations, 1, "a refused configuration changes nothing")

	require.Equal(t, http.StatusOK, settingCall(admin, s.handleDeleteBucketNotification, "events", "", "").Code)
	assert.Empty(t, stored().QueueConfigurations)
}

// The notifications the console kept apart, and never sent, become their
// bucket's own when the server starts; those of a bucket that is gone go.
func TestNotificationsKeptApartBecomeTheBuckets(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", "docs", ""))
	kv, ok := s.metadataStore.(metadata.RawKVStore)
	require.True(t, ok)
	keep := func(key, bucketName string) {
		t.Helper()
		raw, err := json.Marshal(notifications.NotificationConfiguration{BucketName: bucketName, TenantID: "acme",
			Rules: []notifications.NotificationRule{{ID: "r", Enabled: true, WebhookURL: "https://hooks.example.test/",
				Events: []notifications.EventType{"s3:ObjectCreated:*"}, CustomHeaders: map[string]string{"X-Token": "t"}}}})
		require.NoError(t, err)
		require.NoError(t, kv.PutRaw(ctx, key, raw))
	}
	keep("notification:acme/docs", "docs")
	keep("notification:acme/gone", "gone")

	require.NoError(t, notifications.MoveToBuckets(ctx, kv, s.bucketManager))
	cfg, err := s.bucketManager.GetNotification(ctx, "acme", "docs")
	require.NoError(t, err)
	require.Len(t, cfg.TopicConfigurations, 1)
	assert.Equal(t, "https://hooks.example.test/", cfg.TopicConfigurations[0].Endpoint)
	assert.Equal(t, map[string]string{"X-Token": "t"}, cfg.TopicConfigurations[0].Headers)
	for _, key := range []string{"notification:acme/docs", "notification:acme/gone"} {
		_, err := kv.GetRaw(ctx, key)
		assert.ErrorIs(t, err, metadata.ErrNotFound, "%s moved or dropped", key)
	}
}
