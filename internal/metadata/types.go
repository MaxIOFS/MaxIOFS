package metadata

import (
	"strings"
	"time"
)

// ObjectMetadata represents metadata for a stored object
type ObjectMetadata struct {
	// Basic properties
	Bucket       string    `json:"bucket"`
	Key          string    `json:"key"`
	VersionID    string    `json:"version_id,omitempty"`
	IsLatest     bool      `json:"is_latest,omitempty"`
	Size         int64     `json:"size"`
	LastModified time.Time `json:"last_modified"`
	// WrittenAt is when the node that took the write wrote it (unix
	// nanoseconds); a copy keeps it. LastModified is whole seconds: this
	// orders two writes of one second between nodes. 0 when written before.
	WrittenAt int64 `json:"written_at,omitempty"`
	// Locations are the cluster nodes that hold, or are to hold, the data;
	// every node holds the entry. Empty outside a cluster and for entries
	// written before: the data is where the file is. LocationsGen numbers the
	// change that set them: 0 for the write, one more on each change; every
	// node keeps the highest.
	Locations    []string `json:"locations,omitempty"`
	LocationsGen int64    `json:"locations_gen,omitempty"`
	// ECData above 0 cuts the data in Reed-Solomon shards: ECData data
	// shards, ECParity parity shards, ECBlock bytes of each shard per stripe.
	// Locations[i] holds shard i; no node holds the whole data.
	ECData             int    `json:"ec_data,omitempty"`
	ECParity           int    `json:"ec_parity,omitempty"`
	ECBlock            int    `json:"ec_block,omitempty"`
	ETag               string `json:"etag"`
	ContentType        string `json:"content_type"`
	StorageClass       string `json:"storage_class,omitempty"`
	ContentDisposition string `json:"content_disposition,omitempty"`
	ContentEncoding    string `json:"content_encoding,omitempty"`
	CacheControl       string `json:"cache_control,omitempty"`
	ContentLanguage    string `json:"content_language,omitempty"`
	Expires            string `json:"expires,omitempty"`

	// Custom metadata (user-defined headers)
	Metadata map[string]string `json:"metadata,omitempty"`

	// Tags
	Tags map[string]string `json:"tags,omitempty"`

	// Object Lock
	Retention *RetentionMetadata `json:"retention,omitempty"`
	LegalHold bool               `json:"legal_hold,omitempty"`

	// ACL
	ACL *ACLMetadata `json:"acl,omitempty"`

	// Checksum (S3 additional integrity algorithms)
	ChecksumAlgorithm string `json:"checksum_algorithm,omitempty"` // CRC32, CRC32C, SHA1, SHA256
	ChecksumValue     string `json:"checksum_value,omitempty"`     // base64-encoded checksum
	ChecksumType      string `json:"checksum_type,omitempty"`      // COMPOSITE, or FULL_OBJECT when empty
	// PartChecksums are the raw checksums of its parts, one after another.
	PartChecksums []byte `json:"part_checksums,omitempty"`

	// Parts are the parts an object written in parts was written in, in
	// order, as runs of parts of one size; empty for one written whole or
	// before.
	Parts []PartRun `json:"parts,omitempty"`

	// Restore (S3 Glacier restore status)
	RestoreStatus    string     `json:"restore_status,omitempty"`     // "ongoing" | "restored"
	RestoreExpiresAt *time.Time `json:"restore_expires_at,omitempty"` // when the restore copy expires

	// Encryption
	SSEAlgorithm string `json:"sse_algorithm,omitempty"`
	SSEKeyID     string `json:"sse_key_id,omitempty"`
	// CustomerDEK and CustomerDEKIV: for an object encrypted with a customer
	// key (SSE-C), its DEK wrapped with that key and the nonce of the wrap,
	// in hex. Every node checks a request's key with them.
	CustomerDEK   string `json:"customer_dek,omitempty"`
	CustomerDEKIV string `json:"customer_dek_iv,omitempty"`

	// Multipart upload tracking
	UploadID string `json:"upload_id,omitempty"`

	// Internal tracking
	TenantID  string    `json:"tenant_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// StoredHeaders are the headers an object keeps from its write and is read
// with.
var StoredHeaders = []string{"Cache-Control", "Content-Disposition", "Content-Encoding", "Content-Language", "Expires"}

// storedHeaderFields are o's fields of StoredHeaders, in their order.
func (o *ObjectMetadata) storedHeaderFields() []*string {
	return []*string{&o.CacheControl, &o.ContentDisposition, &o.ContentEncoding, &o.ContentLanguage, &o.Expires}
}

// TakeStoredHeaders gives o the headers m holds under their lowercase names.
func (o *ObjectMetadata) TakeStoredHeaders(m map[string]string) {
	for i, field := range o.storedHeaderFields() {
		*field = m[strings.ToLower(StoredHeaders[i])]
	}
}

// PartRun is a run of parts of one size.
type PartRun struct {
	Size  int64 `json:"size"`
	Count int   `json:"count"`
}

// BucketMetadata represents metadata for a bucket
type BucketMetadata struct {
	// Basic properties
	Name      string    `json:"name"`
	TenantID  string    `json:"tenant_id,omitempty"`
	OwnerID   string    `json:"owner_id"`
	OwnerType string    `json:"owner_type"` // "user" or "tenant"
	Region    string    `json:"region,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// Configuration
	Versioning        *VersioningMetadata        `json:"versioning,omitempty"`
	ObjectLock        *ObjectLockMetadata        `json:"object_lock,omitempty"`
	Policy            *PolicyMetadata            `json:"policy,omitempty"`
	Lifecycle         *LifecycleMetadata         `json:"lifecycle,omitempty"`
	CORS              *CORSMetadata              `json:"cors,omitempty"`
	Encryption        *EncryptionMetadata        `json:"encryption,omitempty"`
	PublicAccessBlock *PublicAccessBlockMetadata `json:"public_access_block,omitempty"`
	OwnershipControls string                     `json:"ownership_controls,omitempty"` // BucketOwnerEnforced | BucketOwnerPreferred | ObjectWriter
	Website           *WebsiteMetadata           `json:"website,omitempty"`
	Notification      *NotificationMetadata      `json:"notification,omitempty"`
	Logging           *LoggingMetadata           `json:"logging,omitempty"`

	// Tags and custom metadata
	Tags     map[string]string `json:"tags,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`

	// Cached metrics (updated incrementally for performance)
	ObjectCount int64 `json:"object_count"`
	TotalSize   int64 `json:"total_size"`

	Quota *BucketQuota `json:"quota,omitempty"`
}

// BucketMovingKey marks, in a bucket's Metadata, a copy a bucket migration of
// an earlier version was filling or left behind. Such a copy is not listed and
// does not answer for the bucket.
const BucketMovingKey = "cluster:migration"

// Moving reports whether b is such a copy.
func (b *BucketMetadata) Moving() bool {
	return b != nil && b.Metadata[BucketMovingKey] != ""
}

// BucketQuota defines optional storage limits for a single bucket.
type BucketQuota struct {
	MaxSizeBytes   int64 `json:"max_size_bytes,omitempty"`   // hard cap on total stored bytes (0 = unlimited)
	MaxObjectCount int64 `json:"max_object_count,omitempty"` // hard cap on object count (0 = unlimited)
}

// WebsiteMetadata represents static website hosting configuration for a bucket.
// IndexDocument is the suffix served when a directory path is requested (e.g. "index.html").
// ErrorDocument is the object key served on 4xx errors (e.g. "error.html").
type WebsiteMetadata struct {
	IndexDocument string                       `json:"index_document"`
	ErrorDocument string                       `json:"error_document,omitempty"` // optional; when set, persist so it loads back
	RoutingRules  []WebsiteRoutingRuleMetadata `json:"routing_rules,omitempty"`
}

// WebsiteRoutingRuleMetadata represents a single URL rewrite/redirect rule.
type WebsiteRoutingRuleMetadata struct {
	Condition WebsiteRoutingConditionMetadata `json:"condition,omitempty"`
	Redirect  WebsiteRoutingRedirectMetadata  `json:"redirect"`
}

// WebsiteRoutingConditionMetadata specifies when a routing rule is applied.
type WebsiteRoutingConditionMetadata struct {
	HTTPErrorCodeReturnedEquals string `json:"http_error_code,omitempty"`
	KeyPrefixEquals             string `json:"key_prefix_equals,omitempty"`
}

// WebsiteRoutingRedirectMetadata describes the redirect to perform.
type WebsiteRoutingRedirectMetadata struct {
	HostName             string `json:"host_name,omitempty"`
	HTTPRedirectCode     string `json:"http_redirect_code,omitempty"`
	Protocol             string `json:"protocol,omitempty"`
	ReplaceKeyPrefixWith string `json:"replace_key_prefix_with,omitempty"`
	ReplaceKeyWith       string `json:"replace_key_with,omitempty"`
}

// NotificationMetadata persists bucket notification configuration.
// Each entry in the slices maps to an S3 notification target.
// The Endpoint field holds the webhook URL (MaxIOFS treats ARN values as HTTP endpoints).
type NotificationMetadata struct {
	TopicConfigurations  []NotificationTargetMetadata `json:"topic_configurations,omitempty"`
	QueueConfigurations  []NotificationTargetMetadata `json:"queue_configurations,omitempty"`
	LambdaConfigurations []NotificationTargetMetadata `json:"lambda_configurations,omitempty"`
}

// NotificationTargetMetadata represents a single notification target with its event filters.
type NotificationTargetMetadata struct {
	ID       string                      `json:"id,omitempty"`
	Endpoint string                      `json:"endpoint"` // webhook URL (from Topic/Queue/Lambda ARN)
	Events   []string                    `json:"events"`
	Filter   *NotificationFilterMetadata `json:"filter,omitempty"`
	Disabled bool                        `json:"disabled,omitempty"`
	Headers  map[string]string           `json:"headers,omitempty"`
}

// NotificationFilterMetadata holds key-based filter rules.
type NotificationFilterMetadata struct {
	Prefix string `json:"prefix,omitempty"`
	Suffix string `json:"suffix,omitempty"`
}

// LoggingMetadata represents S3 server access logging configuration for a bucket.
type LoggingMetadata struct {
	TargetBucket string `json:"target_bucket"` // Bucket where access logs are delivered
	TargetPrefix string `json:"target_prefix"` // Key prefix for log objects (e.g. "logs/")
}

// VersioningMetadata represents bucket versioning configuration
type VersioningMetadata struct {
	Status    string `json:"status"` // "Enabled", "Suspended"
	MFADelete bool   `json:"mfa_delete,omitempty"`
}

// ObjectLockMetadata represents bucket object lock configuration
type ObjectLockMetadata struct {
	Enabled bool                    `json:"enabled"`
	Rule    *ObjectLockRuleMetadata `json:"rule,omitempty"`
}

// ObjectLockRuleMetadata represents the default retention rule
type ObjectLockRuleMetadata struct {
	DefaultRetention *RetentionMetadata `json:"default_retention,omitempty"`
}

// RetentionMetadata represents object retention configuration
// For bucket default retention: Uses Days/Years (one of them, not both)
// For object retention: Uses RetainUntilDate
type RetentionMetadata struct {
	Mode            string    `json:"mode"` // "GOVERNANCE" or "COMPLIANCE"
	RetainUntilDate time.Time `json:"retain_until_date,omitempty"`
	Days            *int      `json:"days,omitempty"`  // For bucket default retention
	Years           *int      `json:"years,omitempty"` // For bucket default retention
}

// PolicyMetadata represents bucket policy
type PolicyMetadata struct {
	Version   string            `json:"version"`
	Statement []PolicyStatement `json:"statement"`
	Text      string            `json:"text,omitempty"`
}

// PolicyStatement represents a single policy statement
type PolicyStatement struct {
	Sid       string                 `json:"sid,omitempty"`
	Effect    string                 `json:"effect"`              // "Allow" or "Deny"
	Principal interface{}            `json:"principal,omitempty"` // Can be string "*" or map[string]interface{}
	Action    interface{}            `json:"action"`              // Can be string or []string
	Resource  interface{}            `json:"resource"`            // Can be string or []string
	Condition map[string]interface{} `json:"condition,omitempty"`
}

// LifecycleMetadata represents bucket lifecycle configuration
type LifecycleMetadata struct {
	Rules []LifecycleRule `json:"rules"`
}

// LifecycleRule represents a single lifecycle rule
type LifecycleRule struct {
	ID                             string                  `json:"id"`
	Status                         string                  `json:"status"` // "Enabled" or "Disabled"
	Filter                         *LifecycleFilter        `json:"filter,omitempty"`
	Expiration                     *LifecycleExpiration    `json:"expiration,omitempty"`
	Transitions                    []LifecycleTransition   `json:"transitions,omitempty"`
	NoncurrentVersionExpiration    *NoncurrentExpiration   `json:"noncurrent_version_expiration,omitempty"`
	NoncurrentVersionTransitions   []NoncurrentTransition  `json:"noncurrent_version_transitions,omitempty"`
	AbortIncompleteMultipartUpload *AbortMultipartMetadata `json:"abort_incomplete_multipart_upload,omitempty"`
}

// LifecycleFilter represents lifecycle rule filter
type LifecycleFilter struct {
	Prefix                string            `json:"prefix,omitempty"`
	Tags                  map[string]string `json:"tags,omitempty"`
	ObjectSizeGreaterThan *int64            `json:"object_size_greater_than,omitempty"`
	ObjectSizeLessThan    *int64            `json:"object_size_less_than,omitempty"`
	And                   *LifecycleAnd     `json:"and,omitempty"`
	Form                  string            `json:"form,omitempty"`
}

// LifecycleAnd combines multiple filter criteria
type LifecycleAnd struct {
	Prefix string            `json:"prefix,omitempty"`
	Tags   map[string]string `json:"tags,omitempty"`
}

// LifecycleExpiration represents object expiration
type LifecycleExpiration struct {
	Days                      int    `json:"days,omitempty"`
	Date                      string `json:"date,omitempty"`
	ExpiredObjectDeleteMarker bool   `json:"expired_object_delete_marker,omitempty"`
}

// LifecycleTransition represents storage class transition
type LifecycleTransition struct {
	Days         int    `json:"days,omitempty"`
	Date         string `json:"date,omitempty"`
	StorageClass string `json:"storage_class"`
}

// NoncurrentExpiration represents noncurrent version expiration
type NoncurrentExpiration struct {
	NoncurrentDays          int `json:"noncurrent_days"`
	NewerNoncurrentVersions int `json:"newer_noncurrent_versions,omitempty"`
}

// NoncurrentTransition represents noncurrent version transition
type NoncurrentTransition struct {
	NoncurrentDays          int    `json:"noncurrent_days"`
	NewerNoncurrentVersions int    `json:"newer_noncurrent_versions,omitempty"`
	StorageClass            string `json:"storage_class"`
}

// AbortMultipartMetadata represents abort incomplete multipart upload configuration
type AbortMultipartMetadata struct {
	DaysAfterInitiation int `json:"days_after_initiation"`
}

// CORSMetadata represents bucket CORS configuration
type CORSMetadata struct {
	Rules []CORSRule `json:"rules"`
}

// CORSRule represents a single CORS rule
type CORSRule struct {
	ID             string   `json:"id,omitempty"`
	AllowedOrigins []string `json:"allowed_origins"`
	AllowedMethods []string `json:"allowed_methods"`
	AllowedHeaders []string `json:"allowed_headers,omitempty"`
	ExposeHeaders  []string `json:"expose_headers,omitempty"`
	MaxAgeSeconds  int      `json:"max_age_seconds,omitempty"`
}

// EncryptionMetadata represents bucket encryption configuration
type EncryptionMetadata struct {
	Rules []EncryptionRule `json:"rules"`
}

// EncryptionRule represents encryption rule
type EncryptionRule struct {
	ApplyServerSideEncryptionByDefault *SSEConfig `json:"apply_server_side_encryption_by_default,omitempty"`
	BucketKeyEnabled                   bool       `json:"bucket_key_enabled,omitempty"`
	// CustomerKeysAllowed: writes with SSE-C are taken. They are refused
	// unless it is set, as in AWS since April 2026.
	CustomerKeysAllowed bool `json:"customer_keys_allowed,omitempty"`
}

// SSEConfig represents server-side encryption configuration
type SSEConfig struct {
	SSEAlgorithm   string `json:"sse_algorithm"` // "AES256" or "aws:kms"
	KMSMasterKeyID string `json:"kms_master_key_id,omitempty"`
}

// PublicAccessBlockMetadata represents public access block configuration
type PublicAccessBlockMetadata struct {
	BlockPublicAcls       bool `json:"block_public_acls"`
	IgnorePublicAcls      bool `json:"ignore_public_acls"`
	BlockPublicPolicy     bool `json:"block_public_policy"`
	RestrictPublicBuckets bool `json:"restrict_public_buckets"`
}

// ACLMetadata represents object/bucket ACL
type ACLMetadata struct {
	Owner  *Owner  `json:"owner,omitempty"`
	Grants []Grant `json:"grants,omitempty"`
}

// Owner represents the owner of an object/bucket
type Owner struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name,omitempty"`
}

// Grant represents a single ACL grant
type Grant struct {
	Grantee    *Grantee `json:"grantee"`
	Permission string   `json:"permission"` // "READ", "WRITE", "READ_ACP", "WRITE_ACP", "FULL_CONTROL"
}

// Grantee represents the entity receiving permissions
type Grantee struct {
	Type         string `json:"type"` // "CanonicalUser", "Group", "AmazonCustomerByEmail"
	ID           string `json:"id,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
	EmailAddress string `json:"email_address,omitempty"`
	URI          string `json:"uri,omitempty"`
}

// MultipartUploadMetadata represents metadata for a multipart upload
type MultipartUploadMetadata struct {
	UploadID     string            `json:"upload_id"`
	Bucket       string            `json:"bucket"`
	Key          string            `json:"key"`
	Initiated    time.Time         `json:"initiated"`
	StorageClass string            `json:"storage_class,omitempty"`
	Metadata     map[string]string `json:"metadata,omitempty"`
	ContentType  string            `json:"content_type,omitempty"`
	// Who started the upload; empty for uploads started before it was kept.
	TenantID     string `json:"tenant_id,omitempty"`
	OwnerID      string `json:"owner_id"`
	InitiatorARN string `json:"initiator_arn,omitempty"`
	// PartDEK, PartDEKIV and PartKEKVersion: the upload's DEK wrapped with
	// the KEK; its parts are encrypted with it. CustomerDEK and CustomerDEKIV:
	// for an upload with a customer key (SSE-C), the same DEK wrapped with it.
	PartDEK        string `json:"part_dek,omitempty"`
	PartDEKIV      string `json:"part_dek_iv,omitempty"`
	PartKEKVersion int    `json:"part_kek_version,omitempty"`
	CustomerDEK    string `json:"customer_dek,omitempty"`
	CustomerDEKIV  string `json:"customer_dek_iv,omitempty"`
	// The checksum the upload was created to have; empty for none.
	ChecksumAlgorithm string `json:"checksum_algorithm,omitempty"`
	ChecksumType      string `json:"checksum_type,omitempty"`
}

// FinishedUpload is what is kept of a multipart upload once it is completed or
// aborted: enough to answer the same completion or abort sent again.
type FinishedUpload struct {
	UploadID string `json:"upload_id"`
	Bucket   string `json:"bucket"`
	Key      string `json:"key"`
	Aborted  bool   `json:"aborted,omitempty"`
	// ETag, VersionID and Parts are those of a completed upload; Parts is
	// the digest of the part list it was completed with.
	ETag       string    `json:"etag,omitempty"`
	VersionID  string    `json:"version_id,omitempty"`
	Parts      string    `json:"parts,omitempty"`
	FinishedAt time.Time `json:"finished_at"`

	ChecksumAlgorithm string `json:"checksum_algorithm,omitempty"`
	ChecksumValue     string `json:"checksum_value,omitempty"`
	ChecksumType      string `json:"checksum_type,omitempty"`
}

// PartMetadata represents metadata for a multipart upload part
type PartMetadata struct {
	UploadID     string    `json:"upload_id"`
	PartNumber   int       `json:"part_number"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"last_modified"`

	ChecksumAlgorithm string `json:"checksum_algorithm,omitempty"`
	ChecksumValue     string `json:"checksum_value,omitempty"`
}

// ObjectVersion represents a version of an object
// VersionsPage is one page of the versions of a bucket: keys ascending, the
// versions of a key newest first. The markers name the last entry returned.
type VersionsPage struct {
	Versions            []*ObjectVersion
	CommonPrefixes      []string
	IsTruncated         bool
	NextKeyMarker       string
	NextVersionIDMarker string
}

type ObjectVersion struct {
	VersionID    string    `json:"version_id"`
	IsLatest     bool      `json:"is_latest"`
	Key          string    `json:"key"`
	Size         int64     `json:"size"`
	ETag         string    `json:"etag"`
	LastModified time.Time `json:"last_modified"`
	WrittenAt    int64     `json:"written_at,omitempty"`
	StorageClass string    `json:"storage_class,omitempty"`
	OwnerID      string    `json:"owner_id,omitempty"`
}
