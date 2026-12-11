package s3compat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/maxiofs/maxiofs/internal/acl"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// aclTestEnv contains the testing environment for ACL security tests
type aclTestEnv struct {
	handler       *Handler
	authManager   auth.Manager
	bucketManager bucket.Manager
	objectManager object.Manager
	tenantID      string
	userID        string
	tempDir       string
	cleanup       func()
}

// setupACLTestEnvironment creates a test environment for ACL security testing
func setupACLTestEnvironment(t *testing.T) *aclTestEnv {
	// Create temporary directory for test data
	tempDir, err := os.MkdirTemp("", "maxiofs-acl-test-*")
	require.NoError(t, err)

	// Initialize auth manager
	authDir := filepath.Join(tempDir, "auth")
	err = os.MkdirAll(authDir, 0755)
	require.NoError(t, err)

	authConfig := config.AuthConfig{
		EnableAuth: true,
		JWTSecret:  "test-secret-key-for-testing-only-minimum-32-chars-long-string",
	}
	authManager := auth.NewManager(authConfig, authDir)
	require.NotNil(t, authManager)

	ctx := context.Background()

	// Create test tenant
	tenant := &auth.Tenant{
		ID:              "test-tenant",
		Name:            "test-tenant",
		DisplayName:     "Test Tenant",
		Status:          "active",
		MaxAccessKeys:   100,
		MaxStorageBytes: 10 * 1024 * 1024 * 1024, // 10GB
		MaxBuckets:      1000,
		CreatedAt:       time.Now().Unix(),
		UpdatedAt:       time.Now().Unix(),
	}
	err = authManager.CreateTenant(ctx, tenant)
	require.NoError(t, err)

	// Create test user
	testUser := &auth.User{
		ID:          "test-user-id",
		Username:    "testuser",
		DisplayName: "Test User",
		Email:       "test@example.com",
		Status:      "active",
		TenantID:    tenant.ID,
		Roles:       []string{"user"},
		CreatedAt:   time.Now().Unix(),
		UpdatedAt:   time.Now().Unix(),
	}
	err = authManager.CreateUser(ctx, testUser)
	require.NoError(t, err)

	// Initialize storage backend
	storageDir := filepath.Join(tempDir, "storage")
	err = os.MkdirAll(storageDir, 0755)
	require.NoError(t, err)

	storageBackend, err := storage.NewBackend(config.StorageConfig{
		Backend: "filesystem",
		Root:    storageDir,
	})
	require.NoError(t, err)

	// Initialize metadata store
	metadataDir := filepath.Join(tempDir, "metadata")
	metadataStore, err := metadata.NewPebbleStore(metadata.PebbleOptions{DataDir: metadataDir,
		Logger: logrus.StandardLogger(),
	})
	require.NoError(t, err)

	// Create managers
	bucketManager := bucket.NewManager(storageBackend, metadataStore)

	if bom, ok := bucketManager.(interface {
		SetBucketOwnerPolicyCallback(cb func(bucketName, tenantID, ownerID string, created bool))
	}); ok {
		if store, ok := authManager.(BucketOwnerRecorder); ok {
			bom.SetBucketOwnerPolicyCallback(func(bucketName, tenantID, ownerID string, created bool) {
				if !created {
					_, _ = store.RevokeBucketPolicies(bucketName)
					return
				}
				if ownerID != "" {
					_ = store.GrantBucketOwnerPolicy(bucketName, "user", ownerID)
				}
			})
		}
	}

	objectManager := object.NewManager(storageBackend, metadataStore, config.StorageConfig{
		Backend: "filesystem",
		Root:    storageDir,
	})

	// Create handler
	handler := NewHandler(bucketManager, objectManager)
	handler.SetAuthManager(authManager)

	cleanup := func() {
		if metadataStore != nil {
			metadataStore.Close()
		}
		time.Sleep(100 * time.Millisecond) // Wait for cleanup
		os.RemoveAll(tempDir)
	}

	return &aclTestEnv{
		handler:       handler,
		authManager:   authManager,
		bucketManager: bucketManager,
		objectManager: objectManager,
		tenantID:      tenant.ID,
		userID:        testUser.ID,
		tempDir:       tempDir,
		cleanup:       cleanup,
	}
}

// TestCheckPublicBucketAccess_PublicReadACL tests public bucket access
// SECURITY TEST: Ensures public access is correctly granted/denied
func TestCheckPublicBucketAccess_PublicReadACL(t *testing.T) {
	env := setupACLTestEnvironment(t)
	defer env.cleanup()

	ctx := context.Background()

	// Create bucket
	err := env.bucketManager.CreateBucket(ctx, env.tenantID, "public-bucket", env.userID)
	require.NoError(t, err)

	// Set bucket ACL to public-read (AllUsers READ)
	bucketACL := &acl.ACL{
		Owner: acl.Owner{
			ID:          env.userID,
			DisplayName: "Test User",
		},
		Grants: []acl.Grant{
			{
				Grantee: acl.Grantee{
					Type: acl.GranteeTypeGroup,
					URI:  acl.GroupAllUsers,
				},
				Permission: acl.PermissionRead,
			},
		},
	}
	err = env.bucketManager.SetBucketACL(ctx, env.tenantID, "public-bucket", bucketACL)
	require.NoError(t, err)

	// Test: Public should have READ access
	hasPublicRead := env.handler.checkPublicBucketAccess(ctx, env.tenantID, "public-bucket", acl.PermissionRead)
	assert.True(t, hasPublicRead, "Bucket with AllUsers READ grant should allow public READ")

	// Test: Public should NOT have WRITE access
	hasPublicWrite := env.handler.checkPublicBucketAccess(ctx, env.tenantID, "public-bucket", acl.PermissionWrite)
	assert.False(t, hasPublicWrite, "Bucket without AllUsers WRITE grant should deny public WRITE")
}

// TestCheckPublicBucketAccess_PrivateACL tests private bucket denies public access
// SECURITY TEST: Ensures private buckets are actually private
func TestCheckPublicBucketAccess_PrivateACL(t *testing.T) {
	env := setupACLTestEnvironment(t)
	defer env.cleanup()

	ctx := context.Background()

	// Create bucket with private ACL (default)
	err := env.bucketManager.CreateBucket(ctx, env.tenantID, "private-bucket", env.userID)
	require.NoError(t, err)

	// The bucket now has default private ACL with owner=env.userID
	// Test: Public should NOT have READ access
	hasPublicRead := env.handler.checkPublicBucketAccess(ctx, env.tenantID, "private-bucket", acl.PermissionRead)
	assert.False(t, hasPublicRead, "Private bucket should deny public READ access")

	// Test: Public should NOT have WRITE access
	hasPublicWrite := env.handler.checkPublicBucketAccess(ctx, env.tenantID, "private-bucket", acl.PermissionWrite)
	assert.False(t, hasPublicWrite, "Private bucket should deny public WRITE access")
}
