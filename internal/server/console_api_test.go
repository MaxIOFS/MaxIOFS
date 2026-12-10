package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/maxiofs/maxiofs/internal/bucket"
	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/maxiofs/maxiofs/internal/metrics"
	"github.com/maxiofs/maxiofs/internal/object"
	"github.com/maxiofs/maxiofs/internal/settings"
	"github.com/maxiofs/maxiofs/internal/share"
	"github.com/maxiofs/maxiofs/internal/storage"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupTestServer creates a test server with temporary database
func setupTestServer(t *testing.T) (*Server, string, func()) {
	// Create temp directory for test data
	tmpDir, err := os.MkdirTemp("", "maxiofs-server-test-*")
	require.NoError(t, err)

	// Create test configuration
	cfg := &config.Config{
		Listen:           "localhost:0",
		ConsoleListen:    "localhost:0",
		DataDir:          tmpDir,
		PublicAPIURL:     "http://localhost:8080",
		PublicConsoleURL: "http://localhost:8081",
		Storage: config.StorageConfig{
			Backend: "filesystem",
			Root:    tmpDir + "/objects",
		},
		Auth: config.AuthConfig{
			EnableAuth: true,
			JWTSecret:  "test-secret-key-for-testing-only-minimum-32-chars",
		},
		Audit: config.AuditConfig{
			Enable: true,
			DBPath: tmpDir + "/audit.db",
		},
		Metrics: config.MetricsConfig{
			Enable:   true,
			Path:     tmpDir + "/metrics",
			Interval: 60,
		},
	}

	// Initialize storage backend
	storageBackend, err := storage.NewBackend(cfg.Storage)
	require.NoError(t, err)

	// Initialize metadata store
	metadataStore, err := metadata.NewPebbleStore(metadata.PebbleOptions{DataDir: cfg.DataDir,
		Logger: logrus.StandardLogger()})
	require.NoError(t, err)

	// Initialize managers
	bucketManager := bucket.NewManager(storageBackend, metadataStore)
	objectManager := object.NewManager(storageBackend, metadataStore, cfg.Storage)

	authManager := auth.NewManager(cfg.Auth, cfg.DataDir)

	// Get SQLite database from auth manager
	db, ok := authManager.GetDB().(*sql.DB)
	if !ok {
		t.Fatal("failed to get SQLite database from auth manager")
	}
	// The cluster tables, as the server creates them.
	require.NoError(t, cluster.InitSchema(db))
	require.NoError(t, cluster.InitReplicationSchema(db))

	// Initialize settings manager
	settingsManager, err := settings.NewManager(db, logrus.StandardLogger())
	require.NoError(t, err)

	// Initialize audit manager
	var auditManager *audit.Manager
	if cfg.Audit.Enable {
		auditStore, err := audit.NewSQLiteStore(cfg.Audit.DBPath, logrus.StandardLogger())
		require.NoError(t, err)
		auditManager = audit.NewManager(auditStore, logrus.StandardLogger())
	}

	metricsManager := metrics.NewManagerWithStore(cfg.Metrics, cfg.DataDir, metadataStore)

	// Initialize share manager (pass nil if it needs a different store)
	var shareManager share.Manager

	// Create HTTP servers (required for setupRoutes)
	httpServer := &http.Server{
		Addr:         cfg.Listen,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	consoleServer := &http.Server{
		Addr:         cfg.ConsoleListen,
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  60 * time.Second,
	}

	// Create server instance
	server := &Server{
		config:          cfg,
		httpServer:      httpServer,
		consoleServer:   consoleServer,
		storageBackend:  storageBackend,
		metadataStore:   metadataStore,
		bucketManager:   bucketManager,
		objectManager:   objectManager,
		authManager:     authManager,
		auditManager:    auditManager,
		metricsManager:  metricsManager,
		settingsManager: settingsManager,
		shareManager:    shareManager,
		startTime:       time.Now(),
		version:         "test",
		commit:          "test",
		buildDate:       "test",
	}

	// Cleanup function
	cleanup := func() {
		if metadataStore != nil {
			metadataStore.Close()
		}
		time.Sleep(100 * time.Millisecond) // Wait for cleanup
		os.RemoveAll(tmpDir)
	}

	return server, tmpDir, cleanup
}

// LoginResponse represents the response from handleLogin
type LoginResponse struct {
	Success bool   `json:"success"`
	Token   string `json:"token"`
	User    struct {
		ID               string   `json:"id"`
		Username         string   `json:"username"`
		DisplayName      string   `json:"displayName"`
		Email            string   `json:"email"`
		Status           string   `json:"status"`
		Roles            []string `json:"roles"`
		TwoFactorEnabled bool     `json:"twoFactorEnabled"`
		CreatedAt        int64    `json:"createdAt"`
	} `json:"user"`
}

// getAdminToken logs in with default admin user and returns a valid JWT token
func getAdminToken(t *testing.T, server *Server) string {
	loginBody, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "admin",
	})
	loginReq := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewReader(loginBody))
	loginReq.Header.Set("Content-Type", "application/json")

	loginRR := httptest.NewRecorder()
	server.handleLogin(loginRR, loginReq)

	require.Equal(t, http.StatusOK, loginRR.Code, "Login should succeed")

	var loginResponse LoginResponse
	err := json.NewDecoder(loginRR.Body).Decode(&loginResponse)
	require.NoError(t, err, "Should decode login response")
	require.True(t, loginResponse.Success, "Login response should be successful")
	require.NotEmpty(t, loginResponse.Token, "Token should not be empty")

	return loginResponse.Token
}

// TestHandleLogin tests the login endpoint with valid credentials
func TestHandleLogin(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	// Test valid login with default admin
	body, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "admin",
	})
	req := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.handleLogin(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response body
	var response LoginResponse
	err := json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
	assert.NotEmpty(t, response.Token)
	assert.Equal(t, "admin", response.User.Username)
}

// TestHandleLoginInvalidCredentials tests login with invalid credentials
func TestHandleLoginInvalidCredentials(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	// Test invalid password
	body, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "wrongpassword",
	})
	req := httptest.NewRequest("POST", "/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	rr := httptest.NewRecorder()
	server.handleLogin(rr, req)

	// Check status code
	assert.Equal(t, http.StatusUnauthorized, rr.Code)

	// Check response
	var response APIResponse
	err := json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.False(t, response.Success)
}

// TestHandleGetCurrentUser tests the /auth/me endpoint
func TestHandleGetCurrentUser(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token
	token := getAdminToken(t, server)

	// Validate the JWT and get the user
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err, "Token should be valid")
	require.NotNil(t, user, "User should not be nil")

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/auth/me", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleGetCurrentUser(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	userData, ok := response.Data.(map[string]interface{})
	if ok {
		assert.Equal(t, "admin", userData["username"])
	}
}

// TestHandleListUsers tests the /users endpoint
func TestHandleListUsers(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/users", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleListUsers(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	// Should have at least the admin user
	users, ok := response.Data.([]interface{})
	if ok {
		assert.Greater(t, len(users), 0, "Should have at least one user")
	}
}

func TestHandleListUsersReturnsUsernameNotID(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()
	externalUser := &auth.User{
		ID:           "user-external-123",
		Username:     "external@example.com",
		DisplayName:  "External User",
		Email:        "external@example.com",
		Status:       auth.UserStatusActive,
		Roles:        []string{"user"},
		AuthProvider: "oauth:test-provider",
		ExternalID:   "external-id-123",
		CreatedAt:    time.Now().Unix(),
		UpdatedAt:    time.Now().Unix(),
	}
	require.NoError(t, server.authManager.CreateUser(ctx, externalUser))

	token := getAdminToken(t, server)
	admin, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)

	req := httptest.NewRequest("GET", "/api/v1/users", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", admin))
	rr := httptest.NewRecorder()
	server.handleListUsers(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var response APIResponse
	require.NoError(t, json.NewDecoder(rr.Body).Decode(&response))
	users, ok := response.Data.([]interface{})
	require.True(t, ok)

	for _, item := range users {
		userMap, ok := item.(map[string]interface{})
		if !ok || userMap["id"] != externalUser.ID {
			continue
		}
		assert.Equal(t, externalUser.Username, userMap["username"])
		return
	}
	t.Fatalf("expected user %q in /users response", externalUser.ID)
}

func TestConsoleAPILimitsOversizedJSONBody(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	router := mux.NewRouter()
	server.setupConsoleAPIRoutes(router)

	body := bytes.Buffer{}
	body.WriteString(`{"username":"`)
	body.Write(bytes.Repeat([]byte("a"), consoleJSONBodyLimitBytes+1))
	body.WriteString(`","password":"x"}`)

	req := httptest.NewRequest("POST", "/auth/login", &body)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()

	router.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestConsoleAPILimitsStructuredBodyWithoutContentType(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	router := mux.NewRouter()
	server.setupConsoleAPIRoutes(router)

	token := getAdminToken(t, server)
	body := bytes.Buffer{}
	body.WriteString(`{"indexDocument":"`)
	body.Write(bytes.Repeat([]byte("a"), consoleJSONBodyLimitBytes+1))
	body.WriteString(`"}`)

	req := httptest.NewRequest("PUT", "/buckets/test/website", &body)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()

	router.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
}

func TestConsoleAPIBodyLimitExemptsObjectUploads(t *testing.T) {
	req := httptest.NewRequest("PUT", "/api/v1/buckets/test/objects/large.bin", nil)
	assert.False(t, shouldLimitConsoleBody(req))

	req = httptest.NewRequest("PUT", "/api/v1/buckets/test/objects/large.bin/tags", nil)
	assert.True(t, shouldLimitConsoleBody(req))
}

// TestHandleCreateUser tests the POST /users endpoint
func TestHandleCreateUser(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create test user data
	newUser := map[string]interface{}{
		"username":    "testuser",
		"password":    "TestPassword123!",
		"displayName": "Test User",
		"email":       "test@example.com",
		"roles":       []string{"user"},
	}

	body, _ := json.Marshal(newUser)
	req := httptest.NewRequest("POST", "/api/v1/users", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	// Add user to context
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleCreateUser(rr, req)

	// Check status code (200 OK for successful creation)
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleListBuckets tests the GET /buckets endpoint
func TestHandleListBuckets(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/buckets", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleListBuckets(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response - should be empty array initially
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleCreateBucket tests the POST /buckets endpoint
func TestHandleCreateBucket(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create test bucket data
	newBucket := map[string]interface{}{
		"name": "test-bucket",
	}

	body, _ := json.Marshal(newBucket)
	req := httptest.NewRequest("POST", "/api/v1/buckets", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	// Add user to context
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleCreateBucket(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// A user a global administrator names as the owner of a new bucket gets the
// bucket: the owner policy is the user's, not the administrator's.
func TestHandleCreateBucket_TheOwnerNamedGetsTheBucket(t *testing.T) {
	server := newClusterTestNode(t)
	ctx := context.Background()
	userHolding(t, server, "named-owner", "", auth.ActionListBucket, auth.ActionGetObject)

	body, _ := json.Marshal(map[string]string{"name": "for-named-owner", "ownerId": "named-owner", "ownerType": "user"})
	req := createAuthenticatedRequest("POST", "/api/v1/buckets", bytes.NewReader(body), "", "the-admin", true)
	rr := httptest.NewRecorder()
	server.handleCreateBucket(rr, req)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	ownerPolicy := func(userID string) bool {
		var n int
		require.NoError(t, server.db.QueryRow(`SELECT COUNT(*) FROM iam_inline_policies
			WHERE target_type = 'user' AND target_id = ? AND name = 'owner-for-named-owner'`, userID).Scan(&n))
		return n == 1
	}
	assert.True(t, ownerPolicy("named-owner"), "the owner named cannot use its bucket")
	assert.False(t, ownerPolicy("the-admin"), "the administrator holds the owner policy")
	info, err := server.bucketManager.GetBucketInfo(ctx, "", "for-named-owner")
	require.NoError(t, err)
	assert.Equal(t, "named-owner", info.OwnerID)
}

// ownerReads are the reads of a bucket the console's bucket pages make.
var ownerReads = []string{auth.ActionListBucket, auth.ActionListBucketVersions, auth.ActionGetObject,
	"s3:GetBucketPolicy", "s3:GetBucketAcl", "s3:GetBucketVersioning", "s3:GetBucketLifecycle", "s3:GetBucketCORS",
	"s3:GetEncryptionConfiguration", "s3:GetBucketObjectLockConfiguration", "s3:GetBucketTagging",
	"s3:GetBucketNotification", "s3:GetInventoryConfiguration", "s3:GetBucketWebsite", "s3:GetBucketPublicAccessBlock",
	auth.ActionGetBucketQuota}

// The owner of a bucket administers nothing else: signed in to the console, it
// neither lists, reads nor deletes another user's bucket.
func TestABucketOwnerReachesNoOtherBucket(t *testing.T) {
	s := newClusterTestNode(t)
	console := httptest.NewServer(s.consoleRouter)
	t.Cleanup(console.Close)
	call := func(method, path, token string, body any) (int, string) {
		t.Helper()
		var reader io.Reader
		if body != nil {
			raw, err := json.Marshal(body)
			require.NoError(t, err)
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, console.URL+"/api/v1"+path, reader)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, string(raw)
	}
	login := func(username, password string) string {
		t.Helper()
		status, body := call("POST", "/auth/login", "", map[string]string{"username": username, "password": password})
		require.Equal(t, http.StatusOK, status, body)
		var answer LoginResponse
		require.NoError(t, json.Unmarshal([]byte(body), &answer))
		return answer.Token
	}

	admin := login("admin", "admin")
	status, body := call("POST", "/buckets", admin, map[string]string{"name": "admins-bucket"})
	require.Equal(t, http.StatusOK, status, body)
	status, body = call("POST", "/users", admin, map[string]any{"username": "owner", "password": "Owner-pass-12345!", "roles": []string{"user"}})
	require.Equal(t, http.StatusOK, status, body)
	var made struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &made))
	status, body = call("POST", "/buckets", admin, map[string]string{"name": "owners-bucket", "ownerId": made.Data.ID, "ownerType": "user"})
	require.Equal(t, http.StatusOK, status, body)
	// What the owner reads of its bucket an administrator gave it.
	status, body = call("PUT", "/users/"+made.Data.ID+"/permissions", admin, map[string]any{"global": []string{},
		"buckets": []map[string]any{{"bucket": "owners-bucket", "actions": ownerReads}}})
	require.Equal(t, http.StatusOK, status, body)

	owner := login("owner", "Owner-pass-12345!")
	status, body = call("GET", "/buckets", owner, nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "owners-bucket")
	assert.NotContains(t, body, "admins-bucket", "the owner lists another user's bucket")
	status, _ = call("GET", "/buckets/admins-bucket/objects", owner, nil)
	assert.Equal(t, http.StatusForbidden, status, "the owner reads another user's bucket")
	status, _ = call("DELETE", "/buckets/admins-bucket", owner, nil)
	assert.Equal(t, http.StatusForbidden, status, "the owner deletes another user's bucket")
	assert.True(t, hasBucket(s, "", "admins-bucket"))
	status, body = call("GET", "/buckets/owners-bucket/objects", owner, nil)
	assert.Equal(t, http.StatusOK, status, "the owner cannot read its own bucket: %s", body)

	status, body = call("GET", "/metrics", owner, nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "owners-bucket")
	assert.NotContains(t, body, "admins-bucket", "the metrics name another user's bucket")
	status, body = call("GET", "/config", owner, nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, "publicApiUrl")
	for _, hidden := range []string{"dataDir", "root", "logLevel", "s3ApiPort", "consoleApiPort", "metrics"} {
		assert.NotContains(t, body, `"`+hidden+`"`, "the config tells a user about the host")
	}
	status, body = call("GET", "/config", admin, nil)
	require.Equal(t, http.StatusOK, status, body)
	assert.Contains(t, body, `"dataDir"`)
	assert.Contains(t, body, `"root"`)
	status, _ = call("DELETE", "/buckets/admins-bucket/objects/k/share", owner, nil)
	assert.Equal(t, http.StatusForbidden, status, "the owner ends a share of another user's object")
	status, _ = call("DELETE", "/buckets/owners-bucket/objects/k/share", owner, nil)
	assert.Equal(t, http.StatusNotFound, status, "the owner cannot end a share in its own bucket")

	reads := []string{"", "/policy", "/acl", "/versioning", "/lifecycle", "/cors", "/encryption", "/object-lock",
		"/tagging", "/shares", "/notification", "/inventory", "/inventory/reports", "/website",
		"/public-access-block", "/search?prefix=", "/objects/k/versions"}
	for _, read := range reads {
		status, _ = call("GET", "/buckets/admins-bucket"+read, owner, nil)
		assert.Equal(t, http.StatusForbidden, status, "the owner reads %q of another user's bucket", read)
		status, body = call("GET", "/buckets/owners-bucket"+read, owner, nil)
		assert.NotEqual(t, http.StatusForbidden, status, "the owner cannot read %q of its own bucket: %s", read, body)
		status, body = call("GET", "/buckets/owners-bucket"+read, admin, nil)
		assert.NotEqual(t, http.StatusForbidden, status, "the administrator cannot read %q of a user's bucket: %s", read, body)
	}
}

// TestHandleAPIHealth tests the /health endpoint.
func TestHandleAPIHealth(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	req := httptest.NewRequest("GET", "/api/v1/health", nil)
	rr := httptest.NewRecorder()

	server.handleAPIHealth(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	var body map[string]interface{}
	err := json.NewDecoder(rr.Body).Decode(&body)
	assert.NoError(t, err)
	assert.Equal(t, "healthy", body["status"])
}

// TestHandleGetMetrics tests the /metrics endpoint
func TestHandleGetMetrics(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/metrics", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleGetMetrics(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	// Verify metrics data structure
	metricsData, ok := response.Data.(map[string]interface{})
	if ok {
		assert.Contains(t, metricsData, "totalBuckets")
		assert.Contains(t, metricsData, "totalObjects")
		assert.Contains(t, metricsData, "totalSize")
	}
}

// TestHandleSetup2FA tests the POST /auth/2fa/setup endpoint
func TestHandleSetup2FA(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("POST", "/api/v1/auth/2fa/setup", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleSetup2FA(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	// Check data contains 2FA setup information
	data, ok := response.Data.(map[string]interface{})
	if ok {
		assert.Contains(t, data, "secret")
		assert.Contains(t, data, "qr_code")
		assert.Contains(t, data, "url")
		assert.NotEmpty(t, data["secret"])
	}
}

// TestHandleGet2FAStatus tests the GET /auth/2fa/status endpoint
func TestHandleGet2FAStatus(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/auth/2fa/status", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleGet2FAStatus(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	// Check data contains enabled status
	data, ok := response.Data.(map[string]interface{})
	if ok {
		assert.Contains(t, data, "enabled")
		assert.False(t, data["enabled"].(bool)) // Should be false initially
	}
}

// TestHandleDisable2FA tests the POST /auth/2fa/disable endpoint
func TestHandleDisable2FA(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	now := time.Now().Unix()
	other := &auth.User{ID: "other-user", Username: "other", Password: "x", Status: auth.UserStatusActive,
		Roles: []string{"user"}, CreatedAt: now, UpdatedAt: now}
	require.NoError(t, server.authManager.CreateUser(ctx, other))
	external := &auth.User{ID: "external-user", Username: "ext@example.com", Email: "ext@example.com",
		Status: auth.UserStatusActive, Roles: []string{"user"}, AuthProvider: "oauth:test-provider",
		ExternalID: "ext-1", CreatedAt: now, UpdatedAt: now}
	require.NoError(t, server.authManager.CreateUser(ctx, external))

	disable := func(as *auth.User, body map[string]interface{}) int {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", "/api/v1/auth/2fa/disable", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req = req.WithContext(context.WithValue(req.Context(), "user", as))
		rr := httptest.NewRecorder()
		server.handleDisable2FA(rr, req)
		return rr.Code
	}

	// Your own second factor takes your password.
	assert.Equal(t, http.StatusBadRequest, disable(user, map[string]interface{}{}))
	assert.Equal(t, http.StatusBadRequest, disable(user, map[string]interface{}{"user_id": user.ID}))
	assert.Equal(t, http.StatusForbidden, disable(user, map[string]interface{}{"password": "not-the-password"}))
	assert.Equal(t, http.StatusOK, disable(user, map[string]interface{}{"password": "admin"}))

	// The global admin removes another user's without one; a user never does.
	assert.Equal(t, http.StatusOK, disable(user, map[string]interface{}{"user_id": other.ID}))
	assert.Equal(t, http.StatusForbidden, disable(other, map[string]interface{}{"user_id": user.ID}))

	// An account of an identity provider has no password here.
	assert.Equal(t, http.StatusOK, disable(external, map[string]interface{}{}))
}

// TestHandleListTenants tests the GET /tenants endpoint
func TestHandleListTenants(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/tenants", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleListTenants(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleCreateTenant tests the POST /tenants endpoint
func TestHandleCreateTenant(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create test tenant data
	newTenant := map[string]interface{}{
		"name":              "Test Tenant",
		"max_storage_bytes": 10737418240, // 10GB
		"max_buckets":       10,
	}

	body, _ := json.Marshal(newTenant)
	req := httptest.NewRequest("POST", "/api/v1/tenants", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	// Add user to context
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleCreateTenant(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleGetTenant tests the GET /tenants/{tenant} endpoint
func TestHandleGetTenant(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// First create a tenant
	newTenant := map[string]interface{}{
		"name":              "Get Test Tenant",
		"max_storage_bytes": 10737418240, // 10GB
		"max_buckets":       5,
	}

	body, _ := json.Marshal(newTenant)
	createReq := httptest.NewRequest("POST", "/api/v1/tenants", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	ctxWithUser := context.WithValue(createReq.Context(), "user", user)
	createReq = createReq.WithContext(ctxWithUser)

	createRR := httptest.NewRecorder()
	server.handleCreateTenant(createRR, createReq)
	require.Equal(t, http.StatusOK, createRR.Code)

	var createResponse APIResponse
	err = json.NewDecoder(createRR.Body).Decode(&createResponse)
	require.NoError(t, err)
	require.True(t, createResponse.Success)

	// Extract tenant ID from response
	tenantData, ok := createResponse.Data.(map[string]interface{})
	require.True(t, ok)
	tenantID, ok := tenantData["id"].(string)
	require.True(t, ok)

	// Now get the tenant
	getReq := httptest.NewRequest("GET", "/api/v1/tenants/"+tenantID, nil)
	ctxWithUser = context.WithValue(getReq.Context(), "user", user)
	getReq = getReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	getReq = mux.SetURLVars(getReq, map[string]string{"tenant": tenantID})

	getRR := httptest.NewRecorder()
	server.handleGetTenant(getRR, getReq)

	// Check status code
	assert.Equal(t, http.StatusOK, getRR.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(getRR.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleDeleteTenant tests the DELETE /tenants/{tenant} endpoint
func TestHandleDeleteTenant(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// First create a tenant
	newTenant := map[string]interface{}{
		"name":              "Delete Test Tenant",
		"max_storage_bytes": 10737418240,
		"max_buckets":       5,
	}

	body, _ := json.Marshal(newTenant)
	createReq := httptest.NewRequest("POST", "/api/v1/tenants", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	ctxWithUser := context.WithValue(createReq.Context(), "user", user)
	createReq = createReq.WithContext(ctxWithUser)

	createRR := httptest.NewRecorder()
	server.handleCreateTenant(createRR, createReq)
	require.Equal(t, http.StatusOK, createRR.Code)

	var createResponse APIResponse
	err = json.NewDecoder(createRR.Body).Decode(&createResponse)
	require.NoError(t, err)
	require.True(t, createResponse.Success)

	// Extract tenant ID from response
	tenantData, ok := createResponse.Data.(map[string]interface{})
	require.True(t, ok)
	tenantID, ok := tenantData["id"].(string)
	require.True(t, ok)

	// Now delete the tenant
	deleteReq := httptest.NewRequest("DELETE", "/api/v1/tenants/"+tenantID, nil)
	ctxWithUser = context.WithValue(deleteReq.Context(), "user", user)
	deleteReq = deleteReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	deleteReq = mux.SetURLVars(deleteReq, map[string]string{"tenant": tenantID})

	deleteRR := httptest.NewRecorder()
	server.handleDeleteTenant(deleteRR, deleteReq)

	// Check status code - delete returns 204 No Content
	assert.Equal(t, http.StatusNoContent, deleteRR.Code)
}

// TestHandleListAccessKeys tests the GET /users/{user}/access-keys endpoint
func TestHandleListAccessKeys(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request with user in context
	req := httptest.NewRequest("GET", "/api/v1/users/"+user.ID+"/access-keys", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	req = mux.SetURLVars(req, map[string]string{"user": user.ID})

	rr := httptest.NewRecorder()
	server.handleListAccessKeys(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleCreateAccessKey tests the POST /users/{user}/access-keys endpoint
func TestHandleCreateAccessKey(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create request body
	body, _ := json.Marshal(map[string]interface{}{
		"description": "Test Access Key",
	})

	req := httptest.NewRequest("POST", "/api/v1/users/"+user.ID+"/access-keys", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	// Add user to context
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	req = mux.SetURLVars(req, map[string]string{"user": user.ID})

	rr := httptest.NewRecorder()
	server.handleCreateAccessKey(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)

	// Verify access key and secret key are present
	keyData, ok := response.Data.(map[string]interface{})
	if ok {
		assert.Contains(t, keyData, "accessKey")
		assert.Contains(t, keyData, "secretKey")
	}
}

// TestHandleDeleteAccessKey tests the DELETE /users/{user}/access-keys/{accessKey} endpoint
func TestHandleDeleteAccessKey(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// First create an access key
	body, _ := json.Marshal(map[string]interface{}{
		"description": "Test Key to Delete",
	})

	createReq := httptest.NewRequest("POST", "/api/v1/users/"+user.ID+"/access-keys", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	ctxWithUser := context.WithValue(createReq.Context(), "user", user)
	createReq = createReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	createReq = mux.SetURLVars(createReq, map[string]string{"user": user.ID})

	createRR := httptest.NewRecorder()
	server.handleCreateAccessKey(createRR, createReq)
	require.Equal(t, http.StatusOK, createRR.Code)

	var createResponse APIResponse
	err = json.NewDecoder(createRR.Body).Decode(&createResponse)
	require.NoError(t, err)
	require.True(t, createResponse.Success)

	// Extract access key from response
	keyData, ok := createResponse.Data.(map[string]interface{})
	require.True(t, ok)
	accessKey, ok := keyData["accessKey"].(string)
	require.True(t, ok)

	// Now delete the access key
	deleteReq := httptest.NewRequest("DELETE", "/api/v1/users/"+user.ID+"/access-keys/"+accessKey, nil)
	ctxWithUser = context.WithValue(deleteReq.Context(), "user", user)
	deleteReq = deleteReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	deleteReq = mux.SetURLVars(deleteReq, map[string]string{"user": user.ID, "accessKey": accessKey})

	deleteRR := httptest.NewRecorder()
	server.handleDeleteAccessKey(deleteRR, deleteReq)

	// Check status code
	assert.Equal(t, http.StatusOK, deleteRR.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(deleteRR.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

func TestHandleDeleteUser_PreventsDeletingLastTenantAdmin(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()
	token := getAdminToken(t, server)
	globalAdmin, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, globalAdmin)

	tenantID := "tenant-last-admin-delete"
	require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{
		ID:              tenantID,
		Name:            "Tenant Last Admin Delete",
		Status:          "active",
		MaxStorageBytes: 1000000000,
		MaxBuckets:      10,
		MaxAccessKeys:   10,
	}))

	createTenantAdmin := func(id string) {
		require.NoError(t, server.authManager.CreateUser(ctx, &auth.User{
			ID:          id,
			Username:    id,
			Password:    "TempPassword123!",
			DisplayName: id,
			Email:       id + "@example.test",
			Status:      auth.UserStatusActive,
			TenantID:    tenantID,
			Roles:       []string{auth.RoleAdmin},
			CreatedAt:   time.Now().Unix(),
			UpdatedAt:   time.Now().Unix(),
		}))
	}

	createTenantAdmin("tenant-admin-only")

	req := httptest.NewRequest("DELETE", "/api/v1/users/tenant-admin-only", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", globalAdmin))
	req = mux.SetURLVars(req, map[string]string{"user": "tenant-admin-only"})

	rr := httptest.NewRecorder()
	server.handleDeleteUser(rr, req)

	assert.Equal(t, http.StatusConflict, rr.Code)
	_, err = server.authManager.GetUser(ctx, "tenant-admin-only")
	assert.NoError(t, err)

	createTenantAdmin("tenant-admin-second")

	req = httptest.NewRequest("DELETE", "/api/v1/users/tenant-admin-only", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", globalAdmin))
	req = mux.SetURLVars(req, map[string]string{"user": "tenant-admin-only"})

	rr = httptest.NewRecorder()
	server.handleDeleteUser(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code)
	_, err = server.authManager.GetUser(ctx, "tenant-admin-only")
	assert.ErrorIs(t, err, auth.ErrUserNotFound)
}

// TestHandleGetUser tests the GET /users/{user} endpoint
func TestHandleGetUser(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Get the admin user
	req := httptest.NewRequest("GET", "/api/v1/users/"+user.ID, nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	req = mux.SetURLVars(req, map[string]string{"user": user.ID})

	rr := httptest.NewRecorder()
	server.handleGetUser(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleUpdateUser tests the PUT /users/{user} endpoint
func TestHandleUpdateUser(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create a test user first
	testUser := map[string]interface{}{
		"username":    "updatetest",
		"password":    "UpdateTest123!",
		"displayName": "Update Test User",
		"email":       "updatetest@example.com",
		"roles":       []string{"user"},
	}

	body, _ := json.Marshal(testUser)
	createReq := httptest.NewRequest("POST", "/api/v1/users", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	ctxWithUser := context.WithValue(createReq.Context(), "user", user)
	createReq = createReq.WithContext(ctxWithUser)

	createRR := httptest.NewRecorder()
	server.handleCreateUser(createRR, createReq)
	require.Equal(t, http.StatusOK, createRR.Code)

	var createResponse APIResponse
	err = json.NewDecoder(createRR.Body).Decode(&createResponse)
	require.NoError(t, err)
	require.True(t, createResponse.Success)

	// Extract user ID
	userData, ok := createResponse.Data.(map[string]interface{})
	require.True(t, ok)
	userID, ok := userData["id"].(string)
	require.True(t, ok)

	// Update the user
	updateData := map[string]interface{}{
		"displayName": "Updated Display Name",
		"email":       "updated@example.com",
	}

	updateBody, _ := json.Marshal(updateData)
	updateReq := httptest.NewRequest("PUT", "/api/v1/users/"+userID, bytes.NewReader(updateBody))
	updateReq.Header.Set("Content-Type", "application/json")
	ctxWithUser = context.WithValue(updateReq.Context(), "user", user)
	updateReq = updateReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	updateReq = mux.SetURLVars(updateReq, map[string]string{"user": userID})

	updateRR := httptest.NewRecorder()
	server.handleUpdateUser(updateRR, updateReq)

	// Check status code
	assert.Equal(t, http.StatusOK, updateRR.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(updateRR.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleDeleteUser tests the DELETE /users/{user} endpoint
func TestHandleDeleteUser(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Create a test user first
	testUser := map[string]interface{}{
		"username":    "deletetest",
		"password":    "DeleteTest123!",
		"displayName": "Delete Test User",
		"email":       "deletetest@example.com",
		"roles":       []string{"user"},
	}

	body, _ := json.Marshal(testUser)
	createReq := httptest.NewRequest("POST", "/api/v1/users", bytes.NewReader(body))
	createReq.Header.Set("Content-Type", "application/json")
	ctxWithUser := context.WithValue(createReq.Context(), "user", user)
	createReq = createReq.WithContext(ctxWithUser)

	createRR := httptest.NewRecorder()
	server.handleCreateUser(createRR, createReq)
	require.Equal(t, http.StatusOK, createRR.Code)

	var createResponse APIResponse
	err = json.NewDecoder(createRR.Body).Decode(&createResponse)
	require.NoError(t, err)
	require.True(t, createResponse.Success)

	// Extract user ID
	userData, ok := createResponse.Data.(map[string]interface{})
	require.True(t, ok)
	userID, ok := userData["id"].(string)
	require.True(t, ok)

	// Delete the user
	deleteReq := httptest.NewRequest("DELETE", "/api/v1/users/"+userID, nil)
	ctxWithUser = context.WithValue(deleteReq.Context(), "user", user)
	deleteReq = deleteReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	deleteReq = mux.SetURLVars(deleteReq, map[string]string{"user": userID})

	deleteRR := httptest.NewRecorder()
	server.handleDeleteUser(deleteRR, deleteReq)

	// Check status code - delete returns 204 No Content
	assert.Equal(t, http.StatusNoContent, deleteRR.Code)
}

// TestHandleChangePassword tests the PUT /users/{user}/password endpoint
func TestHandleChangePassword(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Change password data
	passwordData := map[string]interface{}{
		"currentPassword": "admin",
		"newPassword":     "NewAdminPassword123!",
	}

	body, _ := json.Marshal(passwordData)
	req := httptest.NewRequest("PUT", "/api/v1/users/"+user.ID+"/password", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	req = mux.SetURLVars(req, map[string]string{"user": user.ID})

	rr := httptest.NewRecorder()
	server.handleChangePassword(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleUpdateUserPreferences tests the PATCH /users/{user}/preferences endpoint
func TestHandleUpdateUserPreferences(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// Update preferences
	preferencesData := map[string]interface{}{
		"themePreference":    "dark",
		"languagePreference": "es",
	}

	body, _ := json.Marshal(preferencesData)
	req := httptest.NewRequest("PATCH", "/api/v1/users/"+user.ID+"/preferences", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")

	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	req = mux.SetURLVars(req, map[string]string{"user": user.ID})

	rr := httptest.NewRecorder()
	server.handleUpdateUserPreferences(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// TestHandleGetBucket tests the GET /buckets/{bucket} endpoint
func TestHandleGetBucket(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	require.NoError(t, server.bucketManager.CreateBucket(ctx, "", "get-test-bucket", user.ID))

	// Get the bucket
	getReq := httptest.NewRequest("GET", "/api/v1/buckets/get-test-bucket", nil)
	ctxWithUser := context.WithValue(getReq.Context(), "user", user)
	getReq = getReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	getReq = mux.SetURLVars(getReq, map[string]string{"bucket": "get-test-bucket"})

	getRR := httptest.NewRecorder()
	server.handleGetBucket(getRR, getReq)

	// Check status code
	assert.Equal(t, http.StatusOK, getRR.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(getRR.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// A bucket's answer has its CORS configuration, as its settings page shows it,
// until it is deleted.
func TestABucketsAnswerHasItsCORS(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()
	ctx := context.Background()
	user, err := server.authManager.ValidateJWT(ctx, getAdminToken(t, server))
	require.NoError(t, err)
	require.NoError(t, server.bucketManager.CreateBucket(ctx, "", "cors-bucket", user.ID))

	call := func(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/buckets/cors-bucket", strings.NewReader(body))
		req = mux.SetURLVars(req.WithContext(context.WithValue(req.Context(), "user", user)), map[string]string{"bucket": "cors-bucket"})
		rr := httptest.NewRecorder()
		handler(rr, req)
		require.Less(t, rr.Code, 300, rr.Body.String())
		return rr
	}
	cors := func() *bucket.CORSConfig {
		var answer struct{ Data BucketResponse }
		require.NoError(t, json.Unmarshal(call(server.handleGetBucket, "GET", "").Body.Bytes(), &answer))
		return answer.Data.CORS
	}

	assert.Nil(t, cors())
	call(server.handlePutBucketCors, "PUT", `<CORSConfiguration><CORSRule><AllowedOrigin>https://app.example.com</AllowedOrigin><AllowedMethod>GET</AllowedMethod></CORSRule></CORSConfiguration>`)
	got := cors()
	require.NotNil(t, got)
	require.Len(t, got.CORSRules, 1)
	assert.Equal(t, []string{"https://app.example.com"}, got.CORSRules[0].AllowedOrigins)
	call(server.handleDeleteBucketCors, "DELETE", "")
	assert.Nil(t, cors())
}

// TestHandleDeleteBucket tests the DELETE /buckets/{bucket} endpoint
func TestHandleDeleteBucket(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	tenantID := "delete-test-tenant"
	require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{
		ID:              tenantID,
		Name:            "Delete Test Tenant",
		Status:          "active",
		MaxStorageBytes: 1000000000,
		MaxBuckets:      100,
		MaxAccessKeys:   10,
	}))
	user.TenantID = tenantID
	require.NoError(t, server.bucketManager.CreateBucket(ctx, tenantID, "delete-test-bucket", user.ID))

	// Delete the bucket
	deleteReq := httptest.NewRequest("DELETE", "/api/v1/buckets/delete-test-bucket", nil)
	ctxWithUser := context.WithValue(deleteReq.Context(), "user", user)
	ctxWithUser = auth.WithPolicySet(ctxWithUser, &auth.PolicySet{
		UserID:   user.ID,
		TenantID: user.TenantID,
		Documents: []string{
			`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:DeleteBucket","Resource":"arn:aws:s3:::delete-test-bucket"}]}`,
		},
		Actions: []string{auth.ActionDeleteBucket},
	})
	deleteReq = deleteReq.WithContext(ctxWithUser)

	// Set mux vars for path parameters
	deleteReq = mux.SetURLVars(deleteReq, map[string]string{"bucket": "delete-test-bucket"})

	deleteRR := httptest.NewRecorder()
	server.handleDeleteBucket(deleteRR, deleteReq)

	// Check status code - delete returns 204 No Content
	assert.Equal(t, http.StatusNoContent, deleteRR.Code)
}

// A forced delete keeps a bucket whose objects COMPLIANCE protects, even
// without the bucket's Object Lock setting, as a store rebuilt from the files
// has it.
func TestAForcedDeleteKeepsCompliantObjectsWithoutTheBucketSetting(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()
	ctx := context.Background()
	user, err := server.authManager.ValidateJWT(ctx, getAdminToken(t, server))
	require.NoError(t, err)
	const name = "forced-locked"
	require.NoError(t, server.bucketManager.CreateBucket(ctx, "", name, user.ID))
	require.NoError(t, server.bucketManager.SetObjectLockConfig(ctx, "", name, &bucket.ObjectLockConfig{ObjectLockEnabled: true}))
	headers := http.Header{}
	headers.Set("x-amz-object-lock-mode", "COMPLIANCE")
	headers.Set("x-amz-object-lock-retain-until-date", time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	_, err = server.objectManager.PutObject(ctx, name, "kept", bytes.NewReader([]byte("kept")), headers)
	require.NoError(t, err)
	stored, err := server.metadataStore.GetBucket(ctx, "", name)
	require.NoError(t, err)
	stored.ObjectLock = nil
	require.NoError(t, server.metadataStore.UpdateBucket(ctx, stored))

	req := httptest.NewRequest("DELETE", "/api/v1/buckets/"+name+"?force=true", nil)
	rctx := context.WithValue(req.Context(), "user", user)
	rctx = auth.WithPolicySet(rctx, &auth.PolicySet{
		UserID:    user.ID,
		Documents: []string{`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:DeleteBucket","Resource":"arn:aws:s3:::` + name + `"}]}`},
		Actions:   []string{auth.ActionDeleteBucket},
	})
	req = mux.SetURLVars(req.WithContext(rctx), map[string]string{"bucket": name})
	rr := httptest.NewRecorder()
	server.handleDeleteBucket(rr, req)

	assert.Equal(t, http.StatusConflict, rr.Code, rr.Body.String())
	_, err = server.objectManager.GetObjectMetadata(ctx, name, "kept")
	assert.NoError(t, err, "the protected object is still there")
}

// TestHandleListSettings tests the GET /settings endpoint
func TestHandleListSettings(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// List settings
	req := httptest.NewRequest("GET", "/api/v1/settings", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleListSettings(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

func TestHandleListSettingsUsesTenantForAdminScope(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	globalAdmin := &auth.User{
		ID:       "global-admin-reordered-roles",
		Username: "global-admin-reordered-roles",
		Roles:    []string{"user", "admin"},
	}
	req := httptest.NewRequest("GET", "/api/v1/settings", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", globalAdmin))
	rr := httptest.NewRecorder()
	server.handleListSettings(rr, req)
	assert.Equal(t, http.StatusOK, rr.Code)

	tenantAdmin := &auth.User{
		ID:       "tenant-admin-reordered-roles",
		Username: "tenant-admin-reordered-roles",
		TenantID: "tenant-a",
		Roles:    []string{"user", "admin"},
	}
	req = httptest.NewRequest("GET", "/api/v1/settings", nil)
	req = req.WithContext(context.WithValue(req.Context(), "user", tenantAdmin))
	rr = httptest.NewRecorder()
	server.handleListSettings(rr, req)
	assert.Equal(t, http.StatusForbidden, rr.Code)
}

// TestHandleListAuditLogs tests the GET /audit-logs endpoint
func TestHandleListAuditLogs(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()

	ctx := context.Background()

	// Get a valid admin token and validate it
	token := getAdminToken(t, server)
	user, err := server.authManager.ValidateJWT(ctx, token)
	require.NoError(t, err)
	require.NotNil(t, user)

	// List audit logs
	req := httptest.NewRequest("GET", "/api/v1/audit-logs", nil)
	ctxWithUser := context.WithValue(req.Context(), "user", user)
	req = req.WithContext(ctxWithUser)

	rr := httptest.NewRecorder()
	server.handleListAuditLogs(rr, req)

	// Check status code
	assert.Equal(t, http.StatusOK, rr.Code)

	// Check response
	var response APIResponse
	err = json.NewDecoder(rr.Body).Decode(&response)
	assert.NoError(t, err)
	assert.True(t, response.Success)
}

// A forced delete of a tenant is bound as one of its buckets is: while any of
// its objects is under COMPLIANCE retention or a legal hold, nothing of the
// tenant is deleted. Once the hold is released, the tenant goes.
func TestAForcedTenantDeleteKeepsProtectedObjects(t *testing.T) {
	server, _, cleanup := setupTestServer(t)
	defer cleanup()
	ctx := context.Background()
	admin, err := server.authManager.ValidateJWT(ctx, getAdminToken(t, server))
	require.NoError(t, err)

	put := func(tenantID, name, key string, headers http.Header) {
		t.Helper()
		require.NoError(t, server.bucketManager.CreateBucket(ctx, tenantID, name, ""))
		if headers.Get("x-amz-object-lock-mode") != "" || headers.Get("x-amz-object-lock-legal-hold") != "" {
			require.NoError(t, server.bucketManager.SetObjectLockConfig(ctx, tenantID, name, &bucket.ObjectLockConfig{ObjectLockEnabled: true}))
		}
		_, err := server.objectManager.PutObject(ctx, tenantID+"/"+name, key, bytes.NewReader([]byte("data")), headers)
		require.NoError(t, err)
	}
	deleteTenant := func(id string) int {
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/tenants/"+id+"?force=true", nil)
		req = mux.SetURLVars(req.WithContext(context.WithValue(req.Context(), "user", admin)), map[string]string{"tenant": id})
		rr := httptest.NewRecorder()
		server.handleDeleteTenant(rr, req)
		return rr.Code
	}
	stillThere := func(tenantID, name, key string) bool {
		_, err := server.objectManager.GetObjectMetadata(ctx, tenantID+"/"+name, key)
		return err == nil
	}

	for _, id := range []string{"worm", "held"} {
		require.NoError(t, server.authManager.CreateTenant(ctx, &auth.Tenant{ID: id, Name: id, Status: "active"}))
	}
	compliance := http.Header{}
	compliance.Set("x-amz-object-lock-mode", "COMPLIANCE")
	compliance.Set("x-amz-object-lock-retain-until-date", time.Now().Add(24*time.Hour).UTC().Format(time.RFC3339))
	put("worm", "worm-free", "plain", http.Header{})
	put("worm", "worm-locked", "kept", compliance)
	hold := http.Header{}
	hold.Set("x-amz-object-lock-legal-hold", "ON")
	put("held", "held-bucket", "kept", hold)

	assert.Equal(t, http.StatusConflict, deleteTenant("worm"), "COMPLIANCE retention")
	assert.True(t, stillThere("worm", "worm-locked", "kept"), "the protected object is kept")
	assert.True(t, stillThere("worm", "worm-free", "plain"), "and nothing else of the tenant is deleted")

	assert.Equal(t, http.StatusConflict, deleteTenant("held"), "a legal hold")
	assert.True(t, stillThere("held", "held-bucket", "kept"))
	require.NoError(t, server.objectManager.SetObjectLegalHold(ctx, "held/held-bucket", "kept", &object.LegalHoldConfig{Status: "OFF"}))
	assert.Equal(t, http.StatusNoContent, deleteTenant("held"), "the hold released")
	assert.False(t, stillThere("held", "held-bucket", "kept"))
}
