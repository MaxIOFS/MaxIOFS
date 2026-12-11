package bucket

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
)

// bucketManager implements the Manager interface.
type badgerBucketManager struct {
	recorder      BucketMetricsRecorder
	storage       storage.Backend
	metadataStore metadata.Store
	aclManager    acl.Manager
	auditManager  *audit.Manager

	bgwork.Worker

	quotaAlertCb func(tenantID, bucketName string, currentBytes, maxBytes int64)

	ownerPolicyCb func(bucketName, tenantID, ownerID string, created bool)
	removedCb     func(ctx context.Context, tenantID, name string)
}

// SetBucketRemovedCallback registers what runs after a bucket is removed from
// this node, however it was removed: deleted by a client or another node,
// moved to another node.
func (bm *badgerBucketManager) SetBucketRemovedCallback(cb func(ctx context.Context, tenantID, name string)) {
	bm.removedCb = cb
}

// SetBucketOwnerPolicyCallback registers the hook that writes a bucket owner's
// policy on creation and removes it on deletion.
func (bm *badgerBucketManager) SetBucketOwnerPolicyCallback(cb func(bucketName, tenantID, ownerID string, created bool)) {
	bm.ownerPolicyCb = cb
}

// SetBucketQuotaAlertCallback registers a callback fired after every cached-size
// change on a bucket, mirroring the tenant storage-quota alert mechanism.
func (bm *badgerBucketManager) SetBucketQuotaAlertCallback(cb func(tenantID, bucketName string, currentBytes, maxBytes int64)) {
	bm.quotaAlertCb = cb
}

func (bm *badgerBucketManager) fireBucketQuotaAlert(tenantID, name string) {
	if bm.quotaAlertCb == nil {
		return
	}
	bm.Spawn(func() {
		meta, err := bm.metadataStore.GetBucket(context.Background(), tenantID, name)
		if err != nil || meta == nil || meta.Quota == nil || meta.Quota.MaxSizeBytes == 0 {
			return // unlimited or bucket not found — nothing to alert on
		}
		bm.quotaAlertCb(tenantID, name, meta.TotalSize, meta.Quota.MaxSizeBytes)
	})
}

// newBucketManager creates a new bucket manager backed by any metadata.Store
// that also implements metadata.RawKVStore (e.g. PebbleStore).
func NewBadgerManager(storage storage.Backend, metadataStore metadata.Store) Manager {
	var aclMgr acl.Manager
	if kvStore, ok := metadataStore.(metadata.RawKVStore); ok {
		aclMgr = acl.NewManager(kvStore)
	}

	return &badgerBucketManager{
		storage:       storage,
		metadataStore: metadataStore,
		aclManager:    aclMgr,
	}
}

// SetAuditManager sets the audit manager for logging events
func (bm *badgerBucketManager) SetAuditManager(auditMgr *audit.Manager) {
	bm.auditManager = auditMgr
}

// logAuditEvent is a helper function to log audit events
// It safely checks if audit manager is available before logging
func (bm *badgerBucketManager) logAuditEvent(ctx context.Context, event *audit.AuditEvent) {
	if bm.auditManager == nil {
		return
	}

	if err := bm.auditManager.LogEvent(ctx, event); err != nil {
		logrus.WithError(err).WithField("event_type", event.EventType).Warn("Failed to write audit log event")
	}
}

// BucketMetricsRecorder counts bucket creations, deletions and configuration
// changes, and Object Lock configuration changes.
type BucketMetricsRecorder interface {
	RecordBucketOperation(operation, bucket string, success bool)
	RecordObjectLockOperation(operation, bucket string, success bool)
}

// SetMetricsRecorder sets where bucket operations are counted. Set before use.
func (bm *badgerBucketManager) SetMetricsRecorder(r BucketMetricsRecorder) {
	bm.recorder = r
}

// record counts operation on bucket, audits it if it changed one of its
// settings, and returns err. A failed operation names no bucket in the
// metrics: it may name one that does not exist, and each name would be a new
// series.
func (bm *badgerBucketManager) record(ctx context.Context, operation, tenantID, bucket string, err error, details ...map[string]interface{}) error {
	if err == nil {
		bm.AuditSetting(ctx, operation, tenantID, bucket, details...)
	}
	if bm.recorder != nil {
		if err != nil {
			bucket = ""
		}
		bm.recorder.RecordBucketOperation(operation, bucket, err == nil)
	}
	return err
}

// settingEvents are the audit events of the operations that change a
// setting of a bucket.
var settingEvents = map[string]string{
	"PutBucketInventoryConfiguration":    audit.EventTypeBucketInventoryChanged,
	"DeleteBucketInventoryConfiguration": audit.EventTypeBucketInventoryChanged,
	"PutBucketPolicy":                    audit.EventTypeBucketPolicyChanged,
	"DeleteBucketPolicy":                 audit.EventTypeBucketPolicyChanged,
	"PutBucketVersioning":                audit.EventTypeBucketVersioningChanged,
	"PutBucketLifecycleConfiguration":    audit.EventTypeBucketLifecycleChanged,
	"DeleteBucketLifecycle":              audit.EventTypeBucketLifecycleChanged,
	"PutBucketCors":                      audit.EventTypeBucketCORSChanged,
	"DeleteBucketCors":                   audit.EventTypeBucketCORSChanged,
	"PutBucketWebsite":                   audit.EventTypeBucketWebsiteChanged,
	"DeleteBucketWebsite":                audit.EventTypeBucketWebsiteChanged,
	"PutBucketQuota":                     audit.EventTypeBucketQuotaChanged,
	"DeleteBucketQuota":                  audit.EventTypeBucketQuotaChanged,
	"PutPublicAccessBlock":               audit.EventTypeBucketPublicAccessBlockChanged,
	"DeletePublicAccessBlock":            audit.EventTypeBucketPublicAccessBlockChanged,
	"PutBucketOwnershipControls":         audit.EventTypeBucketOwnershipControlsChanged,
	"DeleteBucketOwnershipControls":      audit.EventTypeBucketOwnershipControlsChanged,
	"PutBucketLogging":                   audit.EventTypeBucketLoggingChanged,
	"DeleteBucketLogging":                audit.EventTypeBucketLoggingChanged,
	"PutBucketEncryption":                audit.EventTypeBucketEncryptionChanged,
	"DeleteBucketEncryption":             audit.EventTypeBucketEncryptionChanged,
	"PutBucketNotificationConfiguration": audit.EventTypeBucketNotificationChanged,
	"DeleteBucketNotification":           audit.EventTypeBucketNotificationChanged,
	"PutBucketTagging":                   audit.EventTypeBucketTaggingChanged,
	"DeleteBucketTagging":                audit.EventTypeBucketTaggingChanged,
	"PutObjectLockConfiguration":         audit.EventTypeBucketObjectLockChanged,
	"PutBucketAcl":                       audit.EventTypeBucketACLChanged,
}

type withinCreationKey struct{}

// WithinCreation marks ctx as that of a bucket being created: the settings
// it is given are part of its creation, and not audited as changes.
func WithinCreation(ctx context.Context) context.Context {
	return context.WithValue(ctx, withinCreationKey{}, true)
}

// AuditSetting records that the user of ctx changed a setting of a bucket,
// when that is what operation does.
func (bm *badgerBucketManager) AuditSetting(ctx context.Context, operation, tenantID, name string, details ...map[string]interface{}) {
	event, changes := settingEvents[operation]
	user, _ := auth.GetUserFromContext(ctx)
	if !changes || user == nil || ctx.Value(withinCreationKey{}) != nil {
		return
	}
	action := audit.ActionUpdate
	if strings.HasPrefix(operation, "Delete") {
		action = audit.ActionDelete
	}
	entry := &audit.AuditEvent{
		TenantID:     tenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    event,
		ResourceType: audit.ResourceTypeBucket,
		ResourceID:   name,
		ResourceName: name,
		Action:       action,
		Status:       audit.StatusSuccess,
	}
	if len(details) > 0 {
		entry.Details = details[0]
	}
	bm.logAuditEvent(ctx, entry)
}

func (bm *badgerBucketManager) CreateBucket(ctx context.Context, tenantID, name string, ownerID string) error {
	return bm.record(ctx, "CreateBucket", tenantID, name, bm.createBucket(ctx, tenantID, name, ownerID))
}

func (bm *badgerBucketManager) UpdateBucket(ctx context.Context, tenantID, name string, bucket *Bucket) error {
	return bm.record(ctx, "UpdateBucket", tenantID, name, bm.updateBucket(ctx, tenantID, name, bucket))
}

func (bm *badgerBucketManager) DeleteBucket(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucket", tenantID, name, bm.deleteBucket(ctx, tenantID, name))
}

func (bm *badgerBucketManager) ForceDeleteBucket(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "ForceDeleteBucket", tenantID, name, bm.forceDeleteBucket(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetBucketPolicy(ctx context.Context, tenantID, name string, policy *Policy) error {
	return bm.record(ctx, "PutBucketPolicy", tenantID, name, bm.setBucketPolicy(ctx, tenantID, name, policy))
}

func (bm *badgerBucketManager) DeleteBucketPolicy(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketPolicy", tenantID, name, bm.deleteBucketPolicy(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetVersioning(ctx context.Context, tenantID, name string, config *VersioningConfig) error {
	return bm.record(ctx, "PutBucketVersioning", tenantID, name, bm.setVersioning(ctx, tenantID, name, config),
		map[string]interface{}{"status": config.Status})
}

func (bm *badgerBucketManager) SetLifecycle(ctx context.Context, tenantID, name string, config *LifecycleConfig) error {
	return bm.record(ctx, "PutBucketLifecycleConfiguration", tenantID, name, bm.setLifecycle(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteLifecycle(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketLifecycle", tenantID, name, bm.deleteLifecycle(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetCORS(ctx context.Context, tenantID, name string, config *CORSConfig) error {
	return bm.record(ctx, "PutBucketCors", tenantID, name, bm.setCORS(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteCORS(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketCors", tenantID, name, bm.deleteCORS(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetWebsite(ctx context.Context, tenantID, name string, config *WebsiteConfig) error {
	return bm.record(ctx, "PutBucketWebsite", tenantID, name, bm.setWebsite(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteWebsite(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketWebsite", tenantID, name, bm.deleteWebsite(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetQuota(ctx context.Context, tenantID, name string, quota *metadata.BucketQuota) error {
	return bm.record(ctx, "PutBucketQuota", tenantID, name, bm.setQuota(ctx, tenantID, name, quota))
}

func (bm *badgerBucketManager) DeleteQuota(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketQuota", tenantID, name, bm.deleteQuota(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetPublicAccessBlock(ctx context.Context, tenantID, name string, config *PublicAccessBlock) error {
	return bm.record(ctx, "PutPublicAccessBlock", tenantID, name, bm.setPublicAccessBlock(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeletePublicAccessBlock(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeletePublicAccessBlock", tenantID, name, bm.deletePublicAccessBlock(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetOwnershipControls(ctx context.Context, tenantID, name string, config *OwnershipControlsConfig) error {
	return bm.record(ctx, "PutBucketOwnershipControls", tenantID, name, bm.setOwnershipControls(ctx, tenantID, name, config),
		map[string]interface{}{"object_ownership": config.ObjectOwnership})
}

func (bm *badgerBucketManager) DeleteOwnershipControls(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketOwnershipControls", tenantID, name, bm.deleteOwnershipControls(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetLogging(ctx context.Context, tenantID, name string, config *LoggingConfig) error {
	return bm.record(ctx, "PutBucketLogging", tenantID, name, bm.setLogging(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteLogging(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketLogging", tenantID, name, bm.deleteLogging(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetEncryption(ctx context.Context, tenantID, name string, config *EncryptionConfig) error {
	return bm.record(ctx, "PutBucketEncryption", tenantID, name, bm.setEncryption(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteEncryption(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketEncryption", tenantID, name, bm.deleteEncryption(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetNotification(ctx context.Context, tenantID, name string, config *NotificationConfig) error {
	return bm.record(ctx, "PutBucketNotificationConfiguration", tenantID, name, bm.setNotification(ctx, tenantID, name, config))
}

func (bm *badgerBucketManager) DeleteNotification(ctx context.Context, tenantID, name string) error {
	return bm.record(ctx, "DeleteBucketNotification", tenantID, name, bm.deleteNotification(ctx, tenantID, name))
}

func (bm *badgerBucketManager) SetBucketTags(ctx context.Context, tenantID, name string, tags map[string]string) error {
	operation := "PutBucketTagging"
	if len(tags) == 0 {
		operation = "DeleteBucketTagging"
	}
	return bm.record(ctx, operation, tenantID, name, bm.setBucketTags(ctx, tenantID, name, tags))
}

func (bm *badgerBucketManager) SetObjectLockConfig(ctx context.Context, tenantID, name string, config *ObjectLockConfig) error {
	err := bm.setObjectLockConfig(ctx, tenantID, name, config)
	if bm.recorder != nil {
		bucket := name
		if err != nil {
			bucket = ""
		}
		bm.recorder.RecordObjectLockOperation("PutObjectLockConfiguration", bucket, err == nil)
	}
	return bm.record(ctx, "PutObjectLockConfiguration", tenantID, name, err, lockDetails(config))
}

// lockDetails are what the audit log keeps of an Object Lock configuration.
func lockDetails(config *ObjectLockConfig) map[string]interface{} {
	if config == nil {
		return nil
	}
	details := map[string]interface{}{"enabled": config.ObjectLockEnabled}
	if config.Rule == nil || config.Rule.DefaultRetention == nil {
		return details
	}
	retention := config.Rule.DefaultRetention
	details["mode"] = retention.Mode
	if retention.Days != nil {
		details["days"] = *retention.Days
	}
	if retention.Years != nil {
		details["years"] = *retention.Years
	}
	return details
}

func (bm *badgerBucketManager) SetBucketACL(ctx context.Context, tenantID, name string, aclInterface interface{}) error {
	return bm.record(ctx, "PutBucketAcl", tenantID, name, bm.setBucketACL(ctx, tenantID, name, aclInterface))
}

// CreateBucket creates a new bucket
func (bm *badgerBucketManager) createBucket(ctx context.Context, tenantID, name string, ownerID string) error {
	// Validate bucket name
	if err := ValidateBucketName(name); err != nil {
		return err
	}

	// Determine ownership - AWS S3 compatible behavior
	// Owner is the user who created the bucket (Canonical User ID)
	ownerType := "user"
	if ownerID == "" && tenantID != "" {
		// Fallback for backward compatibility if no owner specified
		ownerType = "tenant"
		ownerID = tenantID
	}

	// Create bucket metadata
	bucket := &Bucket{
		Name:       name,
		TenantID:   tenantID,
		OwnerType:  ownerType,
		OwnerID:    ownerID,
		CreatedAt:  time.Now(),
		Region:     "us-east-1",
		Metadata:   make(map[string]string),
		Encryption: nil,
	}

	// Store bucket metadata in the active metadata store.
	metaBucket := toMetadataBucket(bucket)

	if err := CreateEntry(ctx, bm.metadataStore, bm.storage, metaBucket); err != nil {
		if err == metadata.ErrBucketAlreadyExists {
			return ErrBucketAlreadyExists
		}
		return err
	}

	// The creator's access to their own bucket is a policy like any other.
	if bm.ownerPolicyCb != nil {
		bm.ownerPolicyCb(name, tenantID, ownerID, true)
	}

	// AWS S3 compatible: Owner is the user who created the bucket (Canonical User ID)
	if bm.aclManager != nil {
		defaultACL := acl.CreateDefaultACL(ownerID, "Bucket Owner")
		if err := bm.aclManager.SetBucketACL(ctx, tenantID, name, defaultACL); err != nil {
			logrus.WithError(err).WithFields(logrus.Fields{
				"tenant_id": tenantID,
				"bucket":    name,
				"owner_id":  ownerID,
			}).Warn("Failed to persist default bucket ACL")
		}
	} else {
		logrus.WithField("bucket", name).Warn("ACL manager not initialized during bucket creation")
	}

	// Create bucket directory in storage
	err := bm.storage.CreateBucket(ctx, bm.getTenantBucketPath(tenantID, name))
	if err != nil {
		if delErr := bm.metadataStore.DeleteBucket(ctx, tenantID, name); delErr != nil && delErr != metadata.ErrBucketNotFound {
			logrus.WithError(delErr).WithFields(logrus.Fields{
				"tenant_id": tenantID,
				"bucket":    name,
			}).Warn("Failed to roll back bucket metadata after storage marker creation failed")
		}
		if bm.aclManager != nil {
			if delErr := bm.aclManager.DeleteBucketACL(ctx, tenantID, name); delErr != nil {
				logrus.WithError(delErr).WithFields(logrus.Fields{
					"tenant_id": tenantID,
					"bucket":    name,
				}).Warn("Failed to roll back bucket ACL after storage marker creation failed")
			}
		}
		return err
	}

	// Log audit event for bucket created
	user, _ := auth.GetUserFromContext(ctx)
	if user != nil {
		bm.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:     tenantID,
			UserID:       user.ID,
			Username:     user.Username,
			EventType:    audit.EventTypeBucketCreated,
			ResourceType: audit.ResourceTypeBucket,
			ResourceID:   name,
			ResourceName: name,
			Action:       audit.ActionCreate,
			Status:       audit.StatusSuccess,
			Details: map[string]interface{}{
				"region": bucket.Region,
			},
		})
	}

	return nil
}

// UpdateBucket updates an existing bucket's metadata
func (bm *badgerBucketManager) updateBucket(ctx context.Context, tenantID, name string, bucket *Bucket) error {
	// Validate
	if bucket.Name != name {
		return fmt.Errorf("bucket name mismatch")
	}
	if bucket.TenantID != tenantID {
		return fmt.Errorf("tenant ID mismatch")
	}

	// Update bucket metadata in the active metadata store. What a Bucket does
	// not hold, its Object Ownership and its notifications, is kept.
	metaBucket := toMetadataBucket(bucket)
	if current, err := bm.metadataStore.GetBucket(ctx, tenantID, name); err == nil {
		metaBucket.OwnershipControls = current.OwnershipControls
		metaBucket.Notification = current.Notification
	}
	if err := bm.metadataStore.UpdateBucket(ctx, metaBucket); err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	return nil
}

// DeleteBucket deletes a bucket
func (bm *badgerBucketManager) deleteBucket(ctx context.Context, tenantID, name string) error {
	// Atomically check for objects and delete the metadata entry in a single store call,
	// eliminating the TOCTOU gap between the old isBucketEmpty + DeleteBucket pair.
	if err := bm.metadataStore.DeleteBucketIfEmpty(ctx, tenantID, name); err != nil {
		switch err {
		case metadata.ErrBucketNotFound:
			return ErrBucketNotFound
		case metadata.ErrBucketNotEmpty:
			return ErrBucketNotEmpty
		default:
			return err
		}
	}

	bucketPath := bm.getTenantBucketPath(tenantID, name)
	if err := bm.storage.DeleteBucket(ctx, bucketPath); err != nil {
		if err != storage.ErrObjectNotFound {
			// The removal record stays: a sweep finishes the job later.
			return err
		}
	}
	bm.metadataStore.ClearBucketRemoval(ctx, bucketPath) //nolint:errcheck
	if bm.removedCb != nil {
		bm.removedCb(ctx, tenantID, name)
	}

	// Log audit event for bucket deleted
	user, _ := auth.GetUserFromContext(ctx)
	if user != nil {
		bm.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:     tenantID,
			UserID:       user.ID,
			Username:     user.Username,
			EventType:    audit.EventTypeBucketDeleted,
			ResourceType: audit.ResourceTypeBucket,
			ResourceID:   name,
			ResourceName: name,
			Action:       audit.ActionDelete,
			Status:       audit.StatusSuccess,
		})
	}

	return nil
}

// ForceDeleteBucket deletes a bucket and all its objects (admin only, for cleanup)
func (bm *badgerBucketManager) forceDeleteBucket(ctx context.Context, tenantID, name string) error {
	// Check if bucket exists
	bucketPath := bm.getTenantBucketPath(tenantID, name)
	_, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	logrus.WithFields(logrus.Fields{
		"tenant": tenantID,
		"bucket": name,
	}).Warn("Force deleting bucket and all its objects")

	deletedMetadataCount := bm.deleteAllObjectMetadataForBucket(ctx, bucketPath)

	objects, err := bm.storage.List(ctx, bucketPath)
	if err != nil {
		logrus.WithError(err).Error("Failed to list objects for force delete")
		return err
	}

	deletedCount := 0
	for _, obj := range objects {
		if obj.Ref.Key == "" {
			continue
		}

		if err := bm.metadataStore.DeleteObject(ctx, bucketPath, obj.Ref.Key); err != nil {
			if err != metadata.ErrObjectNotFound {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket": bucketPath,
					"key":    obj.Ref.Key,
				}).Warn("Failed to delete object metadata during force delete")
			}
		}

		if err := bm.storage.Delete(ctx, obj.Ref); err != nil {
			if err != storage.ErrObjectNotFound {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket":    obj.Ref.Bucket,
					"key":       obj.Ref.Key,
					"versionID": obj.Ref.VersionID,
				}).Warn("Failed to delete physical file during force delete")
			}
		}

		deletedCount++
	}

	logrus.WithFields(logrus.Fields{
		"tenant":               tenantID,
		"bucket":               name,
		"deletedCount":         deletedCount,
		"deletedMetadataCount": deletedMetadataCount,
	}).Info("Deleted all objects from bucket")

	// Now delete the bucket itself using the standard method (which will succeed since it's now empty)
	// Delete bucket metadata from the active metadata store.
	if err := bm.metadataStore.DeleteBucket(ctx, tenantID, name); err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	if err := bm.storage.DeleteBucket(ctx, bucketPath); err != nil {
		if err != storage.ErrObjectNotFound {
			logrus.WithError(err).Warn("Failed to remove bucket directory during force delete")
		}
	} else {
		bm.metadataStore.ClearBucketRemoval(ctx, bucketPath) //nolint:errcheck
	}
	if bm.removedCb != nil {
		bm.removedCb(ctx, tenantID, name)
	}

	// Log audit event for force deleted bucket
	user, _ := auth.GetUserFromContext(ctx)
	if user != nil {
		bm.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:     tenantID,
			UserID:       user.ID,
			Username:     user.Username,
			EventType:    "bucket_force_deleted",
			ResourceType: audit.ResourceTypeBucket,
			ResourceID:   name,
			ResourceName: name,
			Action:       audit.ActionDelete,
			Status:       audit.StatusSuccess,
			Details: map[string]interface{}{
				"deleted_objects": deletedCount,
				"force_delete":    true,
			},
		})
	}

	return nil
}

// ListBuckets lists all buckets for a tenant
func (bm *badgerBucketManager) ListBuckets(ctx context.Context, tenantID string) ([]Bucket, error) {
	// Get bucket metadata from the active metadata store.
	metaBuckets, err := bm.metadataStore.ListBuckets(ctx, tenantID)
	if err != nil {
		return nil, err
	}

	buckets := make([]Bucket, 0, len(metaBuckets))
	for _, mb := range metaBuckets {
		if mb.Moving() {
			continue
		}
		buckets = append(buckets, *fromMetadataBucket(mb))
	}

	return buckets, nil
}

// BucketExists checks if a bucket exists
func (bm *badgerBucketManager) BucketExists(ctx context.Context, tenantID, name string) (bool, error) {
	return bm.metadataStore.BucketExists(ctx, tenantID, name)
}

// GetBucketInfo retrieves bucket information
func (bm *badgerBucketManager) GetBucketInfo(ctx context.Context, tenantID, name string) (*Bucket, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	return fromMetadataBucket(metaBucket), nil
}

// GetBucketPolicy retrieves the bucket policy
func (bm *badgerBucketManager) GetBucketPolicy(ctx context.Context, tenantID, name string) (*Policy, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	if metaBucket.Policy == nil {
		return nil, ErrPolicyNotFound
	}

	return fromMetadataPolicy(metaBucket.Policy), nil
}

// SetBucketPolicy sets the bucket policy
func (bm *badgerBucketManager) setBucketPolicy(ctx context.Context, tenantID, name string, policy *Policy) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	// Update policy
	metaBucket.Policy = toMetadataPolicy(policy)

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteBucketPolicy deletes the bucket policy
func (bm *badgerBucketManager) deleteBucketPolicy(ctx context.Context, tenantID, name string) error {
	return bm.setBucketPolicy(ctx, tenantID, name, nil)
}

// GetVersioning retrieves the bucket versioning configuration
func (bm *badgerBucketManager) GetVersioning(ctx context.Context, tenantID, name string) (*VersioningConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	if metaBucket.Versioning == nil {
		return &VersioningConfig{Status: "Suspended"}, nil
	}

	return fromMetadataVersioning(metaBucket.Versioning), nil
}

// SetVersioning sets the bucket versioning configuration
func (bm *badgerBucketManager) setVersioning(ctx context.Context, tenantID, name string, config *VersioningConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	metaBucket.Versioning = toMetadataVersioning(config)

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetLifecycle retrieves the bucket lifecycle configuration
func (bm *badgerBucketManager) GetLifecycle(ctx context.Context, tenantID, name string) (*LifecycleConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	if metaBucket.Lifecycle == nil {
		return nil, ErrLifecycleNotFound
	}

	return fromMetadataLifecycle(metaBucket.Lifecycle), nil
}

// SetLifecycle sets the bucket lifecycle configuration
func (bm *badgerBucketManager) setLifecycle(ctx context.Context, tenantID, name string, config *LifecycleConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	metaBucket.Lifecycle = toMetadataLifecycle(config)

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteLifecycle deletes the bucket lifecycle configuration
func (bm *badgerBucketManager) deleteLifecycle(ctx context.Context, tenantID, name string) error {
	return bm.setLifecycle(ctx, tenantID, name, nil)
}

// GetCORS retrieves the bucket CORS configuration
func (bm *badgerBucketManager) GetCORS(ctx context.Context, tenantID, name string) (*CORSConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	if metaBucket.CORS == nil {
		return nil, ErrCORSNotFound
	}

	return fromMetadataCORS(metaBucket.CORS), nil
}

// SetCORS sets the bucket CORS configuration
func (bm *badgerBucketManager) setCORS(ctx context.Context, tenantID, name string, config *CORSConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	metaBucket.CORS = toMetadataCORS(config)

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteCORS deletes the bucket CORS configuration
func (bm *badgerBucketManager) deleteCORS(ctx context.Context, tenantID, name string) error {
	return bm.setCORS(ctx, tenantID, name, nil)
}

// GetWebsite retrieves the static website hosting configuration for a bucket.
func (bm *badgerBucketManager) GetWebsite(ctx context.Context, tenantID, name string) (*WebsiteConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	if metaBucket.Website == nil {
		return nil, ErrWebsiteNotFound
	}
	return fromMetadataWebsite(metaBucket.Website), nil
}

// SetWebsite stores static website hosting configuration for a bucket.
func (bm *badgerBucketManager) setWebsite(ctx context.Context, tenantID, name string, config *WebsiteConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Website = toMetadataWebsite(config)
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteWebsite removes the static website hosting configuration from a bucket.
func (bm *badgerBucketManager) deleteWebsite(ctx context.Context, tenantID, name string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Website = nil
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// SetQuota sets (or clears, when quota is nil) the per-bucket storage quota.
func (bm *badgerBucketManager) setQuota(ctx context.Context, tenantID, name string, quota *metadata.BucketQuota) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Quota = quota
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteQuota removes the per-bucket storage quota (equivalent to SetQuota nil).
func (bm *badgerBucketManager) deleteQuota(ctx context.Context, tenantID, name string) error {
	return bm.setQuota(ctx, tenantID, name, nil)
}

// GetPublicAccessBlock retrieves the public access block configuration for a bucket.
func (bm *badgerBucketManager) GetPublicAccessBlock(ctx context.Context, tenantID, name string) (*PublicAccessBlock, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	cfg := fromMetadataPublicAccessBlock(metaBucket.PublicAccessBlock)
	if cfg == nil {
		return nil, ErrPublicAccessBlockNotFound
	}
	return cfg, nil
}

// SetPublicAccessBlock stores the public access block configuration for a bucket.
func (bm *badgerBucketManager) setPublicAccessBlock(ctx context.Context, tenantID, name string, config *PublicAccessBlock) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.PublicAccessBlock = toMetadataPublicAccessBlock(config)
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeletePublicAccessBlock removes the public access block configuration from a bucket.
func (bm *badgerBucketManager) deletePublicAccessBlock(ctx context.Context, tenantID, name string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.PublicAccessBlock = nil
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetOwnershipControls retrieves the ownership controls configuration for a bucket.
func (bm *badgerBucketManager) GetOwnershipControls(ctx context.Context, tenantID, name string) (*OwnershipControlsConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	if metaBucket.OwnershipControls == "" {
		return nil, ErrOwnershipControlsNotFound
	}
	return &OwnershipControlsConfig{ObjectOwnership: metaBucket.OwnershipControls}, nil
}

// SetOwnershipControls stores the ownership controls configuration for a bucket.
func (bm *badgerBucketManager) setOwnershipControls(ctx context.Context, tenantID, name string, config *OwnershipControlsConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.OwnershipControls = config.ObjectOwnership
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteOwnershipControls removes the ownership controls configuration from a bucket.
func (bm *badgerBucketManager) deleteOwnershipControls(ctx context.Context, tenantID, name string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.OwnershipControls = ""
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetLogging retrieves the server access logging configuration for a bucket.
func (bm *badgerBucketManager) GetLogging(ctx context.Context, tenantID, name string) (*LoggingConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	cfg := fromMetadataLogging(metaBucket.Logging)
	if cfg == nil {
		return nil, ErrLoggingNotFound
	}
	return cfg, nil
}

// SetLogging stores the server access logging configuration for a bucket.
func (bm *badgerBucketManager) setLogging(ctx context.Context, tenantID, name string, config *LoggingConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Logging = toMetadataLogging(config)
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteLogging removes the server access logging configuration from a bucket.
func (bm *badgerBucketManager) deleteLogging(ctx context.Context, tenantID, name string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Logging = nil
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetEncryption retrieves the server-side encryption configuration for a bucket.
func (bm *badgerBucketManager) GetEncryption(ctx context.Context, tenantID, name string) (*EncryptionConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	cfg := fromMetadataEncryption(metaBucket.Encryption)
	if cfg == nil {
		return nil, ErrEncryptionNotFound
	}
	return cfg, nil
}

// SetEncryption stores server-side encryption configuration for a bucket.
func (bm *badgerBucketManager) setEncryption(ctx context.Context, tenantID, name string, config *EncryptionConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Encryption = toMetadataEncryption(config)
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// DeleteEncryption removes the server-side encryption configuration from a bucket.
func (bm *badgerBucketManager) deleteEncryption(ctx context.Context, tenantID, name string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Encryption = nil
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetNotification retrieves the bucket notification configuration.
func (bm *badgerBucketManager) GetNotification(ctx context.Context, tenantID, name string) (*NotificationConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}
	return fromMetadataNotification(metaBucket.Notification), nil
}

// DeleteNotification clears the bucket notification configuration.
func (bm *badgerBucketManager) deleteNotification(ctx context.Context, tenantID, name string) error {
	return bm.setNotification(ctx, tenantID, name, &NotificationConfig{})
}

// SetNotification stores the bucket notification configuration.
func (bm *badgerBucketManager) setNotification(ctx context.Context, tenantID, name string, config *NotificationConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}
	metaBucket.Notification = toMetadataNotification(config)
	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// SetBucketTags sets the bucket tags
func (bm *badgerBucketManager) setBucketTags(ctx context.Context, tenantID, name string, tags map[string]string) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	metaBucket.Tags = tags

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// GetObjectLockConfig retrieves the bucket object lock configuration
func (bm *badgerBucketManager) GetObjectLockConfig(ctx context.Context, tenantID, name string) (*ObjectLockConfig, error) {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return nil, ErrBucketNotFound
		}
		return nil, err
	}

	if metaBucket.ObjectLock == nil {
		return &ObjectLockConfig{ObjectLockEnabled: false}, nil
	}

	return fromMetadataObjectLock(metaBucket.ObjectLock), nil
}

// SetObjectLockConfig sets the bucket object lock configuration.
// AWS S3 requires versioning to be permanently Enabled on any bucket with Object Lock;
// enabling Object Lock automatically enables versioning (it can never be suspended after).
func (bm *badgerBucketManager) setObjectLockConfig(ctx context.Context, tenantID, name string, config *ObjectLockConfig) error {
	metaBucket, err := bm.metadataStore.GetBucket(ctx, tenantID, name)
	if err != nil {
		if err == metadata.ErrBucketNotFound {
			return ErrBucketNotFound
		}
		return err
	}

	metaBucket.ObjectLock = toMetadataObjectLock(config)

	// Object Lock requires versioning to always be Enabled.
	if config != nil && config.ObjectLockEnabled {
		metaBucket.Versioning = toMetadataVersioning(&VersioningConfig{Status: "Enabled"})
	}

	return bm.metadataStore.UpdateBucket(ctx, metaBucket)
}

// IncrementObjectCount increments the cached object count for a bucket
func (bm *badgerBucketManager) IncrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error {
	if err := bm.metadataStore.UpdateBucketMetrics(ctx, tenantID, name, 1, sizeBytes); err != nil {
		return err
	}
	if sizeBytes > 0 {
		bm.fireBucketQuotaAlert(tenantID, name)
	}
	return nil
}

// DecrementObjectCount decrements the cached object count for a bucket
func (bm *badgerBucketManager) DecrementObjectCount(ctx context.Context, tenantID, name string, sizeBytes int64) error {
	return bm.metadataStore.UpdateBucketMetrics(ctx, tenantID, name, -1, -sizeBytes)
}

// AdjustBucketSize adjusts TotalSize by sizeDelta without changing ObjectCount.
// Use for overwrites (same key) and additional versions where count is unchanged.
func (bm *badgerBucketManager) AdjustBucketSize(ctx context.Context, tenantID, name string, sizeDelta int64) error {
	if err := bm.metadataStore.UpdateBucketMetrics(ctx, tenantID, name, 0, sizeDelta); err != nil {
		return err
	}
	if sizeDelta > 0 {
		bm.fireBucketQuotaAlert(tenantID, name)
	}
	return nil
}

// RecalculateMetrics recalculates the object count and total size for a bucket
func (bm *badgerBucketManager) RecalculateMetrics(ctx context.Context, tenantID, name string) error {
	err := bm.metadataStore.RecalculateBucketStats(ctx, tenantID, name)
	if err == metadata.ErrBucketNotFound {
		return ErrBucketNotFound
	}
	return err
}

// IsReady checks if the bucket manager is ready
func (bm *badgerBucketManager) IsReady() bool {
	return bm.metadataStore.IsReady()
}

func (bm *badgerBucketManager) deleteAllObjectMetadataForBucket(ctx context.Context, bucketPath string) int {
	versions, err := bm.metadataStore.ListAllObjectVersions(ctx, bucketPath, "", 0)
	if err != nil {
		logrus.WithError(err).WithField("bucket", bucketPath).Warn("Failed to list object metadata during force delete")
		return 0
	}

	deleted := 0
	seenKeys := make(map[string]bool)
	for _, version := range versions {
		if version.Key == "" {
			continue
		}
		seenKeys[version.Key] = true
		if version.VersionID != "" {
			if err := bm.metadataStore.DeleteObjectVersion(ctx, bucketPath, version.Key, version.VersionID); err != nil {
				if err != metadata.ErrVersionNotFound {
					logrus.WithError(err).WithFields(logrus.Fields{
						"bucket":    bucketPath,
						"key":       version.Key,
						"versionID": version.VersionID,
					}).Warn("Failed to delete object version metadata during force delete")
				}
				continue
			}
			deleted++
		}
	}

	for key := range seenKeys {
		if err := bm.metadataStore.DeleteObject(ctx, bucketPath, key); err != nil {
			if err != metadata.ErrObjectNotFound {
				logrus.WithError(err).WithFields(logrus.Fields{
					"bucket": bucketPath,
					"key":    key,
				}).Warn("Failed to delete object metadata during force delete")
			}
			continue
		}
		deleted++
	}

	return deleted
}

// getTenantBucketPath returns the storage path for a tenant's bucket
func (bm *badgerBucketManager) getTenantBucketPath(tenantID, bucketName string) string {
	if tenantID == "" {
		return bucketName
	}
	return fmt.Sprintf("%s/%s", tenantID, bucketName)
}

// GetBucketACL retrieves the bucket ACL
func (bm *badgerBucketManager) GetBucketACL(ctx context.Context, tenantID, name string) (interface{}, error) {
	// Check if bucket exists
	exists, err := bm.BucketExists(ctx, tenantID, name)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrBucketNotFound
	}

	// Check if ACL manager is available
	if bm.aclManager == nil {
		return nil, fmt.Errorf("ACL manager not initialized")
	}

	// Get ACL from ACL manager
	return bm.aclManager.GetBucketACL(ctx, tenantID, name)
}

// SetBucketACL sets the bucket ACL
func (bm *badgerBucketManager) setBucketACL(ctx context.Context, tenantID, name string, aclInterface interface{}) error {
	// Check if bucket exists
	exists, err := bm.BucketExists(ctx, tenantID, name)
	if err != nil {
		return err
	}
	if !exists {
		return ErrBucketNotFound
	}

	// Check if ACL manager is available
	if bm.aclManager == nil {
		return fmt.Errorf("ACL manager not initialized")
	}

	// Type assertion to convert interface{} to *acl.ACL
	aclData, ok := aclInterface.(*acl.ACL)
	if !ok {
		return fmt.Errorf("invalid ACL type")
	}

	// Set ACL using ACL manager
	return bm.aclManager.SetBucketACL(ctx, tenantID, name, aclData)
}

// GetACLManager returns the ACL manager
func (bm *badgerBucketManager) GetACLManager() interface{} {
	return bm.aclManager
}
