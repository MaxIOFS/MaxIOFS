package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A target turned off in the console is sent nothing; one on is sent the
// event with its headers, and the event names the configuration that sent it.
func TestNotification_ATargetOffIsSentNothing(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	env.handler.notifHTTPClient = plainHTTPClient()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "notif-off", env.userID))
	off, on := newWebhookCapture(), newWebhookCapture()
	defer off.close()
	defer on.close()
	require.NoError(t, env.bucketManager.SetNotification(ctx, env.tenantID, "notif-off", &bucket.NotificationConfig{
		TopicConfigurations: []bucket.NotificationTarget{
			{ID: "off", Endpoint: off.server.URL, Events: []string{"s3:ObjectCreated:*"}, Disabled: true},
			{ID: "on", Endpoint: on.server.URL, Events: []string{"s3:ObjectCreated:*"}, Headers: map[string]string{"X-Token": "t"}},
		}}))

	req, w := env.makeS3Request("PUT", "/notif-off/a.txt", []byte("data"))
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	events := on.waitForEvents(1, 2*time.Second)
	require.Len(t, events, 1)
	assert.Equal(t, "on", events[0].Records[0].S3.ConfigurationID)
	on.mu.Lock()
	assert.Equal(t, "t", on.headers[0].Get("X-Token"))
	on.mu.Unlock()
	assert.Empty(t, off.waitForEvents(1, 300*time.Millisecond), "turned off")
}

// A notification configuration set over S3 is read back as set, every kind
// with its filter. An endpoint to this machine is refused. What the console
// set and S3 does not carry stays with the target's ID.
func TestS3BucketNotificationConfiguration(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "notif-cfg", env.userID))
	call := func(method, body string) (int, string) {
		t.Helper()
		req, w := env.makeS3Request(method, "/notif-cfg?notification", []byte(body))
		env.router.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	const doc = `<NotificationConfiguration>` +
		`<TopicConfiguration><Id>t1</Id><Topic>https://topic.example.test/</Topic><Event>s3:ObjectCreated:*</Event>` +
		`<Filter><S3Key><FilterRule><Name>prefix</Name><Value>in/</Value></FilterRule></S3Key></Filter></TopicConfiguration>` +
		`<QueueConfiguration><Id>q1</Id><Queue>https://queue.example.test/</Queue><Event>s3:ObjectRemoved:*</Event></QueueConfiguration>` +
		`<CloudFunctionConfiguration><Id>f1</Id><CloudFunction>https://fn.example.test/</CloudFunction><Event>s3:ObjectCreated:Put</Event>` +
		`<Filter><S3Key><FilterRule><Name>suffix</Name><Value>.jpg</Value></FilterRule></S3Key></Filter></CloudFunctionConfiguration>` +
		`</NotificationConfiguration>`

	require.NoError(t, env.bucketManager.SetNotification(ctx, env.tenantID, "notif-cfg", &bucket.NotificationConfig{
		TopicConfigurations: []bucket.NotificationTarget{{ID: "t1", Endpoint: "https://old.example.test/", Events: []string{"s3:ObjectCreated:*"},
			Disabled: true, Headers: map[string]string{"X-Token": "t"}}}}))
	code, body := call("PUT", doc)
	require.Equal(t, http.StatusOK, code, body)
	code, body = call("GET", "")
	require.Equal(t, http.StatusOK, code, body)
	for _, part := range []string{"<Id>t1</Id>", "<Topic>https://topic.example.test/</Topic>", "<Value>in/</Value>",
		"<Id>q1</Id>", "<Queue>https://queue.example.test/</Queue>", "<Id>f1</Id>", "<CloudFunction>https://fn.example.test/</CloudFunction>",
		"<Value>.jpg</Value>", "<Event>s3:ObjectCreated:Put</Event>"} {
		assert.Contains(t, body, part)
	}
	stored, err := env.bucketManager.GetNotification(ctx, env.tenantID, "notif-cfg")
	require.NoError(t, err)
	require.Len(t, stored.TopicConfigurations, 1)
	assert.True(t, stored.TopicConfigurations[0].Disabled, "set in the console, kept by its ID")
	assert.Equal(t, map[string]string{"X-Token": "t"}, stored.TopicConfigurations[0].Headers)
	assert.Equal(t, "https://topic.example.test/", stored.TopicConfigurations[0].Endpoint)

	code, body = call("PUT", strings.Replace(doc, "https://queue.example.test/", "http://127.0.0.1/x", 1))
	assert.Equal(t, http.StatusBadRequest, code, body)
	assert.Contains(t, body, "InvalidArgument")
	code, _ = call("PUT", "not xml")
	assert.Equal(t, http.StatusBadRequest, code)
	stored, err = env.bucketManager.GetNotification(ctx, env.tenantID, "notif-cfg")
	require.NoError(t, err)
	assert.Len(t, stored.Targets(), 3, "a refused configuration changes nothing")

	req, w := env.makeS3Request("GET", "/nowhere?notification", nil)
	env.router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

// A webhook that fails is sent the event again, three times in all; one that
// takes it is sent it once.
func TestAFailedWebhookIsTriedThreeTimes(t *testing.T) {
	saved := notificationRetryDelay
	notificationRetryDelay = time.Millisecond
	t.Cleanup(func() { notificationRetryDelay = saved })
	var failing, flaky atomic.Int32
	alwaysDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		failing.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer alwaysDown.Close()
	upSecondTime := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if flaky.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upSecondTime.Close()

	deliverNotification(plainHTTPClient(), alwaysDown.URL, []byte(`{}`), nil)
	deliverNotification(plainHTTPClient(), upSecondTime.URL, []byte(`{}`), nil)
	assert.EqualValues(t, 3, failing.Load(), "three times in all")
	assert.EqualValues(t, 2, flaky.Load(), "until it takes it")
}
