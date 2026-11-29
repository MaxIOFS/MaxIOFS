package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A metadata change a peer sends is applied to the object it names, to the
// version it names or else to the latest. One that cannot be read is an
// error; one this node does not know is let pass.
func TestAPeersMetadataChangeIsApplied(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	userUpdateFixture(t, s)
	lockedBucket(t, s, "acme", "held")
	put := func(content string) string {
		written, err := s.objectManager.PutObject(ctx, "acme/held", "doc", bytes.NewReader([]byte(content)), http.Header{})
		require.NoError(t, err)
		return written.VersionID
	}
	old, latest := put("old"), put("latest")
	apply := func(op, version string, data any) error {
		raw, err := json.Marshal(data)
		require.NoError(t, err)
		return s.applyHAMetadataOp(ctx, "acme/held", cluster.HAMetadataOp{Op: op, Key: "doc", VersionID: version, Data: raw})
	}
	tagsOf := func(version string) []object.Tag {
		obj, _, err := s.objectManager.GetObject(ctx, "acme/held", "doc", version)
		require.NoError(t, err)
		if obj.Tags == nil {
			return nil
		}
		return obj.Tags.Tags
	}

	require.NoError(t, apply("set-tagging", old, object.TagSet{Tags: []object.Tag{{Key: "k", Value: "old"}}}))
	require.NoError(t, apply("set-tagging", "", object.TagSet{Tags: []object.Tag{{Key: "k", Value: "latest"}}}))
	assert.Equal(t, "old", tagsOf(old)[0].Value)
	assert.Equal(t, "latest", tagsOf(latest)[0].Value, "no version is the latest")
	require.NoError(t, apply("delete-tagging", old, nil))
	assert.Empty(t, tagsOf(old))
	assert.NotEmpty(t, tagsOf(latest))
	require.NoError(t, apply("delete-tagging", "", nil))
	assert.Empty(t, tagsOf(latest))

	require.NoError(t, apply("update-metadata", "", map[string]string{"owner": "ops"}))
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	require.NoError(t, apply("set-retention", old, object.RetentionConfig{Mode: "GOVERNANCE", RetainUntilDate: until}))
	retention, err := s.objectManager.GetObjectRetention(ctx, "acme/held", "doc", old)
	require.NoError(t, err)
	assert.Equal(t, "GOVERNANCE", retention.Mode)
	require.NoError(t, apply("set-legal-hold", "", object.LegalHoldConfig{Status: "ON"}))
	hold, err := s.objectManager.GetObjectLegalHold(ctx, "acme/held", "doc")
	require.NoError(t, err)
	assert.Equal(t, "ON", hold.Status)
	hold, err = s.objectManager.GetObjectLegalHold(ctx, "acme/held", "doc", old)
	require.NoError(t, err)
	assert.NotEqual(t, "ON", hold.Status, "the latest only")
	require.NoError(t, apply("set-acl", old, object.ACL{}))
	require.NoError(t, apply("set-restore-status", "", map[string]any{"status": "ongoing"}))

	for _, op := range []string{"update-metadata", "set-tagging", "set-acl", "set-retention", "set-legal-hold", "set-restore-status", "set-locations"} {
		err := s.applyHAMetadataOp(ctx, "acme/held", cluster.HAMetadataOp{Op: op, Key: "doc", Data: json.RawMessage(`not json`)})
		assert.Error(t, err, op)
	}
	assert.NoError(t, apply("a-change-to-come", "", nil), "an operation of a newer node")
	assert.Error(t, apply("set-tagging", "no-such-version", object.TagSet{}))
}
