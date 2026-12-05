package inventory

import (
	"encoding/csv"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A report shows the fields asked for, in their order, and no field it does
// not know. The JSON of an object leaves out a version, replication status or
// ACL it has none of; the CSV leaves the cell empty.
func TestAReportShowsTheFieldsAskedFor(t *testing.T) {
	g := &ReportGenerator{}
	fields := []string{FieldSize, FieldObjectKey, "Unknown", FieldBucketName, FieldVersionID, FieldIsLatest,
		FieldLastModified, FieldETag, FieldStorageClass, FieldIsMultipartUploaded, FieldEncryptionStatus,
		FieldReplicationStatus, FieldObjectACL}
	full := &ObjectInventoryItem{Bucket: "b", Key: "k", VersionID: "v1", IsLatest: true, Size: 42,
		LastModified: "2026-12-05T10:00:00Z", ETag: `"e"`, StorageClass: "STANDARD", IsMultipartUploaded: true,
		EncryptionStatus: "SSE-S3", ReplicationStatus: "COMPLETED", ObjectACL: "private"}
	bare := &ObjectInventoryItem{Bucket: "b", Key: "k2", Size: 0, EncryptionStatus: "NONE"}

	out, err := g.generateCSV([]*ObjectInventoryItem{full, bare}, fields)
	require.NoError(t, err)
	rows, err := csv.NewReader(strings.NewReader(string(out))).ReadAll()
	require.NoError(t, err)
	assert.Equal(t, [][]string{
		{"Size", "Key", "Bucket", "VersionId", "IsLatest", "LastModifiedDate", "ETag", "StorageClass",
			"IsMultipartUploaded", "EncryptionStatus", "ReplicationStatus", "ObjectACL"},
		{"42", "k", "b", "v1", "true", "2026-12-05T10:00:00Z", `"e"`, "STANDARD", "true", "SSE-S3", "COMPLETED", "private"},
		{"0", "k2", "b", "", "false", "", "", "", "false", "NONE", "", ""},
	}, rows)

	out, err = g.generateJSON([]*ObjectInventoryItem{full, bare}, fields)
	require.NoError(t, err)
	var items []map[string]interface{}
	require.NoError(t, json.Unmarshal(out, &items))
	assert.Equal(t, []map[string]interface{}{
		{"size": 42.0, "key": "k", "bucket": "b", "version_id": "v1", "is_latest": true,
			"last_modified": "2026-12-05T10:00:00Z", "etag": `"e"`, "storage_class": "STANDARD",
			"is_multipart_uploaded": true, "encryption_status": "SSE-S3", "replication_status": "COMPLETED", "object_acl": "private"},
		{"size": 0.0, "key": "k2", "bucket": "b", "is_latest": false, "last_modified": "", "etag": "",
			"storage_class": "", "is_multipart_uploaded": false, "encryption_status": "NONE"},
	}, items)
}
