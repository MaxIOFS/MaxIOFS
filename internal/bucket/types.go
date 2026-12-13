package bucket

import (
	"errors"
	"time"
)

// Common bucket errors
var (
	ErrBucketNotFound            = errors.New("bucket not found")
	ErrBucketAlreadyExists       = errors.New("bucket already exists")
	ErrBucketNotEmpty            = errors.New("bucket not empty")
	ErrInvalidBucketName         = errors.New("invalid bucket name")
	ErrPolicyNotFound            = errors.New("policy not found")
	ErrLifecycleNotFound         = errors.New("lifecycle configuration not found")
	ErrCORSNotFound              = errors.New("CORS configuration not found")
	ErrWebsiteNotFound           = errors.New("website configuration not found")
	ErrEncryptionNotFound        = errors.New("server-side encryption configuration not found")
	ErrPublicAccessBlockNotFound = errors.New("public access block configuration not found")
	ErrOwnershipControlsNotFound = errors.New("ownership controls not found")
	ErrLoggingNotFound           = errors.New("logging configuration not found")
)

// WebsiteConfig represents static website hosting configuration for a bucket.
// IndexDocument is the suffix appended to directory requests (e.g. "index.html").
// ErrorDocument is the object key returned on 4xx errors (e.g. "error.html").
type WebsiteConfig struct {
	IndexDocument string               `json:"index_document"`
	ErrorDocument string               `json:"error_document,omitempty"`
	RoutingRules  []WebsiteRoutingRule `json:"routing_rules,omitempty"`
}

// WebsiteRoutingRule represents a single URL rewrite/redirect rule.
type WebsiteRoutingRule struct {
	Condition WebsiteRoutingCondition `json:"condition,omitempty"`
	Redirect  WebsiteRoutingRedirect  `json:"redirect"`
}

// WebsiteRoutingCondition specifies when a routing rule is applied.
type WebsiteRoutingCondition struct {
	HTTPErrorCodeReturnedEquals string `json:"http_error_code,omitempty"`
	KeyPrefixEquals             string `json:"key_prefix_equals,omitempty"`
}

// WebsiteRoutingRedirect describes the redirect to perform.
type WebsiteRoutingRedirect struct {
	HostName             string `json:"host_name,omitempty"`
	HTTPRedirectCode     string `json:"http_redirect_code,omitempty"`
	Protocol             string `json:"protocol,omitempty"`
	ReplaceKeyPrefixWith string `json:"replace_key_prefix_with,omitempty"`
	ReplaceKeyWith       string `json:"replace_key_with,omitempty"`
}

// Policy represents a bucket policy
type Policy struct {
	Version   string      `json:"Version"`
	Statement []Statement `json:"Statement"`
	// Text is the document as it was put, given back as it was put.
	Text string `json:"-"`
}

// Statement represents a policy statement
type Statement struct {
	Sid       string                 `json:"Sid,omitempty"`
	Effect    string                 `json:"Effect"`
	Principal interface{}            `json:"Principal,omitempty"` // Can be string "*" or map[string]interface{}
	Action    interface{}            `json:"Action"`              // Can be string or []string
	Resource  interface{}            `json:"Resource"`            // Can be string or []string
	Condition map[string]interface{} `json:"Condition,omitempty"`
}

// VersioningConfig represents bucket versioning configuration
type VersioningConfig struct {
	Status string `json:"Status"` // Enabled, Suspended
}

// LifecycleConfig represents bucket lifecycle configuration
type LifecycleConfig struct {
	Rules []LifecycleRule `json:"Rules"`
}

// LifecycleRule represents a single lifecycle rule
type LifecycleRule struct {
	ID                             string                                   `json:"ID"`
	Status                         string                                   `json:"Status"` // Enabled, Disabled
	Filter                         LifecycleFilter                          `json:"Filter"`
	Expiration                     *LifecycleExpiration                     `json:"Expiration,omitempty"`
	NoncurrentVersionExpiration    *NoncurrentVersionExpiration             `json:"NoncurrentVersionExpiration,omitempty"`
	Transitions                    []LifecycleTransition                    `json:"Transitions,omitempty"`
	NoncurrentVersionTransitions   []NoncurrentVersionTransition            `json:"NoncurrentVersionTransitions,omitempty"`
	AbortIncompleteMultipartUpload *LifecycleAbortIncompleteMultipartUpload `json:"AbortIncompleteMultipartUpload,omitempty"`
}

// LifecycleFilter is the objects a rule acts on: those whose key starts with
// Prefix, that carry every one of Tags and whose size, in bytes, is above
// ObjectSizeGreaterThan and below ObjectSizeLessThan when these are set.
type LifecycleFilter struct {
	Prefix                string `json:"Prefix,omitempty"`
	Tags                  []Tag  `json:"Tags,omitempty"`
	ObjectSizeGreaterThan *int64 `json:"ObjectSizeGreaterThan,omitempty"`
	ObjectSizeLessThan    *int64 `json:"ObjectSizeLessThan,omitempty"`
	// Form is how the rule gave its prefix, read back the same:
	// FilterFormPrefix or FilterFormFilter. A rule stored before it was kept
	// has none.
	Form string `json:"Form,omitempty"`
}

// The forms a rule gives its prefix in: the rule's Prefix, or a Filter.
const (
	FilterFormPrefix = "Prefix"
	FilterFormFilter = "Filter"
)

// LifecycleExpiration represents object expiration settings
type LifecycleExpiration struct {
	Days                      *int       `json:"Days,omitempty"`
	Date                      *time.Time `json:"Date,omitempty"`
	ExpiredObjectDeleteMarker *bool      `json:"ExpiredObjectDeleteMarker,omitempty"`
}

// LifecycleTransition moves the current objects to StorageClass Days after
// they were written, or on Date.
type LifecycleTransition struct {
	Days         *int       `json:"Days,omitempty"`
	Date         *time.Time `json:"Date,omitempty"`
	StorageClass string     `json:"StorageClass"`
}

// NoncurrentVersionExpiration deletes the versions noncurrent for
// NoncurrentDays, but for the NewerNoncurrentVersions newest of each key.
type NoncurrentVersionExpiration struct {
	NoncurrentDays          int `json:"NoncurrentDays"`
	NewerNoncurrentVersions int `json:"NewerNoncurrentVersions,omitempty"`
}

// NoncurrentVersionTransition moves the versions noncurrent for
// NoncurrentDays to StorageClass, but for the NewerNoncurrentVersions newest
// of each key.
type NoncurrentVersionTransition struct {
	NoncurrentDays          int    `json:"NoncurrentDays"`
	NewerNoncurrentVersions int    `json:"NewerNoncurrentVersions,omitempty"`
	StorageClass            string `json:"StorageClass"`
}

// LifecycleAbortIncompleteMultipartUpload represents incomplete multipart upload abort settings
type LifecycleAbortIncompleteMultipartUpload struct {
	DaysAfterInitiation int `json:"DaysAfterInitiation"`
}

// CORSConfig represents bucket CORS configuration
type CORSConfig struct {
	CORSRules []CORSRule `json:"CORSRules"`
}

// CORSRule represents a single CORS rule
type CORSRule struct {
	ID             string   `json:"ID,omitempty"`
	AllowedHeaders []string `json:"AllowedHeaders,omitempty"`
	AllowedMethods []string `json:"AllowedMethods"`
	AllowedOrigins []string `json:"AllowedOrigins"`
	ExposeHeaders  []string `json:"ExposeHeaders,omitempty"`
	MaxAgeSeconds  *int     `json:"MaxAgeSeconds,omitempty"`
}

// ObjectLockConfig represents bucket object lock configuration
type ObjectLockConfig struct {
	ObjectLockEnabled bool            `json:"objectLockEnabled"`
	Rule              *ObjectLockRule `json:"rule,omitempty"`
}

// ObjectLockRule represents object lock rule
type ObjectLockRule struct {
	DefaultRetention *DefaultRetention `json:"defaultRetention,omitempty"`
}

// DefaultRetention represents default retention settings
type DefaultRetention struct {
	Mode  string `json:"mode"` // GOVERNANCE, COMPLIANCE
	Days  *int   `json:"days,omitempty"`
	Years *int   `json:"years,omitempty"`
}

// Tag represents a key-value tag
type Tag struct {
	Key   string `json:"Key"`
	Value string `json:"Value"`
}

// NotificationConfig represents bucket notification configuration.
type NotificationConfig struct {
	TopicConfigurations  []NotificationTarget `json:"TopicConfigurations,omitempty"`
	QueueConfigurations  []NotificationTarget `json:"QueueConfigurations,omitempty"`
	LambdaConfigurations []NotificationTarget `json:"LambdaConfigurations,omitempty"`
}

// NotificationTarget is a unified notification target (topic, queue, or lambda).
type NotificationTarget struct {
	ID       string              `json:"Id,omitempty"`
	Endpoint string              `json:"Endpoint"` // webhook URL (ARN treated as URL)
	Events   []string            `json:"Events"`
	Filter   *NotificationFilter `json:"Filter,omitempty"`
	// Set in the console; S3 carries neither, and keeps them by ID.
	Disabled bool              `json:"Disabled,omitempty"`
	Headers  map[string]string `json:"Headers,omitempty"`
}

// NotificationFilter holds simple prefix/suffix key filters for notifications.
type NotificationFilter struct {
	Prefix string `json:"Prefix,omitempty"`
	Suffix string `json:"Suffix,omitempty"`
}

// EncryptionConfig represents bucket encryption configuration
type EncryptionConfig struct {
	Type     string `json:"type"` // AES256, aws:kms
	KMSKeyID string `json:"kmsKeyId,omitempty"`
	// CustomerKeysAllowed: the bucket takes writes with SSE-C.
	CustomerKeysAllowed bool `json:"customerKeysAllowed"`
}

// AllowsCustomerKeys reports whether a bucket with this configuration takes
// writes with SSE-C: only when it is set, as in AWS since April 2026.
func (c *EncryptionConfig) AllowsCustomerKeys() bool {
	return c != nil && c.CustomerKeysAllowed
}

// PublicAccessBlock represents public access block configuration
type PublicAccessBlock struct {
	BlockPublicAcls       bool `json:"blockPublicAcls"`
	IgnorePublicAcls      bool `json:"ignorePublicAcls"`
	BlockPublicPolicy     bool `json:"blockPublicPolicy"`
	RestrictPublicBuckets bool `json:"restrictPublicBuckets"`
}

// AllPublicAccessBlocked is the Block Public Access a bucket a client creates
// has, as in AWS: everything blocked.
func AllPublicAccessBlocked() *PublicAccessBlock {
	return &PublicAccessBlock{BlockPublicAcls: true, IgnorePublicAcls: true, BlockPublicPolicy: true, RestrictPublicBuckets: true}
}

// OwnershipControlsConfig represents S3 bucket ownership controls configuration.
// ObjectOwnership controls how object ownership is managed for the bucket.
// Valid values: BucketOwnerEnforced (ACLs disabled), BucketOwnerPreferred, ObjectWriter.
type OwnershipControlsConfig struct {
	ObjectOwnership string `json:"objectOwnership"` // BucketOwnerEnforced | BucketOwnerPreferred | ObjectWriter
}

// The Object Ownership settings, as AWS names them. BucketOwnerEnforced turns a
// bucket's ACLs off: none is set on it or its objects, and none decides access.
// A bucket created through S3 or the console starts with it, as in AWS; one
// without a setting keeps its ACLs.
const (
	ObjectOwnershipBucketOwnerEnforced  = "BucketOwnerEnforced"
	ObjectOwnershipBucketOwnerPreferred = "BucketOwnerPreferred"
	ObjectOwnershipObjectWriter         = "ObjectWriter"
)

// ValidObjectOwnership reports whether s is an Object Ownership setting.
func ValidObjectOwnership(s string) bool {
	return s == ObjectOwnershipBucketOwnerEnforced || s == ObjectOwnershipBucketOwnerPreferred || s == ObjectOwnershipObjectWriter
}

// LoggingConfig represents S3 server access logging configuration for a bucket.
type LoggingConfig struct {
	TargetBucket string `json:"targetBucket"` // Bucket where access logs are delivered
	TargetPrefix string `json:"targetPrefix"` // Key prefix for log objects (e.g. "logs/")
}
