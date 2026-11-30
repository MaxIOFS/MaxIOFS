package s3compat

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/sirupsen/logrus"
)

// notifSSRFBlockingClient returns an HTTP client that refuses connections to
func notifSSRFBlockingClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("webhook SSRF guard: invalid address %q: %w", addr, err)
			}
			ips, err := net.DefaultResolver.LookupHost(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("webhook SSRF guard: DNS lookup failed for %q: %w", host, err)
			}
			for _, ipStr := range ips {
				ip := net.ParseIP(ipStr)
				if ip == nil {
					continue
				}
				if bucket.BlockedNotificationIP(ip) {
					return nil, fmt.Errorf("webhook SSRF guard: address %q resolves to blocked IP %s", host, ipStr)
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0], port))
		},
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

// fireNotifications looks up the bucket's notification config and dispatches matching
// events to configured webhook endpoints. The dispatch is non-blocking (goroutine).
func (h *Handler) fireNotifications(ctx context.Context, bucketName, tenantID, objectKey, eventName, etag string, size int64) {
	cfg, err := h.bucketManager.GetNotification(ctx, tenantID, bucketName)
	if err != nil || cfg == nil {
		return
	}

	record := s3EventRecord{
		EventVersion: "2.1",
		EventSource:  "aws:s3",
		AWSRegion:    "us-east-1",
		EventTime:    time.Now().UTC().Format(time.RFC3339Nano),
		EventName:    eventName,
		S3: s3EventS3Detail{
			S3SchemaVersion: "1.0",
			Bucket: s3EventBucket{
				Name: bucketName,
				ARN:  "arn:aws:s3:::" + bucketName,
			},
			Object: s3EventObject{
				Key:       objectKey,
				Size:      size,
				ETag:      etag,
				Sequencer: randomSequencer(),
			},
		},
	}

	client := h.notifHTTPClient
	if client == nil {
		client = notifSSRFBlockingClient()
	}
	for _, target := range cfg.Targets() {
		if target.Disabled || target.Endpoint == "" || !eventMatches(eventName, target.Events) || !keyMatches(objectKey, target.Filter) {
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

// randomSequencer generates a random hex sequencer value (matches S3 format).
func randomSequencer() string {
	b := make([]byte, 8)
	rand.Read(b) //nolint:errcheck
	return strings.ToUpper(hex.EncodeToString(b))
}
