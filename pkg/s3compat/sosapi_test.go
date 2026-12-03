package s3compat

import (
	"context"
	"encoding/xml"
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sosapiGet is what a signed GET of one of a bucket's SOSAPI objects answers.
func sosapiGet(t *testing.T, env *s3TestEnv, bucketName, object string) string {
	t.Helper()
	req, w := env.makeS3Request("GET", "/"+bucketName+"/"+object, nil)
	env.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "application/xml", w.Header().Get("Content-Type"))
	return w.Body.String()
}

func capacityOf(t *testing.T, env *s3TestEnv, bucketName string) CapacityInfo {
	t.Helper()
	var info CapacityInfo
	require.NoError(t, xml.Unmarshal([]byte(sosapiGet(t, env, bucketName, capacityXMLObject)), &info))
	return info
}

// system.xml says the bucket reports its capacity, and IAM and STS only when
// the server has an endpoint for them.
func TestSOSAPISystemXML(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	require.NoError(t, env.bucketManager.CreateBucket(context.Background(), env.tenantID, "veeam", env.userID))

	plain := sosapiGet(t, env, "veeam", systemXMLObject)
	assert.Contains(t, plain, "<CapacityInfo>true</CapacityInfo>")
	assert.NotContains(t, plain, "<IAMSTS>true</IAMSTS>")
	env.handler.SetIAMSTSEndpointResolver(func() string { return "https://s3.example.test" })
	withIAM := sosapiGet(t, env, "veeam", systemXMLObject)
	assert.Contains(t, withIAM, "<IAMSTS>true</IAMSTS>")
	assert.Contains(t, withIAM, "<IAMEndpoint>https://s3.example.test</IAMEndpoint>")
	assert.Contains(t, withIAM, "<STSEndpoint>https://s3.example.test</STSEndpoint>")
}

// capacity.xml is, first that applies: the bucket's quota less what it holds,
// its tenant's quota less what the tenant uses, the cluster's room, this
// node's disk; without any, a default. What is used beyond a quota leaves
// nothing available, never less.
func TestSOSAPICapacityXML(t *testing.T) {
	env := setupCompleteS3Environment(t)
	defer env.cleanup()
	ctx := context.Background()
	require.NoError(t, env.bucketManager.CreateBucket(ctx, env.tenantID, "veeam", env.userID))
	tenant, err := env.authManager.GetTenant(ctx, env.tenantID)
	require.NoError(t, err)
	tenant.MaxStorageBytes = 0
	require.NoError(t, env.authManager.UpdateTenant(ctx, tenant), "a tenant without a quota")
	env.handler.SetDataDir("")
	env.handler.SetClusterSpace(nil)

	assert.Equal(t, CapacityInfo{Capacity: 1 << 40, Available: 900 << 30}, without(capacityOf(t, env, "veeam")), "nothing to report: the default")

	env.handler.SetDataDir(t.TempDir())
	disk := capacityOf(t, env, "veeam")
	assert.Positive(t, disk.Capacity, "this node's disk")
	assert.LessOrEqual(t, disk.Available, disk.Capacity)

	env.handler.SetClusterSpace(func(context.Context) (int64, int64, bool) { return 5000, 3000, true })
	assert.Equal(t, CapacityInfo{Capacity: 5000, Available: 3000}, without(capacityOf(t, env, "veeam")), "the cluster's room")

	tenant.MaxStorageBytes = 4000
	require.NoError(t, env.authManager.UpdateTenant(ctx, tenant))
	env.handler.SetTenantUsage(func(context.Context, *auth.Tenant) int64 { return 1500 })
	assert.Equal(t, CapacityInfo{Capacity: 4000, Available: 2500}, without(capacityOf(t, env, "veeam")), "its tenant's quota")
	env.handler.SetTenantUsage(func(context.Context, *auth.Tenant) int64 { return 9000 })
	assert.Equal(t, CapacityInfo{Capacity: 4000, Available: 0}, without(capacityOf(t, env, "veeam")), "a tenant over its quota")

	require.NoError(t, env.bucketManager.SetQuota(ctx, env.tenantID, "veeam", &metadata.BucketQuota{MaxSizeBytes: 1000}))
	require.NoError(t, env.bucketManager.AdjustBucketSize(ctx, env.tenantID, "veeam", 300))
	assert.Equal(t, CapacityInfo{Capacity: 1000, Available: 700}, without(capacityOf(t, env, "veeam")), "the bucket's quota")
	require.NoError(t, env.bucketManager.AdjustBucketSize(ctx, env.tenantID, "veeam", 900))
	assert.Equal(t, CapacityInfo{Capacity: 1000, Available: 0}, without(capacityOf(t, env, "veeam")), "a bucket over its quota")
}

// without is a capacity as compared: its numbers.
func without(info CapacityInfo) CapacityInfo {
	return CapacityInfo{Capacity: info.Capacity, Available: info.Available}
}
