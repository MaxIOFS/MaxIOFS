package inventory

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/sirupsen/logrus"
)

// ObjectWriter stores an object as a client's PUT does: encrypted, counted
// against the quotas and, in a cluster, sent to the other nodes.
type ObjectWriter interface {
	PutObject(ctx context.Context, bucket, key string, data io.Reader, headers http.Header) (*object.Object, error)
}

// inventoryPageSize is how many objects a report lists at a time.
const inventoryPageSize = 1000

// ReportGenerator generates inventory reports
type ReportGenerator struct {
	bucketManager bucket.Manager
	metadataStore metadata.Store
	objects       ObjectWriter
	log           *logrus.Entry
}

// NewReportGenerator creates a new report generator
func NewReportGenerator(
	bucketManager bucket.Manager,
	metadataStore metadata.Store,
	objects ObjectWriter,
) *ReportGenerator {
	return &ReportGenerator{
		bucketManager: bucketManager,
		metadataStore: metadataStore,
		objects:       objects,
		log:           logrus.WithField("component", "inventory_generator"),
	}
}

func inventoryBucketPath(tenantID, bucketName string) string {
	if tenantID != "" {
		return tenantID + "/" + bucketName
	}
	return bucketName
}

// GenerateReport generates an inventory report for a bucket
func (g *ReportGenerator) GenerateReport(ctx context.Context, config *InventoryConfig) (*InventoryReport, error) {
	g.log.WithFields(logrus.Fields{
		"bucket": config.BucketName,
		"format": config.Format,
	}).Info("Starting inventory report generation")

	startTime := time.Now().Unix()

	// Get all objects from the bucket
	items, totalSize, err := g.collectInventoryItems(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("failed to collect inventory items: %w", err)
	}

	// Generate report content based on format
	var reportContent []byte
	switch config.Format {
	case "csv":
		reportContent, err = g.generateCSV(items, config.IncludedFields)
	case "json":
		reportContent, err = g.generateJSON(items, config.IncludedFields)
	default:
		return nil, fmt.Errorf("unsupported format: %s", config.Format)
	}

	if err != nil {
		return nil, fmt.Errorf("failed to generate report content: %w", err)
	}

	// Generate report path
	reportPath := g.generateReportPath(config)

	// Upload report to destination bucket
	if err := g.uploadReport(ctx, config, reportPath, reportContent); err != nil {
		return nil, fmt.Errorf("failed to upload report: %w", err)
	}

	completedTime := time.Now().Unix()

	report := &InventoryReport{
		ConfigID:    config.ID,
		BucketName:  config.BucketName,
		ReportPath:  reportPath,
		ObjectCount: int64(len(items)),
		TotalSize:   totalSize,
		Status:      "completed",
		StartedAt:   &startTime,
		CompletedAt: &completedTime,
	}

	g.log.WithFields(logrus.Fields{
		"bucket":       config.BucketName,
		"object_count": len(items),
		"total_size":   totalSize,
		"report_path":  reportPath,
	}).Info("Inventory report generation completed")

	return report, nil
}

// collectInventoryItems collects all objects from the bucket
func (g *ReportGenerator) collectInventoryItems(ctx context.Context, config *InventoryConfig) ([]*ObjectInventoryItem, int64, error) {
	sourceBucketPath := inventoryBucketPath(config.TenantID, config.BucketName)

	var items []*ObjectInventoryItem
	var totalSize int64

	// List every object in the bucket, a page at a time
	marker := ""
	for {
		objects, next, err := g.metadataStore.ListObjects(ctx, sourceBucketPath, "", marker, inventoryPageSize)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to list objects: %w", err)
		}
		for _, obj := range objects {
			if obj.Size == 0 && obj.ETag == "" {
				continue // a delete marker
			}
			item := &ObjectInventoryItem{
				Bucket:              config.BucketName,
				Key:                 obj.Key,
				VersionID:           obj.VersionID,
				IsLatest:            true, // the listing gives the current objects
				Size:                obj.Size,
				LastModified:        obj.LastModified.UTC().Format(time.RFC3339),
				ETag:                obj.ETag,
				StorageClass:        obj.StorageClass,
				IsMultipartUploaded: metadata.IsMultipartETag(obj.ETag),
				EncryptionStatus:    g.getEncryptionStatus(obj),
			}

			items = append(items, item)
			totalSize += obj.Size
		}
		if next == "" || len(objects) == 0 {
			break
		}
		marker = next
	}

	return items, totalSize, nil
}

// getEncryptionStatus determines encryption status from metadata
func (g *ReportGenerator) getEncryptionStatus(obj *metadata.ObjectMetadata) string {
	switch {
	case obj.CustomerDEK != "":
		return "SSE-C"
	case obj.SSEAlgorithm != "":
		return "SSE-S3"
	}
	if obj.Metadata != nil {
		if encryption, ok := obj.Metadata["x-amz-server-side-encryption"]; ok && encryption != "" {
			return "SSE-S3"
		}
	}
	return "NONE"
}

// generateCSV generates a CSV report
func (g *ReportGenerator) generateCSV(items []*ObjectInventoryItem, includedFields []string) ([]byte, error) {
	var buf bytes.Buffer
	writer := csv.NewWriter(&buf)

	// Write header
	header := g.getCSVHeader(includedFields)
	if err := writer.Write(header); err != nil {
		return nil, err
	}

	// Write data rows
	for _, item := range items {
		row := g.getCSVRow(item, includedFields)
		if err := writer.Write(row); err != nil {
			return nil, err
		}
	}

	writer.Flush()
	if err := writer.Error(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// reportField is how a report shows one field: its CSV column, its JSON name
// and its value. The JSON of an object leaves out an optional field it has
// none of.
type reportField struct {
	column, name string
	value        func(*ObjectInventoryItem) interface{}
	optional     bool
}

var reportFields = map[string]reportField{
	FieldBucketName:          {"Bucket", "bucket", func(i *ObjectInventoryItem) interface{} { return i.Bucket }, false},
	FieldObjectKey:           {"Key", "key", func(i *ObjectInventoryItem) interface{} { return i.Key }, false},
	FieldVersionID:           {"VersionId", "version_id", func(i *ObjectInventoryItem) interface{} { return i.VersionID }, true},
	FieldIsLatest:            {"IsLatest", "is_latest", func(i *ObjectInventoryItem) interface{} { return i.IsLatest }, false},
	FieldSize:                {"Size", "size", func(i *ObjectInventoryItem) interface{} { return i.Size }, false},
	FieldLastModified:        {"LastModifiedDate", "last_modified", func(i *ObjectInventoryItem) interface{} { return i.LastModified }, false},
	FieldETag:                {"ETag", "etag", func(i *ObjectInventoryItem) interface{} { return i.ETag }, false},
	FieldStorageClass:        {"StorageClass", "storage_class", func(i *ObjectInventoryItem) interface{} { return i.StorageClass }, false},
	FieldIsMultipartUploaded: {"IsMultipartUploaded", "is_multipart_uploaded", func(i *ObjectInventoryItem) interface{} { return i.IsMultipartUploaded }, false},
	FieldEncryptionStatus:    {"EncryptionStatus", "encryption_status", func(i *ObjectInventoryItem) interface{} { return i.EncryptionStatus }, false},
	FieldReplicationStatus:   {"ReplicationStatus", "replication_status", func(i *ObjectInventoryItem) interface{} { return i.ReplicationStatus }, true},
	FieldObjectACL:           {"ObjectACL", "object_acl", func(i *ObjectInventoryItem) interface{} { return i.ObjectACL }, true},
}

// knownFields is the fields of includedFields a report shows, in order.
func knownFields(includedFields []string) []reportField {
	fields := make([]reportField, 0, len(includedFields))
	for _, name := range includedFields {
		if f, ok := reportFields[name]; ok {
			fields = append(fields, f)
		}
	}
	return fields
}

// generateJSON generates a JSON report
func (g *ReportGenerator) generateJSON(items []*ObjectInventoryItem, includedFields []string) ([]byte, error) {
	fields := knownFields(includedFields)
	shown := make([]map[string]interface{}, len(items))
	for i, item := range items {
		shown[i] = make(map[string]interface{}, len(fields))
		for _, f := range fields {
			if v := f.value(item); !f.optional || v != "" {
				shown[i][f.name] = v
			}
		}
	}
	return json.MarshalIndent(shown, "", "  ")
}

// getCSVHeader returns CSV header based on included fields
func (g *ReportGenerator) getCSVHeader(includedFields []string) []string {
	var header []string
	for _, f := range knownFields(includedFields) {
		header = append(header, f.column)
	}
	return header
}

// getCSVRow returns CSV row based on included fields
func (g *ReportGenerator) getCSVRow(item *ObjectInventoryItem, includedFields []string) []string {
	var row []string
	for _, f := range knownFields(includedFields) {
		row = append(row, fmt.Sprint(f.value(item)))
	}
	return row
}

// generateReportPath generates a unique path for the report
func (g *ReportGenerator) generateReportPath(config *InventoryConfig) string {
	timestamp := time.Now().UTC().Format("20060102-150405")
	filename := fmt.Sprintf("inventory-%s.%s", timestamp, config.Format)

	if config.DestinationPrefix != "" {
		return strings.TrimSuffix(config.DestinationPrefix, "/") + "/" + filename
	}

	return filename
}

// uploadReport uploads the report to the destination bucket
func (g *ReportGenerator) uploadReport(ctx context.Context, config *InventoryConfig, reportPath string, content []byte) error {
	// Check if destination bucket exists
	_, err := g.bucketManager.GetBucketInfo(ctx, config.TenantID, config.DestinationBucket)
	if err != nil {
		return fmt.Errorf("destination bucket not found: %w", err)
	}

	headers := http.Header{}
	headers.Set("Content-Type", g.getContentType(config.Format))
	headers.Set("X-Amz-Meta-Generated-By", "maxiofs-inventory")
	headers.Set("X-Amz-Meta-Source-Bucket", config.BucketName)

	destinationBucketPath := inventoryBucketPath(config.TenantID, config.DestinationBucket)
	if _, err := g.objects.PutObject(ctx, destinationBucketPath, reportPath, bytes.NewReader(content), headers); err != nil {
		return fmt.Errorf("failed to store the report: %w", err)
	}
	return nil
}

// getContentType returns the content type for the report format
func (g *ReportGenerator) getContentType(format string) string {
	switch format {
	case "csv":
		return "text/csv"
	case "json":
		return "application/json"
	default:
		return "application/octet-stream"
	}
}
