package object

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// placeEntry gives the entry of key the locations named, as a change of its
// placement does.
func placeEntry(t *testing.T, store metadata.Store, bucket, key string, locations ...string) {
	t.Helper()
	ctx := context.Background()
	entry, err := store.GetObject(ctx, bucket, key)
	require.NoError(t, err)
	entry.Locations = locations
	require.NoError(t, store.PutObject(ctx, entry))
}

// A node refuses a read of an object encrypted with a customer key the request
// does not give, even when other nodes hold its data: the read is not sent to
// them. With the key, it is.
func TestAReadWithTheWrongCustomerKeyIsRefusedBeforeLookingElsewhere(t *testing.T) {
	ctx := context.Background()
	om := customerKeyManager(t)
	om.SetLocalNode(func() string { return "here" })
	putWithCustomerKey(t, om, "ssec", "doc", []byte("held elsewhere"), customerKeyA)
	placeEntry(t, om.metadataStore, "ssec", "doc", "other")

	_, _, err := om.GetObject(WithReadKey(ctx, customerKeyB), "ssec", "doc")
	assert.ErrorIs(t, err, ErrCustomerKeyMismatch)
	_, _, err = om.GetObject(WithReadKey(ctx, customerKeyA), "ssec", "doc")
	var elsewhere *DataElsewhereError
	assert.ErrorAs(t, err, &elsewhere)
}

// A read of an encrypted object whose entry is lost gives it as its sidecar
// keeps it: with the size and the ETag of its content, and its Last-Modified
// in whole seconds.
func TestAReadWithoutTheEntryGivesTheObjectItsSidecarKeeps(t *testing.T) {
	om, store, cleanup := setupTestManagerWithStore(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "b", OwnerID: "u"}))
	written, err := om.PutObject(ctx, "b", "k", strings.NewReader("kept by its sidecar"), http.Header{})
	require.NoError(t, err)
	sidecar, err := om.storage.GetMetadata(ctx, om.objectRef("b", "k"))
	require.NoError(t, err)
	require.Equal(t, "true", sidecar["encrypted"])
	require.NoError(t, store.DeleteObject(ctx, "b", "k"))

	read, body, err := om.GetObject(ctx, "b", "k")
	require.NoError(t, err)
	body.Close()
	assert.Equal(t, written.Size, read.Size)
	assert.Equal(t, written.ETag, read.ETag)
	assert.Zero(t, read.LastModified.Nanosecond())
}

// A read says an object is encrypted by the server, as the response's header
// does, when its file is: an object written before its entry kept that too is
// no exception. An object in plaintext is not, nor one encrypted with a
// customer key.
func TestAReadSaysTheServerEncryptedTheObject(t *testing.T) {
	ctx := context.Background()
	om := customerKeyManager(t)
	_, err := om.PutObject(ctx, "ssec", "server", strings.NewReader("encrypted by the server"), http.Header{})
	require.NoError(t, err)
	entry, err := om.metadataStore.GetObject(ctx, "ssec", "server")
	require.NoError(t, err)
	entry.SSEAlgorithm = ""
	require.NoError(t, om.metadataStore.PutObject(ctx, entry))
	putPlaintextObject(t, om, om.metadataStore, "ssec", "plain", []byte("never encrypted"))
	putWithCustomerKey(t, om, "ssec", "customer", []byte("the customer's"), customerKeyA)

	for key, want := range map[string]string{"server": "AES256", "plain": "", "customer": ""} {
		obj, body, err := om.GetObject(WithReadKey(ctx, customerKeyA), "ssec", key)
		require.NoError(t, err, key)
		body.Close()
		assert.Equal(t, want, obj.SSEAlgorithm, key)
	}
}
