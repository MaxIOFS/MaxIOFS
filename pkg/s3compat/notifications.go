package s3compat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/ssrf"
	"github.com/sirupsen/logrus"
)

// notifSSRFBlockingClient returns an HTTP client that refuses loopback,
// link-local and private (RFC 1918, RFC 4193) addresses, so a webhook cannot
// reach internal services.
func notifSSRFBlockingClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: ssrf.DialContext(dialer),
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: transport,
		// Block redirects — a redirect could lead to an internal address.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return fmt.Errorf("webhook SSRF guard: redirects are not allowed")
		},
	}
}

// s3EventRecord is the S3-compatible event payload sent to notification endpoints.
type s3EventRecord struct {
	EventVersion string          `json:"eventVersion"`
	EventSource  string          `json:"eventSource"`
	AWSRegion    string          `json:"awsRegion"`
	EventTime    string          `json:"eventTime"`
	EventName    string          `json:"eventName"`
	S3           s3EventS3Detail `json:"s3"`
}

type s3EventS3Detail struct {
	S3SchemaVersion string        `json:"s3SchemaVersion"`
	ConfigurationID string        `json:"configurationId"`
	Bucket          s3EventBucket `json:"bucket"`
	Object          s3EventObject `json:"object"`
}

type s3EventBucket struct {
	Name          string               `json:"name"`
	OwnerIdentity s3EventOwnerIdentity `json:"ownerIdentity"`
	ARN           string               `json:"arn"`
}

type s3EventOwnerIdentity struct {
	PrincipalID string `json:"principalId"`
}

type s3EventObject struct {
	Key       string `json:"key"`
	Size      int64  `json:"size,omitempty"`
	ETag      string `json:"eTag,omitempty"`
	Sequencer string `json:"sequencer"`
}

type s3EventPayload struct {
	Records []s3EventRecord `json:"Records"`
}

// ObjectChange is an object of a bucket written or deleted.
type ObjectChange struct {
	Key   string
	Event string // As S3 names it: s3:ObjectCreated:Put, s3:ObjectRemoved:Delete...
	ETag  string
	Size  int64

	// Of a version deleted, and whether it was the object's current one.
	VersionID  string
	WasCurrent bool
}

// ObjectsChanged tells of objects of a bucket written or deleted: its
// notifications, and its replication in real time.
func (h *Handler) ObjectsChanged(ctx context.Context, tenantID, bucketName string, changes ...ObjectChange) {
	if len(changes) == 0 {
		return
	}
	h.fireNotifications(ctx, tenantID, bucketName, changes)
	h.replicateChanges(ctx, tenantID, bucketName, changes)
}

// replicateChanges queues changes for the rules that replicate in real time.
func (h *Handler) replicateChanges(ctx context.Context, tenantID, bucketName string, changes []ObjectChange) {
	if h.replicationManager == nil {
		return
	}
	jobCtx := h.backgroundJobContext(ctx)
	if h.runBackground("S3 realtime replication", func() {
		for _, c := range changes {
			h.replicateChange(jobCtx, tenantID, bucketName, c)
		}
	}) {
		return
	}
	for _, c := range changes {
		logrus.WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": c.Key,
		}).Debug(c.queueName() + " queue skipped because server is shutting down")
	}
}

// queueName is how the log names the queue of a change.
func (c ObjectChange) queueName() string {
	if c.created() {
		return "Replication"
	}
	return "Replication delete"
}

func (c ObjectChange) created() bool {
	return strings.HasPrefix(c.Event, "s3:ObjectCreated:")
}

func (h *Handler) replicateChange(ctx context.Context, tenantID, bucketName string, c ObjectChange) {
	action := h.replicatedAction(ctx, tenantID, bucketName, c)
	if action == "" {
		return
	}
	if err := h.replicationManager.QueueRealtimeObject(ctx, tenantID, bucketName, c.Key, action); err != nil {
		logrus.WithError(err).WithFields(logrus.Fields{
			"bucket": bucketName,
			"object": c.Key,
		}).Debug(c.queueName() + " queue skipped (no matching rules or error)")
	}
}

// replicatedAction is what a replica does with a change, "" for nothing. A
// version deleted deletes the replica's object only when none is left to read;
// when it was the current one, the replica takes the one that is now.
func (h *Handler) replicatedAction(ctx context.Context, tenantID, bucketName string, c ObjectChange) string {
	if c.created() {
		return "PUT"
	}
	if c.VersionID == "" {
		return "DELETE"
	}
	bucketPath := bucketName
	if tenantID != "" {
		bucketPath = tenantID + "/" + bucketName
	}
	_, err := h.objectManager.GetObjectMetadata(ctx, bucketPath, c.Key)
	switch {
	case errors.Is(err, object.ErrObjectNotFound):
		return "DELETE"
	case err == nil && c.WasCurrent:
		return "PUT"
	}
	return ""
}

// fireNotifications sends each change to the webhooks the bucket's
// notifications name for it, without waiting for them.
func (h *Handler) fireNotifications(ctx context.Context, tenantID, bucketName string, changes []ObjectChange) {
	cfg, err := h.bucketManager.GetNotification(ctx, tenantID, bucketName)
	if err != nil || cfg == nil {
		return
	}
	targets := cfg.Targets()
	if len(targets) == 0 {
		return
	}
	client := h.notifHTTPClient
	if client == nil {
		client = notifSSRFBlockingClient()
	}
	for _, c := range changes {
		record := eventRecord(bucketName, c)
		for _, target := range targets {
			if target.Disabled || target.Endpoint == "" || !eventMatches(c.Event, target.Events) || !keyMatches(c.Key, target.Filter) {
				continue
			}
			// The event names the configuration it is sent for, as in AWS.
			record.S3.ConfigurationID = target.ID
			payloadJSON, err := json.Marshal(s3EventPayload{Records: []s3EventRecord{record}})
			if err != nil {
				logrus.WithError(err).Error("notifications: failed to marshal event payload")
				return
			}
			go deliverNotification(client, target.Endpoint, payloadJSON, target.Headers)
		}
	}
}

// eventRecord is the event of a change, as AWS writes it.
func eventRecord(bucketName string, c ObjectChange) s3EventRecord {
	return s3EventRecord{
		EventVersion: "2.1",
		EventSource:  "aws:s3",
		AWSRegion:    "us-east-1",
		EventTime:    time.Now().UTC().Format(time.RFC3339Nano),
		EventName:    c.Event,
		S3: s3EventS3Detail{
			S3SchemaVersion: "1.0",
			Bucket: s3EventBucket{
				Name: bucketName,
				ARN:  "arn:aws:s3:::" + bucketName,
			},
			Object: s3EventObject{
				Key:       c.Key,
				Size:      c.Size,
				ETag:      c.ETag,
				Sequencer: generateRequestID(),
			},
		},
	}
}

// eventMatches reports whether eventName matches any of the configured event patterns.
// S3 event patterns support a trailing wildcard: "s3:ObjectCreated:*".
func eventMatches(eventName string, events []string) bool {
	for _, e := range events {
		if e == eventName {
			return true
		}
		if strings.HasSuffix(e, "*") {
			prefix := strings.TrimSuffix(e, "*")
			if strings.HasPrefix(eventName, prefix) {
				return true
			}
		}
	}
	return false
}

// keyMatches reports whether objectKey satisfies the filter's prefix/suffix constraints.
func keyMatches(key string, f *bucket.NotificationFilter) bool {
	if f == nil {
		return true
	}
	if f.Prefix != "" && !strings.HasPrefix(key, f.Prefix) {
		return false
	}
	if f.Suffix != "" && !strings.HasSuffix(key, f.Suffix) {
		return false
	}
	return true
}

// notificationRetryDelay is the wait before a webhook that failed is tried again.
var notificationRetryDelay = 2 * time.Second

// deliverNotification sends the event payload to a webhook URL via HTTP POST,
// with the target's headers: three times in all while it fails, a moment
// apart. The client refuses private and internal addresses.
func deliverNotification(client *http.Client, endpoint string, payload []byte, headers map[string]string) {
	const attempts = 3
	var failure error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			time.Sleep(notificationRetryDelay)
		}
		if failure = postNotification(client, endpoint, payload, headers); failure == nil {
			return
		}
		logrus.WithError(failure).WithFields(logrus.Fields{"endpoint": endpoint, "attempt": attempt}).
			Warn("notifications: webhook delivery failed")
	}
	logrus.WithError(failure).WithField("endpoint", endpoint).Error("notifications: webhook not delivered")
}

// postNotification posts the payload once: nil when the webhook took it.
func postNotification(client *http.Client, endpoint string, payload []byte, headers map[string]string) error {
	req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("webhook answered %d", resp.StatusCode)
	}
	return nil
}
