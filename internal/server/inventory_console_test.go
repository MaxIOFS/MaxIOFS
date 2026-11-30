package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/inventory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An inventory is scheduled at a time of day, HH:MM; another is refused as the
// request's fault.
func TestAnInventoryIsScheduledAtATimeOfDay(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	admin := storedUser(t, s, "admin")
	for _, name := range []string{"source", "reports"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "", name, ""))
	}
	put := func(schedule string) *httptest.ResponseRecorder {
		body := `{"enabled":true,"frequency":"daily","format":"csv","destination_bucket":"reports","schedule_time":"` + schedule + `"}`
		req := mux.SetURLVars(consoleRequestWith(admin, body, "s3:*"), map[string]string{"bucket": "source"})
		rec := httptest.NewRecorder()
		s.handlePutBucketInventory(rec, req)
		return rec
	}
	for _, schedule := range []string{"25:99", "noon", "7"} {
		assert.Equal(t, http.StatusBadRequest, put(schedule).Code, schedule)
	}
	rec := put("06:15")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "06:15")
}

// An inventory the console asks for is refused when it cannot be run: an
// unknown frequency, format or field, no destination, the source as its own
// destination, a destination that does not exist or where the caller may not
// write. A disabled one needs no destination; set again, it is the same
// inventory, changed.
func TestAnInventoryIsRefusedWhenItCannotRun(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	require.NoError(t, s.authManager.CreateTenant(ctx, &auth.Tenant{ID: "acme", Name: "acme", Status: "active"}))
	for _, name := range []string{"source", "reports"} {
		require.NoError(t, s.bucketManager.CreateBucket(ctx, "acme", name, ""))
	}
	member := consoleUserOf(t, s, "member", "acme", auth.RoleUser)
	put := func(bucketName string, body map[string]any, actions ...string) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := mux.SetURLVars(consoleRequestWith(member, string(raw), actions...), map[string]string{"bucket": bucketName})
		rec := httptest.NewRecorder()
		s.handlePutBucketInventory(rec, req)
		return rec
	}
	valid := map[string]any{"enabled": true, "frequency": "daily", "format": "csv", "destination_bucket": "reports",
		"destination_prefix": "inv/", "schedule_time": "02:00"}
	with := func(k string, v any) map[string]any {
		body := maps.Clone(valid)
		if v == nil {
			delete(body, k)
		} else {
			body[k] = v
		}
		return body
	}

	for name, body := range map[string]map[string]any{
		"an unknown frequency":            with("frequency", "hourly"),
		"an unknown format":               with("format", "xml"),
		"an unknown field":                with("included_fields", []string{"object_key", "colour"}),
		"no destination":                  with("destination_bucket", nil),
		"the source as its destination":   with("destination_bucket", "source"),
		"a destination that is not there": with("destination_bucket", "nowhere"),
	} {
		assert.Equal(t, http.StatusBadRequest, put("source", body, "s3:*").Code, name)
	}
	assert.Equal(t, http.StatusForbidden, put("source", valid, "s3:PutBucketInventory").Code,
		"a destination the caller may not write to")
	assert.Equal(t, http.StatusNotFound, put("nowhere", valid, "s3:*").Code, "a source that is not there")
	_, err := s.inventoryManager.GetConfig(ctx, "source", "acme")
	assert.Error(t, err, "nothing refused was kept")

	disabled := with("destination_bucket", nil)
	disabled["enabled"] = false
	rec := put("source", disabled, "s3:*")
	require.Equal(t, http.StatusOK, rec.Code, "a disabled inventory needs no destination: %s", rec.Body.String())
	made := consoleData[inventory.InventoryConfig](t, rec, http.StatusOK)
	assert.Equal(t, inventory.DefaultIncludedFields(), made.IncludedFields, "the default fields")

	weekly := with("frequency", "weekly")
	rec = put("source", weekly, "s3:*")
	changed := consoleData[inventory.InventoryConfig](t, rec, http.StatusOK)
	assert.Equal(t, made.ID, changed.ID, "the same inventory")
	stored, err := s.inventoryManager.GetConfig(ctx, "source", "acme")
	require.NoError(t, err)
	assert.Equal(t, "weekly", stored.Frequency)
	assert.True(t, stored.Enabled)
	assert.Equal(t, "reports", stored.DestinationBucket)
	assert.Equal(t, "inv/", stored.DestinationPrefix)
}
