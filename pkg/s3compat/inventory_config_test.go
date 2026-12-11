package s3compat

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/inventory"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An inventory configuration S3 cannot run is refused: no destination, the
// source as its destination, a destination the caller may not write to, an
// unknown frequency, format or field, a document that is not XML. One without
// an id, or on a server without inventory, is refused before it is read.
func TestS3InventoryConfigurationRefusals(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	for _, name := range []string{"inv-src", "inv-dst"} {
		require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, name, env.userID))
	}
	direct := func(id string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/inv-src?inventory&id="+id, strings.NewReader("<InventoryConfiguration/>"))
		req = mux.SetURLVars(req, map[string]string{"bucket": "inv-src"})
		rec := httptest.NewRecorder()
		env.handler.PutBucketInventoryConfiguration(rec, req)
		return rec.Code
	}
	assert.Equal(t, http.StatusNotImplemented, direct("daily"), "a server without inventory")
	inventories := &storedInventories{}
	env.handler.SetInventoryManager(inventories)
	assert.Equal(t, http.StatusBadRequest, direct(""), "no id")

	config := func(destination, frequency, format, field string) string {
		return `<InventoryConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Id>daily</Id><IsEnabled>true</IsEnabled>` +
			`<Destination><S3BucketDestination><Bucket>` + destination + `</Bucket><Format>` + format + `</Format></S3BucketDestination></Destination>` +
			`<Schedule><Frequency>` + frequency + `</Frequency></Schedule><IncludedObjectVersions>Current</IncludedObjectVersions>` +
			`<OptionalFields><Field>` + field + `</Field></OptionalFields></InventoryConfiguration>`
	}
	for name, body := range map[string]string{
		"not XML":                       "not xml",
		"no destination":                config("", "Daily", "CSV", "Size"),
		"the source as its destination": config("arn:aws:s3:::inv-src", "Daily", "CSV", "Size"),
		"a destination not there":       config("arn:aws:s3:::nowhere", "Daily", "CSV", "Size"),
		"an unknown frequency":          config("arn:aws:s3:::inv-dst", "Hourly", "CSV", "Size"),
		"an unknown format":             config("arn:aws:s3:::inv-dst", "Daily", "ORC", "Size"),
		"an unknown field":              config("arn:aws:s3:::inv-dst", "Daily", "CSV", "Colour"),
	} {
		code, out := s3Call(t, env, "PUT", "/inv-src?inventory&id=daily", body)
		assert.Equal(t, http.StatusBadRequest, code, "%s: %s", name, out)
	}
	assert.Empty(t, inventories.configs, "nothing refused was kept")

	code, out := s3Call(t, env, "PUT", "/inv-src?inventory&id=daily", config("arn:aws:s3:::inv-dst", "Weekly", "JSON", "Size"))
	require.Equal(t, http.StatusOK, code, out)
	require.Len(t, inventories.configs, 1)
	for _, cfg := range inventories.configs {
		assert.Equal(t, "weekly", cfg.Frequency)
		assert.Equal(t, "json", cfg.Format)
		assert.Equal(t, "inv-dst", cfg.DestinationBucket)
	}
}

// A bucket's inventory set or deleted by the S3 API is audited; a second one
// is refused.
func TestABucketsInventoryIsAudited(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	for _, name := range []string{"inv-src", "inv-dst"} {
		require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, name, env.userID))
	}
	logger, _ := logtest.NewNullLogger()
	store, err := audit.NewSQLiteStore(filepath.Join(t.TempDir(), "audit.db"), logger)
	require.NoError(t, err)
	log := audit.NewManager(store, logger)
	defer log.Close()
	env.bucketManager.(interface{ SetAuditManager(*audit.Manager) }).SetAuditManager(log)
	stored := &storedInventories{}
	env.handler.SetInventoryManager(stored)

	const config = `<InventoryConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Id>daily</Id><IsEnabled>true</IsEnabled>` +
		`<Destination><S3BucketDestination><Bucket>arn:aws:s3:::inv-dst</Bucket><Format>CSV</Format></S3BucketDestination></Destination>` +
		`<Schedule><Frequency>Daily</Frequency></Schedule><IncludedObjectVersions>Current</IncludedObjectVersions></InventoryConfiguration>`
	code, out := s3Call(t, env, "PUT", "/inv-src?inventory&id=daily", config)
	require.Equal(t, http.StatusOK, code, out)
	code, out = s3Call(t, env, "DELETE", "/inv-src?inventory&id=daily", "")
	require.Equal(t, http.StatusNoContent, code, out)
	stored.refusal = inventory.ErrTooManyConfigs
	code, out = s3Call(t, env, "PUT", "/inv-src?inventory&id=weekly", config)
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Contains(t, out, "TooManyConfigurations")

	log.Flush()
	logs, _, err := log.GetLogs(ctx, &audit.AuditLogFilters{EventType: audit.EventTypeBucketInventoryChanged, PageSize: 10})
	require.NoError(t, err)
	var got []string
	for _, e := range logs {
		got = append(got, e.Action+" "+e.ResourceName+" "+e.UserID)
	}
	assert.ElementsMatch(t, []string{"update inv-src " + env.userID, "delete inv-src " + env.userID}, got)
}
