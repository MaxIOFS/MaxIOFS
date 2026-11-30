// Package notifications is a bucket's notifications as the console shows and
// sets them: rules over the bucket's own notification configuration, which S3
// reads and sends the events from.
package notifications

// EventType represents the type of S3 event
type EventType string

const (
	// Object creation events
	EventObjectCreated          EventType = "s3:ObjectCreated:*"
	EventObjectCreatedPut       EventType = "s3:ObjectCreated:Put"
	EventObjectCreatedPost      EventType = "s3:ObjectCreated:Post"
	EventObjectCreatedCopy      EventType = "s3:ObjectCreated:Copy"
	EventObjectCreatedMultipart EventType = "s3:ObjectCreated:CompleteMultipartUpload"

	// Object removal events
	EventObjectRemoved       EventType = "s3:ObjectRemoved:*"
	EventObjectRemovedDelete EventType = "s3:ObjectRemoved:Delete"

	// Object restoration events
	EventObjectRestored EventType = "s3:ObjectRestored:Post"
)

// NotificationConfiguration is a bucket's notifications as the console
// handles them.
type NotificationConfiguration struct {
	BucketName string             `json:"bucketName"`
	TenantID   string             `json:"tenantId,omitempty"`
	Rules      []NotificationRule `json:"rules"`
}

// NotificationRule is one webhook of a bucket's notifications.
type NotificationRule struct {
	ID            string            `json:"id"`
	Enabled       bool              `json:"enabled"`
	WebhookURL    string            `json:"webhookUrl"`
	Events        []EventType       `json:"events"`
	FilterPrefix  string            `json:"filterPrefix,omitempty"`
	FilterSuffix  string            `json:"filterSuffix,omitempty"`
	CustomHeaders map[string]string `json:"customHeaders,omitempty"`
}
