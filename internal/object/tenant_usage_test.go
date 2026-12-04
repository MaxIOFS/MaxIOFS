package object

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tenantUsage keeps the bytes each tenant stores, as the auth manager does.
type tenantUsage struct {
	mu    sync.Mutex
	bytes map[string]int64
}

func newTenantUsage() *tenantUsage { return &tenantUsage{bytes: map[string]int64{}} }

func (u *tenantUsage) IncrementTenantStorage(_ context.Context, tenant string, n int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bytes[tenant] += n
	return nil
}

func (u *tenantUsage) DecrementTenantStorage(_ context.Context, tenant string, n int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.bytes[tenant] -= n
	return nil
}

func (u *tenantUsage) CheckTenantStorageQuota(context.Context, string, int64) error { return nil }

// assertTenantAgrees checks a tenant's only bucket against a full recount:
// the bucket's counters, and the bytes the tenant is said to store.
func assertTenantAgrees(t *testing.T, store metadata.Store, usage *tenantUsage, tenant, name string) {
	t.Helper()
	ctx := context.Background()
	incremental, err := store.GetBucket(ctx, tenant, name)
	require.NoError(t, err)
	require.NoError(t, store.RecalculateBucketStats(ctx, tenant, name))
	recounted, err := store.GetBucket(ctx, tenant, name)
	require.NoError(t, err)
	assert.Equal(t, recounted.ObjectCount, incremental.ObjectCount, "objects")
	assert.Equal(t, recounted.TotalSize, incremental.TotalSize, "bucket bytes")
	usage.mu.Lock()
	defer usage.mu.Unlock()
	assert.Equal(t, recounted.TotalSize, usage.bytes[tenant], "tenant bytes")
}

// Deleting a version gives its bytes back to the tenant of its bucket; a
// bucket of no tenant gives them to none.
func TestDeletingAVersionGivesItsBytesBackToTheTenant(t *testing.T) {
	ctx := context.Background()
	om, store := setupAccountingManager(t)
	usage := newTenantUsage()
	om.SetAuthManager(usage)
	versioned := &metadata.VersioningMetadata{Status: "Enabled"}
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "b", TenantID: "t1", OwnerID: "u", Versioning: versioned}))
	require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "g", OwnerID: "u", Versioning: versioned}))

	for _, path := range []string{"t1/b", "g"} {
		first, err := om.PutObject(ctx, path, "k", strings.NewReader(strings.Repeat("1", 10)), http.Header{})
		require.NoError(t, err)
		_, err = om.PutObject(ctx, path, "k", strings.NewReader(strings.Repeat("2", 20)), http.Header{})
		require.NoError(t, err)
		require.NoError(t, om.DeleteObjectVersion(ctx, path, "k", first.VersionID))
	}

	assertTenantAgrees(t, store, usage, "t1", "b")
	usage.mu.Lock()
	defer usage.mu.Unlock()
	_, touched := usage.bytes[""]
	assert.False(t, touched, "a bucket of no tenant counts no tenant's bytes")
}

// A raw copy from another node is counted as the write it copies: one that
// replaces the object of its key adds what it is bigger by, or gives back what
// it is smaller by, to the bucket and to its tenant.
func TestARawCopyIsCountedAsTheWriteItCopies(t *testing.T) {
	ctx := context.Background()
	nodeA, metaA, nodeB, metaB := clusterPair(t)
	nodeB.SetBucketManager(bucket.NewManager(nodeB.storage, metaB))
	usage := newTenantUsage()
	nodeB.SetAuthManager(usage)
	for _, store := range []metadata.Store{metaA, metaB} {
		require.NoError(t, store.CreateBucket(ctx, &metadata.BucketMetadata{Name: "b", TenantID: "t1", OwnerID: "u"}))
	}

	for _, size := range []int{100, 40, 70} {
		_, err := nodeA.PutObject(ctx, "t1/b", "k", strings.NewReader(strings.Repeat("r", size)), http.Header{})
		require.NoError(t, err)
		raw, sidecar, entry, err := nodeA.GetObjectRaw(ctx, "t1/b", "k", "")
		require.NoError(t, err)
		data, err := io.ReadAll(raw)
		raw.Close()
		require.NoError(t, err)
		require.NoError(t, nodeB.PutObjectRaw(ctx, "t1/b", "k", bytes.NewReader(data), sidecar, entry))
		assertTenantAgrees(t, metaB, usage, "t1", "b")
	}
}
