package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maxiofs/maxiofs/internal/audit"
	"github.com/maxiofs/maxiofs/internal/bgwork"
	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/sirupsen/logrus"
	"golang.org/x/crypto/pbkdf2"
)

// Manager defines the interface for authentication and authorization
type Manager interface {
	// Authentication
	ValidateCredentials(ctx context.Context, accessKey, secretKey string) (*User, error)
	ValidateConsoleCredentials(ctx context.Context, username, password string) (*User, error)
	ValidateJWT(ctx context.Context, token string) (*User, error)
	GenerateJWT(ctx context.Context, user *User) (string, error)
	GenerateTokenPair(ctx context.Context, user *User) (*TokenPair, error)
	// Console sessions: a sign-in, its renewals and its end.
	StartSession(ctx context.Context, user *User, origin *ConsoleSession) (*TokenPair, error)
	StartTwoFactorSession(ctx context.Context, user *User, origin *ConsoleSession) (string, error)
	CompleteTwoFactorSession(ctx context.Context, user *User, twoFactorToken string) (*TokenPair, error)
	RefreshSession(ctx context.Context, refreshToken string) (*User, *ConsoleSession, error)
	ContinueSession(ctx context.Context, user *User, session *ConsoleSession) (*TokenPair, error)
	RevokeSession(ctx context.Context, id, reason string) error
	EndSession(ctx context.Context, token, reason string) error
	RevokeIdPSessions(ctx context.Context, providerID, subject, idpSession, reason string) (int, error)
	RevokeUserSessions(ctx context.Context, userID, reason string) (int, error)
	// AccountActive reports whether a user may sign in or authenticate: it is
	// active and so is its tenant.
	AccountActive(ctx context.Context, user *User) bool
	// TenantActive reports whether a tenant is active: nothing of an inactive
	// one is served, and none of its users authenticates.
	TenantActive(ctx context.Context, tenantID string) bool
	// TenantName is a tenant's name, "" for none: what a bucket policy names
	// its account by.
	TenantName(ctx context.Context, tenantID string) string
	ApplyPeerSessions(ctx context.Context, sessions []*ConsoleSession) error
	SetSessionsChangedCallback(cb func())
	SetSessionNode(node func(ctx context.Context) string)
	SessionIDOf(token string) string
	GenerateDownloadToken(ctx context.Context, user *User, resource string) (string, error)
	ValidateDownloadToken(ctx context.Context, token, resource string) (*User, error)
	ValidateRefreshToken(ctx context.Context, token string) (*User, error)
	GenerateTwoFactorToken(ctx context.Context, user *User) (string, error)
	ValidateTwoFactorToken(ctx context.Context, token string) (*User, error)

	// S3 Signature validation
	ValidateS3Signature(ctx context.Context, r *http.Request) (*User, error)
	ValidateS3SignatureV4(ctx context.Context, r *http.Request) (*User, error)
	ValidateS3SignatureV2(ctx context.Context, r *http.Request) (*User, error)

	// Authorization

	// User management
	CreateUser(ctx context.Context, user *User) error
	UpdateUser(ctx context.Context, user *User) error
	FindUserByExternalID(ctx context.Context, externalID, authProvider string) (*User, error)
	UpdateUserPreferences(ctx context.Context, userID, themePreference, languagePreference string) error
	DeleteUser(ctx context.Context, userID string) error
	GetUser(ctx context.Context, accessKey string) (*User, error)
	// GetUserByUsername is the user a sign-in names; its ID may be another.
	GetUserByUsername(ctx context.Context, username string) (*User, error)
	ListUsers(ctx context.Context) ([]User, error)

	// Access key management
	GenerateAccessKey(ctx context.Context, userID string) (*AccessKey, error)
	GetAccessKey(ctx context.Context, accessKeyID string) (*AccessKey, error)
	RevokeAccessKey(ctx context.Context, accessKey string) error
	// SetAccessKeyStatus turns a key on (active) or off (inactive).
	SetAccessKeyStatus(ctx context.Context, accessKeyID, status string) error
	ListAccessKeys(ctx context.Context, userID string) ([]AccessKey, error)

	// STS temporary credentials — see docs/reference/security.md, "Temporary Credentials (STS)"
	IssueSTSSession(ctx context.Context, userID string, durationSeconds int, sessionPolicy string) (*STSSession, error)
	ResolveSTSSessionSecret(ctx context.Context, tempAccessKeyID, sessionToken string) (*User, string, error)
	AuthorizeSTSRequest(ctx context.Context, tempAccessKeyID, sessionToken string, r *http.Request) (*User, error)
	RevokeSTSSession(ctx context.Context, tempAccessKeyID, requestingUserID string, isAdmin bool) error
	ListSTSSessions(ctx context.Context, userID string) ([]*STSSession, error)
	ListAllSTSSessions(ctx context.Context) ([]*STSSession, error)
	SweepExpiredSTSSessions(ctx context.Context) (int64, error)

	// Tenant management
	CreateTenant(ctx context.Context, tenant *Tenant) error
	GetTenant(ctx context.Context, tenantID string) (*Tenant, error)
	GetTenantByName(ctx context.Context, name string) (*Tenant, error)
	ListTenants(ctx context.Context) ([]*Tenant, error)
	UpdateTenant(ctx context.Context, tenant *Tenant) error
	DeleteTenant(ctx context.Context, tenantID string) error
	ListTenantUsers(ctx context.Context, tenantID string) ([]*User, error)
	IncrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
	DecrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error
	CheckTenantStorageQuota(ctx context.Context, tenantID string, additionalBytes int64) error

	// Bucket permission management
	GrantBucketAccess(ctx context.Context, bucketName, userID, tenantID, permissionLevel, grantedBy string, expiresAt int64) error
	GrantGroupBucketAccess(ctx context.Context, bucketName, groupID, permissionLevel, grantedBy string, expiresAt int64) error
	RevokeBucketAccess(ctx context.Context, bucketName, userID, tenantID string) error
	RevokeGroupBucketAccess(ctx context.Context, bucketName, groupID string) error
	CheckBucketAccess(ctx context.Context, bucketName, userID string) (bool, string, error)
	ListBucketPermissions(ctx context.Context, bucketName string) ([]*BucketPermission, error)
	ListUserBucketPermissions(ctx context.Context, userID string) ([]*BucketPermission, error)

	// Group management
	CreateGroup(ctx context.Context, group *Group) error
	GetGroup(ctx context.Context, groupID string) (*Group, error)
	GetGroupByName(ctx context.Context, name, tenantID string) (*Group, error)
	UpdateGroup(ctx context.Context, group *Group) error
	DeleteGroup(ctx context.Context, groupID string) error
	ListGroups(ctx context.Context, tenantID string) ([]*Group, error)
	ListAllGroups(ctx context.Context) ([]*Group, error)
	AddGroupMember(ctx context.Context, groupID, userID, addedBy string) error
	RemoveGroupMember(ctx context.Context, groupID, userID string) error
	ListGroupMembers(ctx context.Context, groupID string) ([]*GroupMember, error)
	ListUserGroups(ctx context.Context, userID string) ([]*Group, error)

	// HTTP Middleware
	Middleware() func(http.Handler) http.Handler

	// Account lockout management
	CheckRateLimit(ip string) bool
	IsAccountLocked(ctx context.Context, userID string) (bool, int64, error)
	LockAccount(ctx context.Context, userID string) error
	UnlockAccount(ctx context.Context, adminUserID, targetUserID string) error
	RecordFailedLogin(ctx context.Context, userID, ip string) error
	RecordSuccessfulLogin(ctx context.Context, userID string) error
	SetUserLockedCallback(callback func(*User))
	SetUsersChangedCallback(callback func())
	SetStorageQuotaAlertCallback(callback func(tenantID string, currentBytes, maxBytes int64))

	// Two-Factor Authentication
	Setup2FA(ctx context.Context, userID string) (*TOTPSetup, error)
	Enable2FA(ctx context.Context, userID, code string, secret string) ([]string, error)
	Disable2FA(ctx context.Context, userID, requestingUserID string, isGlobalAdmin bool) error
	Verify2FACode(ctx context.Context, userID, code string) (bool, error)
	RegenerateBackupCodes(ctx context.Context, userID string) ([]string, error)
	Get2FAStatus(ctx context.Context, userID string) (bool, int64, error)

	// Capability management
	HasCapability(ctx context.Context, userID string, roles []string, capability string) (bool, error)

	// Health check
	IsReady() bool

	// Database access (for sharing with other managers)
	GetDB() interface{}
}

// User represents a user in the system
type User struct {
	ID          string            `json:"id"`
	Username    string            `json:"username,omitempty"` // For console login
	Password    string            `json:"password,omitempty"` // Hashed password for console login
	DisplayName string            `json:"display_name"`
	Email       string            `json:"email,omitempty"`
	Status      string            `json:"status"`              // active, inactive, suspended
	TenantID    string            `json:"tenant_id,omitempty"` // NEW: Tenant assignment
	Roles       []string          `json:"roles"`
	Policies    []string          `json:"policies"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	CreatedAt   int64             `json:"created_at"`
	UpdatedAt   int64             `json:"updated_at"`

	// Two-Factor Authentication fields
	TwoFactorEnabled bool     `json:"two_factor_enabled"`
	TwoFactorSecret  string   `json:"-"` // NEVER return in JSON - encrypted in DB
	TwoFactorSetupAt int64    `json:"two_factor_setup_at,omitempty"`
	BackupCodes      []string `json:"-"` // NEVER return in JSON - hashed in DB
	BackupCodesUsed  []string `json:"-"` // Track used backup codes

	// Set by an administrator who handed out a password; cleared as soon as the
	// user replaces it. While it is set the console is read-only for that user.
	MustChangePassword bool `json:"must_change_password,omitempty"`

	// Account lockout fields
	FailedLoginAttempts int   `json:"failed_login_attempts,omitempty"`
	LastFailedLogin     int64 `json:"last_failed_login,omitempty"`
	LockedUntil         int64 `json:"locked_until,omitempty"`

	// User preferences
	ThemePreference    string `json:"themePreference,omitempty"`    // 'light', 'dark', 'system'
	LanguagePreference string `json:"languagePreference,omitempty"` // 'en', 'es', etc.

	// Identity provider fields
	AuthProvider string `json:"authProvider,omitempty"` // "local" | "ldap:{provider-id}" | "oauth:{provider-id}"
	ExternalID   string `json:"externalId,omitempty"`   // LDAP DN or OAuth email/sub
}

// Tenant represents an organizational unit for multi-tenancy
type Tenant struct {
	ID                      string            `json:"id"`
	Name                    string            `json:"name"`
	DisplayName             string            `json:"display_name"`
	Description             string            `json:"description"`
	Status                  string            `json:"status"` // active, inactive
	MaxAccessKeys           int64             `json:"max_access_keys"`
	CurrentAccessKeys       int64             `json:"current_access_keys"` // Calculated in real-time
	MaxStorageBytes         int64             `json:"max_storage_bytes"`
	CurrentStorageBytes     int64             `json:"current_storage_bytes"` // Calculated in real-time
	MaxBandwidthBytesPerSec int64             `json:"max_bandwidth_bytes_per_sec"`
	MaxBuckets              int64             `json:"max_buckets"`
	CurrentBuckets          int64             `json:"current_buckets"` // Incremented/decremented on create/delete
	Metadata                map[string]string `json:"metadata,omitempty"`
	CreatedAt               int64             `json:"created_at"`
	UpdatedAt               int64             `json:"updated_at"`
}

// BucketPermission represents access permissions for a bucket
type BucketPermission struct {
	ID              string `json:"id"`
	BucketName      string `json:"bucketName"`
	BucketTenantID  string `json:"bucketTenantId,omitempty"`
	UserID          string `json:"userId,omitempty"`
	TenantID        string `json:"tenantId,omitempty"`
	GroupID         string `json:"groupId,omitempty"`
	PermissionLevel string `json:"permissionLevel"` // read, write, admin
	GrantedBy       string `json:"grantedBy"`
	GrantedAt       int64  `json:"grantedAt"`
	ExpiresAt       int64  `json:"expiresAt,omitempty"`
}

// Group represents a named collection of users for permission management
type Group struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Description string `json:"description"`
	TenantID    string `json:"tenantId,omitempty"`
	MemberCount int    `json:"memberCount,omitempty"`
	CreatedAt   int64  `json:"createdAt"`
	UpdatedAt   int64  `json:"updatedAt"`
}

// GroupMember represents a user's membership in a group
type GroupMember struct {
	GroupID  string `json:"groupId"`
	UserID   string `json:"userId"`
	Username string `json:"username,omitempty"`
	Email    string `json:"email,omitempty"`
	AddedAt  int64  `json:"addedAt"`
	AddedBy  string `json:"addedBy"`
}

// AccessKey represents an access key pair
type AccessKey struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	UserID          string `json:"user_id"`
	Status          string `json:"status"` // active, inactive
	CreatedAt       int64  `json:"created_at"`
	LastUsed        int64  `json:"last_used,omitempty"`
}

// authManager implements the Manager interface
type authManager struct {
	config      config.AuthConfig
	jwtSecretMu sync.RWMutex // protects config.JWTSecret for concurrent reads/writes
	storageKey  atomic.Pointer[derivedKey]
	// encryptionSecret is the server's encryption secret, which tokens are
	// signed with a key of.
	encryptionSecret          atomic.Pointer[func() string]
	store                     *SQLiteStore
	rateLimiter               *LoginRateLimiter
	auditManager              *audit.Manager
	userLockedCallback        func(*User)
	authObserver              func(method string, success bool, reason string)
	usersChangedCallback      func()
	storageQuotaAlertCallback func(tenantID string, currentBytes, maxBytes int64)
	settingsManager           SettingsManager
	// revokedSessions holds the console sessions ended before they expire,
	// by ID, with when they expire.
	revokedSessions         sync.Map
	sessionsChangedCallback func()
	sessionNode             func(ctx context.Context) string
	// cache keeps what signed requests read from the auth tables.
	cache authCache
	// tenantNames keeps each tenant's name by its ID: a name never changes.
	tenantNames sync.Map
	bgwork.Worker
	closeOnce sync.Once
	closeErr  error
}

// SettingsManager interface for retrieving system settings
type SettingsManager interface {
	GetInt(key string) (int, error)
	GetBool(key string) (bool, error)
}

// NewManager creates a new authentication manager with SQLite backend
func NewManager(cfg config.AuthConfig, dataDir string) Manager {
	// Initialize SQLite store
	store, err := NewSQLiteStore(dataDir)
	if err != nil {
		logrus.WithError(err).Fatal("Failed to initialize SQLite auth store")
	}

	// Create rate limiter: max 5 attempts per 60 seconds (1 minute)
	rateLimiter := NewLoginRateLimiter(5, 60)

	manager := &authManager{
		config:      cfg,
		store:       store,
		rateLimiter: rateLimiter,
	}
	if err := manager.LoadRevokedSessions(); err != nil {
		logrus.WithError(err).Warn("Failed to read the ended console sessions")
	}

	// Resolve JWT secret: explicit config > persisted DB value > auto-generated (save to DB)
	manager.resolveJWTSecret()

	// Create default admin user if not exists (without access keys)
	_, err = store.GetUserByUsername("admin")
	if err != nil {
		now := time.Now().Unix()
		adminUser := &User{
			ID:          "admin",
			Username:    "admin",
			Password:    "admin",
			DisplayName: "Administrator",
			Email:       "admin@maxiofs.local",
			Status:      UserStatusActive,
			Roles:       []string{"admin"},
			CreatedAt:   now,
			UpdatedAt:   now,
		}

		if err := store.CreateUser(adminUser); err != nil {
			logrus.WithError(err).Error("Failed to create default admin user")
		} else {
			logrus.Info("✅ Created default admin user — username: admin / password: admin")
			logrus.Warn("⚠️  Change the admin password immediately via the web console or API")
		}
	}

	return manager
}

// resolveJWTSecret resolves the JWT secret using priority:
func (am *authManager) resolveJWTSecret() {
	dbSecret, err := am.loadJWTSecretFromDB()
	if err != nil {
		logrus.WithError(err).Debug("No JWT secret found in database")
	}

	if !am.config.JWTSecretAutoGenerated && am.config.JWTSecret != "" {
		// Explicit config value — use it and update DB if different
		if dbSecret != am.config.JWTSecret {
			if err := am.saveJWTSecretToDB(am.config.JWTSecret); err != nil {
				logrus.WithError(err).Error("Failed to persist explicit JWT secret to database")
			} else {
				logrus.Info("JWT secret from config persisted to database")
			}
		}
		logrus.Info("Using explicitly configured JWT secret")
		return
	}

	if dbSecret != "" {
		// Auto-generated config value but DB has a persisted value — use DB value
		am.config.JWTSecret = dbSecret
		logrus.Info("Using persisted JWT secret from database (session continuity across restarts)")
		return
	}

	// No DB value — save the current (auto-generated) value to DB
	if am.config.JWTSecret != "" {
		if err := am.saveJWTSecretToDB(am.config.JWTSecret); err != nil {
			logrus.WithError(err).Error("Failed to persist auto-generated JWT secret to database")
		} else {
			logrus.Info("Auto-generated JWT secret persisted to database for restart continuity")
		}
	}
}

// loadJWTSecretFromDB reads the JWT secret from the system_settings table
func (am *authManager) loadJWTSecretFromDB() (string, error) {
	var value string
	err := am.store.db.QueryRow(
		`SELECT value FROM system_settings WHERE key = ?`, "jwt_secret",
	).Scan(&value)
	if err != nil {
		return "", err
	}
	return value, nil
}

// saveJWTSecretToDB writes the JWT secret to the system_settings table
func (am *authManager) saveJWTSecretToDB(secret string) error {
	now := time.Now().Unix()
	_, err := am.store.db.Exec(`
		INSERT INTO system_settings (key, value, type, category, description, editable, created_at, updated_at)
		VALUES (?, ?, 'string', 'security', 'JWT signing secret for session tokens', 0, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = ?, updated_at = ?
	`, "jwt_secret", secret, now, now, secret, now)
	return err
}

// SetJWTSecret updates the JWT secret at runtime (e.g., after cluster join)
// and persists it to the database
func (am *authManager) SetJWTSecret(secret string) {
	am.jwtSecretMu.Lock()
	am.config.JWTSecret = secret
	am.config.JWTSecretAutoGenerated = false
	am.jwtSecretMu.Unlock()
	if err := am.saveJWTSecretToDB(secret); err != nil {
		logrus.WithError(err).Error("Failed to persist JWT secret to database after SetJWTSecret")
	} else {
		logrus.Info("JWT secret updated and persisted to database")
	}
}

// SetEncryptionSecret gives the server's encryption secret, random and the
// cluster's: tokens are signed with a key of it and of the JWT secret.
func (am *authManager) SetEncryptionSecret(secret func() string) {
	am.encryptionSecret.Store(&secret)
}

// signingKey is the key tokens are signed with. The JWT secret alone signs
// none: every server that left jwt_secret empty shared it.
func (am *authManager) signingKey() []byte {
	am.jwtSecretMu.RLock()
	jwtSecret := am.config.JWTSecret
	am.jwtSecretMu.RUnlock()
	secret := am.encryptionSecret.Load()
	if secret == nil {
		return []byte(jwtSecret)
	}
	mac := hmac.New(sha256.New, []byte((*secret)()))
	mac.Write([]byte("maxiofs session tokens\x00" + jwtSecret))
	return mac.Sum(nil)
}

// administratorWithoutAuth answers who the caller is when authentication is
// turned off. It is a real row, not a made-up identity: everything downstream
// reads the user back from the database — 2FA status, policies, keys — and a
// user that exists nowhere fails all of it.
func (am *authManager) administratorWithoutAuth() (*User, error) {
	user, err := am.store.GetUserByUsername("admin")
	if err != nil {
		return nil, fmt.Errorf("authentication is disabled and the admin user is missing: %w", err)
	}
	return user, nil
}

// ValidateCredentials validates access/secret key credentials (S3 API)
func (am *authManager) ValidateCredentials(ctx context.Context, accessKey, secretKey string) (*User, error) {
	if !am.config.EnableAuth {
		return am.administratorWithoutAuth()
	}

	// Get access key from database (GetAccessKey decrypts the stored secret)
	key, err := am.GetAccessKey(ctx, accessKey)
	if err != nil {
		return nil, ErrInvalidCredentials
	}

	// Validate secret key using constant-time comparison to prevent timing attacks
	if subtle.ConstantTimeCompare([]byte(key.SecretAccessKey), []byte(secretKey)) != 1 {
		return nil, ErrInvalidCredentials
	}

	// Check key status
	if key.Status != AccessKeyStatusActive {
		return nil, ErrInvalidCredentials
	}

	// Get user associated with this key
	user, err := am.store.GetUserByID(key.UserID)
	if err != nil {
		return nil, ErrUserNotFound
	}

	// Check user status
	if !am.AccountActive(ctx, user) {
		return nil, ErrInvalidCredentials
	}

	// Update last used timestamp
	am.store.UpdateAccessKeyLastUsed(accessKey, time.Now().Unix())

	return user, nil
}

// ValidateConsoleCredentials validates username/password for console login
func (am *authManager) ValidateConsoleCredentials(ctx context.Context, username, password string) (*User, error) {
	if !am.config.EnableAuth {
		return am.administratorWithoutAuth()
	}

	// Get user by username from database
	user, err := am.store.GetUserByUsername(username)
	if err != nil {
		return nil, ErrInvalidCredentials
	}
	if !am.AccountActive(ctx, user) {
		return nil, ErrInvalidCredentials
	}
	if err := externalSignInRefusal(user); err != nil {
		return nil, err
	}
	if !am.passwordMatches(user, password) {
		return nil, ErrInvalidCredentials
	}
	return user, nil
}

// externalSignInRefusal refuses a password to an account of an identity
// provider: an SSO account is told to use its button; an LDAP one, which the
// IDP manager signs in, gets nothing more.
func externalSignInRefusal(user *User) error {
	switch {
	case strings.HasPrefix(user.AuthProvider, "oauth:"):
		return fmt.Errorf("this account uses SSO. Please use the SSO login button")
	case strings.HasPrefix(user.AuthProvider, "ldap:"):
		return ErrInvalidCredentials
	}
	return nil
}

// passwordMatches reports whether password is user's. A password still
// stored as a legacy SHA256 hash is moved to bcrypt once it matches.
func (am *authManager) passwordMatches(user *User, password string) bool {
	if VerifyPassword(password, user.Password) {
		return true
	}
	if user.Password != hashPasswordSHA256(password) {
		return false
	}
	newHash, err := HashPassword(password)
	if err != nil {
		logrus.WithError(err).Error("Failed to migrate password to bcrypt")
		return true
	}
	if err := am.store.UpdateUserPassword(user.ID, newHash); err != nil {
		logrus.WithError(err).Error("Failed to update password hash in database")
		return true
	}
	logrus.WithField("user_id", user.ID).Info("Successfully migrated user password to bcrypt")
	return true
}

// hashPasswordSHA256 creates a SHA256 hash (legacy - for migration only).
// Do NOT use for new passwords — use bcrypt via SQLiteStore.CreateUser instead.
func hashPasswordSHA256(password string) string {
	h := sha256.New()
	h.Write([]byte(password))
	return hex.EncodeToString(h.Sum(nil))
}

// parseToken checks a token's signature and expiry and returns its claims.
func (am *authManager) parseToken(token string) (*JWTClaims, error) {
	if token == "" {
		return nil, ErrInvalidToken
	}

	key := am.signingKey()
	claims := &JWTClaims{}
	if _, err := jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (interface{}, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", t.Header["alg"])
		}
		return key, nil
	}); err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return nil, ErrTokenExpired
		}
		return nil, ErrInvalidToken
	}
	return claims, nil
}

// ValidateJWT validates a JWT access token. Tokens of any other type are
// rejected with ErrInvalidToken: they are not API credentials.
func (am *authManager) ValidateJWT(ctx context.Context, token string) (*User, error) {
	claims, err := am.parseToken(token)
	if err != nil {
		return nil, err
	}

	if claims.TokenType != TokenTypeAccess {
		return nil, ErrInvalidToken
	}
	if am.sessionRevoked(claims.SessionID) {
		return nil, ErrSessionEnded
	}

	// Get user by username (AccessKey in claims is username for console users)
	user, err := am.userOfToken(claims)
	if err != nil {
		return nil, err
	}

	if !am.AccountActive(ctx, user) {
		return nil, ErrUserInactive
	}

	return user, nil
}

// userOfToken is the user a token was issued to: the user of its username,
// while it is the same user. A username given to a new user after a deletion
// does not hand it the tokens of the one before.
func (am *authManager) userOfToken(claims *JWTClaims) (*User, error) {
	user, err := am.store.GetUserByUsername(claims.AccessKey)
	if err != nil {
		return nil, err
	}
	if user.ID != claims.UserID {
		return nil, ErrInvalidToken
	}
	return user, nil
}

// generateToken is the shared JWT-signing helper. ttlSeconds is the token
// lifetime.
func (am *authManager) generateToken(user *User, tokenType string, ttlSeconds int) (string, error) {
	return am.generateSessionToken(user, tokenType, ttlSeconds, "")
}

// generateSessionToken is generateToken for a token of the console session
// sessionID.
func (am *authManager) generateSessionToken(user *User, tokenType string, ttlSeconds int, sessionID string) (string, error) {
	accessKey := user.Username
	if accessKey == "" {
		return "", fmt.Errorf("user has no username")
	}

	now := time.Now()
	claims := JWTClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "maxiofs",
			Subject:   user.ID,
			Audience:  jwt.ClaimStrings{"maxiofs-api"},
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Duration(ttlSeconds) * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
		},
		UserID:    user.ID,
		TenantID:  user.TenantID,
		AccessKey: accessKey,
		Roles:     user.Roles,
		TokenType: tokenType,
		SessionID: sessionID,
	}

	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return t.SignedString(am.signingKey())
}

// GenerateDownloadToken mints a token that fetches exactly one object.
func (am *authManager) GenerateDownloadToken(ctx context.Context, user *User, resource string) (string, error) {
	if user == nil {
		return "", ErrUserNotFound
	}
	if resource == "" {
		return "", fmt.Errorf("a download token must name the object it is for")
	}

	accessKey := user.Username
	if accessKey == "" {
		return "", fmt.Errorf("user has no username")
	}

	now := time.Now()
	claims := JWTClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:    "maxiofs",
			Subject:   user.ID,
			Audience:  jwt.ClaimStrings{"maxiofs-api"},
			ExpiresAt: jwt.NewNumericDate(now.Add(DownloadTokenTTL * time.Second)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
		},
		UserID:    user.ID,
		TenantID:  user.TenantID,
		AccessKey: accessKey,
		Roles:     user.Roles,
		TokenType: TokenTypeDownload,
		Resource:  resource,
	}

	t := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return t.SignedString(am.signingKey())
}

// ValidateDownloadToken resolves the user a download token was minted for,
// when the token is one and names this exact resource. Every refusal is the
// same error, so a caller learns nothing of which objects exist.
func (am *authManager) ValidateDownloadToken(ctx context.Context, token, resource string) (*User, error) {
	if resource == "" {
		return nil, ErrInvalidToken
	}

	claims, err := am.parseToken(token)
	if err != nil {
		return nil, err
	}

	if claims.TokenType != TokenTypeDownload {
		return nil, ErrInvalidToken
	}
	// Constant time: the resource is attacker-supplied on one side.
	if subtle.ConstantTimeCompare([]byte(claims.Resource), []byte(resource)) != 1 {
		return nil, ErrInvalidToken
	}

	user, err := am.userOfToken(claims)
	if err != nil {
		return nil, ErrInvalidToken
	}
	if !am.AccountActive(ctx, user) {
		return nil, ErrUserInactive
	}
	return user, nil
}

// GenerateJWT generates a single long-lived access token using session_timeout.
// Kept for backward compatibility with OAuth redirect flows; new code should
// prefer GenerateTokenPair.
func (am *authManager) GenerateJWT(ctx context.Context, user *User) (string, error) {
	sessionTimeout := 86400
	if am.settingsManager != nil {
		if v, err := am.settingsManager.GetInt("security.session_timeout"); err == nil && v > 0 {
			sessionTimeout = v
		}
	}
	return am.generateToken(user, TokenTypeAccess, sessionTimeout)
}

// GenerateTokenPair issues a short-lived access token and a sliding-window
func (am *authManager) GenerateTokenPair(ctx context.Context, user *User) (*TokenPair, error) {
	accessTTL := 900 // 15 min default
	if am.settingsManager != nil {
		if v, err := am.settingsManager.GetInt("security.access_token_lifetime"); err == nil && v > 0 {
			accessTTL = v
		}
	}

	refreshTTL := 86400 // 24 h default
	if am.settingsManager != nil {
		if v, err := am.settingsManager.GetInt("security.session_timeout"); err == nil && v > 0 {
			refreshTTL = v
		}
	}

	accessToken, err := am.generateToken(user, TokenTypeAccess, accessTTL)
	if err != nil {
		return nil, err
	}

	refreshToken, err := am.generateToken(user, TokenTypeRefresh, refreshTTL)
	if err != nil {
		return nil, err
	}

	return &TokenPair{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresIn:    accessTTL,
		TokenType:    "Bearer",
	}, nil
}

// ValidateRefreshToken parses and validates a refresh token.
// Returns ErrInvalidToken if the token is an access token or malformed,
// and ErrTokenExpired if it has passed its expiry.
func (am *authManager) ValidateRefreshToken(ctx context.Context, token string) (*User, error) {
	claims, err := am.parseToken(token)
	if err != nil {
		return nil, err
	}

	// Must be a refresh token — reject access tokens.
	if claims.TokenType != TokenTypeRefresh {
		return nil, ErrInvalidToken
	}

	user, err := am.userOfToken(claims)
	if err != nil {
		return nil, err
	}

	// NEW-05: reject refresh tokens for deactivated/suspended users so that
	// disabling an account immediately prevents session renewal.
	if !am.AccountActive(ctx, user) {
		return nil, ErrInvalidToken
	}

	return user, nil
}

// GenerateTwoFactorToken mints the token a sign-in with the right password gets
// when two-factor authentication is on: it stands for the password, not for a
// session.
func (am *authManager) GenerateTwoFactorToken(ctx context.Context, user *User) (string, error) {
	if user == nil {
		return "", ErrUserNotFound
	}
	return am.generateToken(user, TokenTypeTwoFactor, TwoFactorTokenTTL)
}

// ValidateTwoFactorToken resolves the user a two-factor token was minted for.
func (am *authManager) ValidateTwoFactorToken(ctx context.Context, token string) (*User, error) {
	claims, err := am.parseToken(token)
	if err != nil {
		return nil, err
	}
	if claims.TokenType != TokenTypeTwoFactor {
		return nil, ErrInvalidToken
	}

	user, err := am.userOfToken(claims)
	if err != nil {
		return nil, ErrInvalidToken
	}
	if !am.AccountActive(ctx, user) {
		return nil, ErrUserInactive
	}
	return user, nil
}

// ValidateS3Signature validates S3 request signature (auto-detect version)
func (am *authManager) ValidateS3Signature(ctx context.Context, r *http.Request) (*User, error) {
	// Auto-detect signature version and delegate to appropriate method
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		return nil, ErrMissingSignature
	}

	// The signature trace is Debug: at Info it cost a sixth of a request's CPU.
	trace := logrus.IsLevelEnabled(logrus.DebugLevel)
	if trace {
		logrus.WithField("auth_header", LoggedAuthorization(authHeader)).Debug("ValidateS3Signature called")
	}

	// Check if it's SigV4 (from Authorization header or query param)
	if strings.HasPrefix(authHeader, "AWS4-HMAC-SHA256") || r.Header.Get("X-Amz-Algorithm") == "AWS4-HMAC-SHA256" {
		if trace {
			logrus.Debug("Delegating to ValidateS3SignatureV4")
		}
		return am.ValidateS3SignatureV4(ctx, r)
	}

	// Otherwise assume SigV2
	if trace {
		logrus.Debug("Delegating to ValidateS3SignatureV2")
	}
	return am.ValidateS3SignatureV2(ctx, r)
}

// ValidateS3SignatureV4 validates AWS Signature Version 4
func (am *authManager) ValidateS3SignatureV4(ctx context.Context, r *http.Request) (*User, error) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return nil, ErrMissingSignature
	}

	// Parse Authorization header
	sig, err := am.parseS3SignatureV4(auth, r)
	if err != nil {
		logrus.WithError(err).Error("Failed to parse SigV4 header")
		return nil, err
	}
	if err := validateS3SigV4Timestamp(r); err != nil {
		return nil, err
	}

	// STS: temporary credentials resolve against sts_sessions instead of
	// access_keys and return the base user.
	if strings.HasPrefix(sig.AccessKey, STSKeyPrefix) {
		return am.validateSTSSignatureV4(r, sig)
	}

	accessKey, user, tenantActive, err := am.signerOf(ctx, sig.AccessKey)
	if accessKey == nil {
		logrus.WithField("access_key", sig.AccessKey).Warn("Access key not found")
		return nil, ErrInvalidCredentials
	}
	if accessKey.Status != AccessKeyStatusActive {
		return nil, ErrInvalidCredentials
	}

	// decrypt the stored secret before HMAC verification.
	plainSecret, decErr := am.decryptSecret(accessKey.SecretAccessKey)
	if decErr != nil {
		return nil, fmt.Errorf("failed to decrypt access key secret: %w", decErr)
	}
	accessKey.SecretAccessKey = plainSecret

	if err != nil {
		logrus.WithField("user_id", accessKey.UserID).Warn("User not found for access key")
		return nil, ErrUserNotFound
	}
	if user.Status != UserStatusActive || !tenantActive {
		return nil, ErrAccessDenied
	}

	// Verify signature
	if !am.verifyS3SignatureV4(r, sig, accessKey.SecretAccessKey) {
		return nil, ErrInvalidSignature
	}

	// Update last used
	am.store.UpdateAccessKeyLastUsed(accessKey.AccessKeyID, time.Now().Unix())

	return user, nil
}

// maxRequestSkew is how far the time a request was signed at may be from the
// server's, as AWS takes it: a request captured is good no longer.
const maxRequestSkew = 15 * time.Minute

// withinSkew refuses a signing time further than maxRequestSkew from now.
func withinSkew(t time.Time) error {
	diff := time.Since(t)
	if diff < 0 {
		diff = -diff
	}
	if diff > maxRequestSkew {
		return ErrTimestampSkew
	}
	return nil
}

func validateS3SigV4Timestamp(r *http.Request) error {
	t, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil {
		return ErrTimestampSkew
	}
	return withinSkew(t)
}

// validateS3SigV2Timestamp checks the time a SigV2 request was signed at: its
// x-amz-date, else its Date, as its string to sign takes them.
func validateS3SigV2Timestamp(r *http.Request) error {
	raw := r.Header.Get("X-Amz-Date")
	if raw == "" {
		raw = r.Header.Get("Date")
	}
	t, err := http.ParseTime(raw)
	if err != nil {
		t, err = time.Parse(time.RFC1123Z, raw)
	}
	if err != nil {
		return ErrTimestampSkew
	}
	return withinSkew(t)
}

// ValidateS3SignatureV2 validates AWS Signature Version 2
func (am *authManager) ValidateS3SignatureV2(ctx context.Context, r *http.Request) (*User, error) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		return nil, ErrMissingSignature
	}

	// Parse Authorization header for V2
	sig, err := am.parseS3SignatureV2(auth, r)
	if err != nil {
		return nil, err
	}
	if err := validateS3SigV2Timestamp(r); err != nil {
		return nil, err
	}

	// STS temporary credentials are SigV4-only, same as AWS.
	if strings.HasPrefix(sig.AccessKey, STSKeyPrefix) {
		return nil, ErrInvalidCredentials
	}

	accessKey, user, tenantActive, err := am.signerOf(ctx, sig.AccessKey)
	if accessKey == nil {
		return nil, ErrInvalidCredentials
	}
	if accessKey.Status != AccessKeyStatusActive {
		return nil, ErrInvalidCredentials
	}

	// decrypt the stored secret before HMAC verification.
	plainSecret, decErr := am.decryptSecret(accessKey.SecretAccessKey)
	if decErr != nil {
		return nil, fmt.Errorf("failed to decrypt access key secret: %w", decErr)
	}
	accessKey.SecretAccessKey = plainSecret

	if err != nil {
		return nil, ErrUserNotFound
	}
	if user.Status != UserStatusActive || !tenantActive {
		return nil, ErrAccessDenied
	}

	// Verify signature
	if !am.verifyS3SignatureV2(r, sig, accessKey.SecretAccessKey) {
		return nil, ErrInvalidSignature
	}

	// Update last used
	am.store.UpdateAccessKeyLastUsed(accessKey.AccessKeyID, time.Now().Unix())

	return user, nil
}

// User management methods
func (am *authManager) CreateUser(ctx context.Context, user *User) error {
	if user.Username == "" {
		return fmt.Errorf("username is required")
	}

	// Set timestamps
	now := time.Now().Unix()
	user.CreatedAt = now
	user.UpdatedAt = now

	// Set default status
	if user.Status == "" {
		user.Status = UserStatusActive
	}

	// Initialize metadata if nil
	if user.Metadata == nil {
		user.Metadata = make(map[string]string)
	}

	// Create user in database (password will be hashed by SQLiteStore)
	err := am.store.CreateUser(user)
	if err != nil {
		return err
	}

	// Get the user performing the action from context
	actingUser, actingUserExists := GetUserFromContext(ctx)
	actingUserID := ""
	actingUsername := "system"
	if actingUserExists {
		actingUserID = actingUser.ID
		actingUsername = actingUser.Username
	}

	// Log audit event for user created
	am.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     user.TenantID,
		UserID:       actingUserID,   // Who performed the action
		Username:     actingUsername, // Who performed the action
		EventType:    audit.EventTypeUserCreated,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   user.ID,       // The created user
		ResourceName: user.Username, // The created user
		Action:       audit.ActionCreate,
		Status:       audit.StatusSuccess,
		Details: map[string]interface{}{
			"created_user": user.Username,
			"roles":        user.Roles,
			"status":       user.Status,
		},
	})

	am.usersChanged()
	return nil
}

func (am *authManager) UpdateUser(ctx context.Context, user *User) error {
	// Update timestamp
	user.UpdatedAt = time.Now().Unix()

	// Update user in database
	err := am.store.UpdateUser(user)
	if err != nil {
		return err
	}

	// Get the user performing the action from context
	actingUser, actingUserExists := GetUserFromContext(ctx)
	actingUserID := ""
	actingUsername := "system"
	if actingUserExists {
		actingUserID = actingUser.ID
		actingUsername = actingUser.Username
	}

	// Log audit event for user updated
	am.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     user.TenantID,
		UserID:       actingUserID,
		Username:     actingUsername,
		EventType:    audit.EventTypeUserUpdated,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   user.ID,
		ResourceName: user.Username,
		Action:       audit.ActionUpdate,
		Status:       audit.StatusSuccess,
		Details: map[string]interface{}{
			"updated_user": user.Username,
			"roles":        user.Roles,
			"status":       user.Status,
		},
	})

	am.usersChanged()
	return nil
}

func (am *authManager) UpdateUserPreferences(ctx context.Context, userID, themePreference, languagePreference string) error {
	// Validate theme preference
	validThemes := map[string]bool{"light": true, "dark": true, "system": true}
	if !validThemes[themePreference] {
		return fmt.Errorf("invalid theme preference: must be 'light', 'dark', or 'system'")
	}

	// Validate language preference (basic check for non-empty)
	if languagePreference == "" {
		return fmt.Errorf("language preference cannot be empty")
	}

	// Update preferences in database
	err := am.store.UpdateUserPreferences(userID, themePreference, languagePreference)
	if err != nil {
		return err
	}

	// Get the user performing the action from context
	actingUser, actingUserExists := GetUserFromContext(ctx)
	actingUserID := ""
	actingUsername := "system"
	if actingUserExists {
		actingUserID = actingUser.ID
		actingUsername = actingUser.Username
	}

	// Log audit event for preferences updated
	am.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     "",
		UserID:       actingUserID,
		Username:     actingUsername,
		EventType:    audit.EventTypeUserUpdated,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   userID,
		ResourceName: "",
		Action:       audit.ActionUpdate,
		Status:       audit.StatusSuccess,
		Details: map[string]interface{}{
			"preferences_updated": true,
			"theme":               themePreference,
			"language":            languagePreference,
		},
	})

	am.usersChanged()
	return nil
}

func (am *authManager) DeleteUser(ctx context.Context, userID string) error {
	// The built-in admin is the last resort account: it is deactivated, never
	// deleted.
	if userID == "admin" {
		return fmt.Errorf("%w: the built-in admin user is not deleted, it can be deactivated", ErrIAMDeleteConflict)
	}

	// Get user info before deleting
	user, err := am.store.GetUserByID(userID)
	if err != nil {
		return err
	}

	// Revoke all bucket permissions granted to this user before deleting
	if bucketPerms, listErr := am.store.ListUserBucketPermissions(userID); listErr == nil {
		for _, perm := range bucketPerms {
			if revokeErr := am.store.RevokeBucketAccess(perm.BucketName, userID, ""); revokeErr != nil {
				logrus.WithError(revokeErr).
					WithField("user_id", userID).
					WithField("bucket", perm.BucketName).
					Warn("Failed to revoke bucket permission during user deletion")
			}
		}
	}

	// Soft delete user in database (also soft deletes associated access keys)
	err = am.store.DeleteUser(userID)
	if err != nil {
		return err
	}

	// Get the user performing the action from context
	actingUser, actingUserExists := GetUserFromContext(ctx)
	actingUserID := ""
	actingUsername := "system"
	if actingUserExists {
		actingUserID = actingUser.ID
		actingUsername = actingUser.Username
	}

	// Log audit event for user deleted
	am.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     user.TenantID,
		UserID:       actingUserID,
		Username:     actingUsername,
		EventType:    audit.EventTypeUserDeleted,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   user.ID,
		ResourceName: user.Username,
		Action:       audit.ActionDelete,
		Status:       audit.StatusSuccess,
		Details: map[string]interface{}{
			"deleted_user": user.Username,
		},
	})

	am.usersChanged()
	return nil
}

func (am *authManager) GetUser(ctx context.Context, userID string) (*User, error) {
	return am.store.GetUserByID(userID)
}

func (am *authManager) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	return am.store.GetUserByUsername(username)
}

func (am *authManager) FindUserByExternalID(ctx context.Context, externalID, authProvider string) (*User, error) {
	return am.store.GetUserByExternalID(externalID, authProvider)
}

func (am *authManager) ListUsers(ctx context.Context) ([]User, error) {
	usersPtrs, err := am.store.ListUsers()
	if err != nil {
		return nil, err
	}

	// Convert []*User to []User
	users := make([]User, len(usersPtrs))
	for i, u := range usersPtrs {
		users[i] = *u
	}
	return users, nil
}

// Access key management methods
func (am *authManager) GenerateAccessKey(ctx context.Context, userID string) (*AccessKey, error) {
	// Verify user exists
	user, err := am.store.GetUserByID(userID)
	if err != nil {
		return nil, ErrUserNotFound
	}
	if !am.AccountActive(ctx, user) {
		return nil, ErrAccessDenied
	}

	// Generate new access key pair (AWS-compatible format)
	accessKeyID, err := am.generateAccessKeyID()
	if err != nil {
		return nil, err
	}

	secretAccessKey, err := am.generateSecretAccessKey()
	if err != nil {
		return nil, err
	}

	// encrypt the secret before storing in the database.
	encryptedSecret, encErr := am.encryptSecret(secretAccessKey)
	if encErr != nil {
		return nil, fmt.Errorf("failed to encrypt secret access key: %w", encErr)
	}

	// Create access key with ENCRYPTED secret for storage.
	storeKey := &AccessKey{
		AccessKeyID:     accessKeyID,
		SecretAccessKey: encryptedSecret,
		UserID:          userID,
		Status:          AccessKeyStatusActive,
		CreatedAt:       time.Now().Unix(),
	}

	// Store in database
	if err := am.store.CreateAccessKey(storeKey); err != nil {
		return nil, err
	}

	// Return the plaintext secret to the caller (shown only once at creation).
	return &AccessKey{
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		UserID:          userID,
		Status:          AccessKeyStatusActive,
		CreatedAt:       storeKey.CreatedAt,
	}, nil
}

func (am *authManager) GetAccessKey(ctx context.Context, accessKeyID string) (*AccessKey, error) {
	key, err := am.store.GetAccessKey(accessKeyID)
	if err != nil {
		return nil, err
	}
	// decrypt the stored secret before returning.
	plaintext, decErr := am.decryptSecret(key.SecretAccessKey)
	if decErr != nil {
		return nil, fmt.Errorf("failed to decrypt access key secret: %w", decErr)
	}
	key.SecretAccessKey = plaintext
	return key, nil
}

func (am *authManager) RevokeAccessKey(ctx context.Context, accessKey string) error {
	// Soft delete (set status to 'deleted')
	return am.store.DeleteAccessKey(accessKey)
}

func (am *authManager) SetAccessKeyStatus(ctx context.Context, accessKeyID, status string) error {
	if status != AccessKeyStatusActive && status != AccessKeyStatusInactive {
		return ErrAccessKeyStatus
	}
	return am.store.SetAccessKeyStatus(accessKeyID, status, time.Now().Unix())
}

func (am *authManager) ListAccessKeys(ctx context.Context, userID string) ([]AccessKey, error) {
	keysPtrs, err := am.store.ListAccessKeysByUser(userID)
	if err != nil {
		return nil, err
	}

	// Convert []*AccessKey to []AccessKey
	keys := make([]AccessKey, len(keysPtrs))
	for i, k := range keysPtrs {
		keys[i] = *k
	}
	return keys, nil
}

// Middleware returns an HTTP middleware for authentication
func (am *authManager) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// TODO: Implement in Fase 1.4 - Authentication Manager
			// For now, allow all requests if auth is disabled
			if !am.config.EnableAuth {
				next.ServeHTTP(w, r)
				return
			}

			// Check if this is a presigned URL request (bypass auth middleware)
			if IsPresigned(r) {
				// Presigned URLs are validated in the S3 handler itself
				logrus.WithFields(logrus.Fields{
					"method": r.Method,
					"path":   r.URL.Path,
				}).Debug("Presigned URL request - bypassing auth middleware")
				next.ServeHTTP(w, r)
				return
			}

			// Check if request has authentication headers
			hasAuth := r.Header.Get("Authorization") != ""

			// Try to validate request; a body sent in signed chunks takes the
			// signing its chunks are checked by.
			// The validation keeps what it resolves, a session's policies, in
			// r itself, so r is what it is given.
			holder := &chunkSigningHolder{}
			*r = *r.WithContext(withRequestGeneration(context.WithValue(r.Context(), chunkSigningHolderKey{}, holder)))
			user, err := am.ValidateS3Signature(r.Context(), r)
			if err != nil {
				// If there WAS an auth header but it's invalid, return error
				if hasAuth {
					logrus.WithFields(logrus.Fields{
						"method":     r.Method,
						"path":       r.URL.Path,
						"error":      err.Error(),
						"access_key": accessKeyOf(r.Header.Get("Authorization")),
					}).Warn("Authentication failed")

					switch {
					case errors.Is(err, ErrTimestampSkew):
						am.observeAuth(r, "RequestTimeTooSkewed")
						writeS3Error(w, r, "RequestTimeTooSkewed", "The difference between the request time and the server's time is too large.", http.StatusForbidden)
					case errors.Is(err, ErrSTSSessionExpired):
						am.observeAuth(r, "ExpiredToken")
						writeS3Error(w, r, "ExpiredToken", "The provided token has expired.", http.StatusForbidden)
					case errors.Is(err, ErrAccessDenied):
						am.observeAuth(r, "AccessDenied")
						writeS3Error(w, r, "AccessDenied", "Access Denied.", http.StatusForbidden)
					case errors.Is(err, ErrInvalidSignature):
						am.observeAuth(r, "SignatureDoesNotMatch")
						writeS3Error(w, r, "SignatureDoesNotMatch", "The request signature we calculated does not match the signature you provided. Check your key and signing method.", http.StatusForbidden)
					default:
						// 403, as AWS answers for a credential it does not
						// know. 401 makes SDKs treat it as a challenge and
						// retry, and disagreed with the handler's own error
						// path, which already answered 403 for this code.
						am.observeAuth(r, "InvalidAccessKeyId")
						writeS3Error(w, r, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist in our records.", http.StatusForbidden)
					}
					return
				}

				// If there was NO auth header, let the request pass (handler will check for shares)
				logrus.WithFields(logrus.Fields{
					"method": r.Method,
					"path":   r.URL.Path,
				}).Debug("No authentication provided - passing to handler")
				next.ServeHTTP(w, r)
				return
			}

			am.observeAuth(r, "")
			if holder.signing != nil {
				r = r.WithContext(WithChunkSigning(r.Context(), holder.signing))
			}
			// The body has to be the one the request was signed with.
			if declared := r.Header.Get("X-Amz-Content-Sha256"); isSHA256Hex(declared) && r.Body != nil && r.Body != http.NoBody {
				r.Body = &signedPayloadBody{inner: r.Body, hasher: sha256.New(), expected: strings.ToLower(declared)}
			}
			ctx := context.WithValue(r.Context(), "user", user)
			if set, ok := PolicySetFromContext(ctx); !ok || set.UserID != user.ID {
				if set, err := am.ResolvePolicySet(ctx, user); err == nil {
					ctx = WithPolicySet(ctx, set)
				}
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// IsPresigned reports whether r is a presigned URL's: its signature is in its
// query.
func IsPresigned(r *http.Request) bool {
	query := r.URL.Query()
	return query.Get("X-Amz-Algorithm") != "" || query.Get("AWSAccessKeyId") != ""
}

// accessKeyOf is the access key an Authorization header names. The signature
// stays out of the log: a request signed ahead of the server's clock is still
// good once the clock gets there.
func accessKeyOf(header string) string {
	if _, credential, ok := strings.Cut(header, "Credential="); ok {
		key, _, _ := strings.Cut(credential, "/")
		return key
	}
	if rest, ok := strings.CutPrefix(header, "AWS "); ok {
		key, _, _ := strings.Cut(rest, ":")
		return key
	}
	return ""
}

// IsReady checks if the auth manager is ready
func (am *authManager) IsReady() bool {
	if am == nil || am.store == nil || am.store.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return am.store.db.PingContext(ctx) == nil
}

// SetAuditManager sets the audit manager for logging events
// This is called after initialization to inject the audit dependency
func (am *authManager) SetAuditManager(auditMgr *audit.Manager) {
	am.auditManager = auditMgr
}

// SetUserLockedCallback sets the callback to be called when a user is locked
func (am *authManager) SetUserLockedCallback(callback func(*User)) {
	am.userLockedCallback = callback
}

// SetUsersChangedCallback sets the callback to be called after a change of a
// user, for the cluster to send the users to the other nodes. Failed and
// successful sign-ins are not changes: each node counts its own.
func (am *authManager) SetUsersChangedCallback(callback func()) {
	am.usersChangedCallback = callback
}

func (am *authManager) usersChanged() {
	if am.usersChangedCallback != nil {
		am.usersChangedCallback()
	}
}

// SetAuthObserver sets where the S3 middleware counts signed requests: their
// signature method, and the S3 error code of a refused one.
func (am *authManager) SetAuthObserver(observe func(method string, success bool, reason string)) {
	am.authObserver = observe
}

// s3SignatureMethod names how a request with an Authorization header is signed.
func s3SignatureMethod(r *http.Request) string {
	authz := r.Header.Get("Authorization")
	switch {
	case strings.HasPrefix(authz, "AWS4-HMAC-SHA256"):
		return "s3_sigv4"
	case strings.HasPrefix(authz, "AWS "):
		return "s3_sigv2"
	}
	return "s3_other"
}

func (am *authManager) observeAuth(r *http.Request, reason string) {
	if am.authObserver != nil {
		am.authObserver(s3SignatureMethod(r), reason == "", reason)
	}
}

// SetStorageQuotaAlertCallback sets a callback invoked after every storage increment.
// The callback receives the tenant ID, its new current storage bytes, and its max storage bytes.
func (am *authManager) SetStorageQuotaAlertCallback(callback func(tenantID string, currentBytes, maxBytes int64)) {
	am.storageQuotaAlertCallback = callback
}

// SetSettingsManager sets the settings manager for dynamic configuration
func (am *authManager) SetSettingsManager(settingsMgr SettingsManager) {
	am.settingsManager = settingsMgr

	// Recreate rate limiter with settings from database
	if settingsMgr != nil {
		maxAttempts, err := settingsMgr.GetInt("security.ratelimit_login_per_minute")
		if err != nil {
			logrus.WithError(err).Warn("Failed to get ratelimit_login_per_minute, using default 5")
			maxAttempts = 5
		}

		if am.rateLimiter != nil {
			am.rateLimiter.Stop()
		}
		am.rateLimiter = NewLoginRateLimiter(maxAttempts, 60)

		logrus.WithFields(logrus.Fields{
			"max_attempts_per_minute": maxAttempts,
		}).Info("Rate limiter configured from settings")
	}
}

// Close releases the manager-owned background loops and SQLite handle. It is
// intentionally not part of Manager so test doubles and narrow adapters do not
// need to grow a lifecycle method, but the server calls it when available.
func (am *authManager) Close() error {
	am.closeOnce.Do(func() {
		am.Stop()
		if am.rateLimiter != nil {
			am.rateLimiter.Stop()
		}
		if am.store != nil {
			am.closeErr = am.store.Close()
		}
	})
	return am.closeErr
}

// GetDB returns the underlying SQLite database connection
// This allows other managers (like settings) to share the same database
func (am *authManager) GetDB() interface{} {
	return am.store.db
}

// Tenant management methods
func (am *authManager) CreateTenant(ctx context.Context, tenant *Tenant) error {
	return am.store.CreateTenant(tenant)
}

func (am *authManager) GetTenant(ctx context.Context, tenantID string) (*Tenant, error) {
	return am.store.GetTenant(tenantID)
}

// AccountActive reports whether a user may sign in or authenticate: it is
// active and so is its tenant. Setting a tenant inactive stops every user of
// it as deactivating each one would, and reactivating it gives them back.
func (am *authManager) AccountActive(ctx context.Context, user *User) bool {
	return user != nil && user.Status == UserStatusActive && am.TenantActive(ctx, user.TenantID)
}

// TenantActive reports whether a tenant is active. No tenant, the global
// namespace, always is; a tenant that cannot be read is not.
func (am *authManager) TenantActive(ctx context.Context, tenantID string) bool {
	if tenantID == "" {
		return true
	}
	active, err := am.store.TenantActive(tenantID)
	return err == nil && active
}

// TenantName is a tenant's name, "" for none. A tenant's name never changes,
// so it is read once.
func (am *authManager) TenantName(ctx context.Context, tenantID string) string {
	if tenantID == "" {
		return ""
	}
	if name, ok := am.tenantNames.Load(tenantID); ok {
		return name.(string)
	}
	name, err := am.store.TenantName(tenantID)
	if err != nil || name == "" {
		return ""
	}
	am.tenantNames.Store(tenantID, name)
	return name
}

func (am *authManager) GetTenantByName(ctx context.Context, name string) (*Tenant, error) {
	return am.store.GetTenantByName(name)
}

func (am *authManager) ListTenants(ctx context.Context) ([]*Tenant, error) {
	return am.store.ListTenants()
}

func (am *authManager) UpdateTenant(ctx context.Context, tenant *Tenant) error {
	return am.store.UpdateTenant(tenant)
}

func (am *authManager) DeleteTenant(ctx context.Context, tenantID string) error {
	return am.store.DeleteTenant(tenantID)
}

func (am *authManager) ListTenantUsers(ctx context.Context, tenantID string) ([]*User, error) {
	return am.store.ListTenantUsers(tenantID)
}

func (am *authManager) IncrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error {
	if err := am.store.IncrementTenantStorage(tenantID, bytes); err != nil {
		return err
	}
	if am.storageQuotaAlertCallback != nil && tenantID != "" {
		am.Spawn(func() {
			tenant, err := am.store.GetTenant(tenantID)
			if err != nil || tenant == nil || tenant.MaxStorageBytes == 0 {
				return // unlimited or tenant not found — skip
			}
			am.storageQuotaAlertCallback(tenantID, tenant.CurrentStorageBytes, tenant.MaxStorageBytes)
		})
	}
	return nil
}

func (am *authManager) DecrementTenantStorage(ctx context.Context, tenantID string, bytes int64) error {
	return am.store.DecrementTenantStorage(tenantID, bytes)
}

// SetTenantStorage sets the bytes this node stores for a tenant, as counted
// from its buckets.
func (am *authManager) SetTenantStorage(ctx context.Context, tenantID string, bytes int64) error {
	return am.store.SetTenantStorage(tenantID, bytes)
}

func (am *authManager) CheckTenantStorageQuota(ctx context.Context, tenantID string, additionalBytes int64) error {
	if tenantID == "" {
		// Global admin has no quota
		logrus.Debug("CheckTenantStorageQuota: empty tenantID, no quota check")
		return nil
	}

	// Get tenant to check max storage bytes
	tenant, err := am.store.GetTenant(tenantID)
	if err != nil {
		logrus.WithError(err).WithField("tenantID", tenantID).Error("CheckTenantStorageQuota: failed to get tenant")
		return fmt.Errorf("failed to get tenant: %w", err)
	}

	// If MaxStorageBytes = 0, tenant has unlimited storage (no quota check)
	if tenant.MaxStorageBytes == 0 {
		logrus.WithField("tenantID", tenantID).Debug("CheckTenantStorageQuota: unlimited storage (MaxStorageBytes = 0)")
		return nil
	}

	// Every node of a cluster holds the entry of every object: the usage here
	// is the tenant's usage in the cluster.
	currentStorage := tenant.CurrentStorageBytes

	logrus.WithFields(logrus.Fields{
		"tenantID":        tenantID,
		"currentStorage":  currentStorage,
		"maxStorage":      tenant.MaxStorageBytes,
		"additionalBytes": additionalBytes,
		"projectedTotal":  currentStorage + additionalBytes,
		"wouldExceed":     currentStorage+additionalBytes > tenant.MaxStorageBytes,
	}).Info("CheckTenantStorageQuota: validating quota")

	// Check if adding these bytes would exceed quota
	newTotal := currentStorage + additionalBytes
	if newTotal > tenant.MaxStorageBytes {
		logrus.WithFields(logrus.Fields{
			"currentStorage":  currentStorage,
			"maxStorage":      tenant.MaxStorageBytes,
			"additionalBytes": additionalBytes,
			"newTotal":        newTotal,
		}).Warn("CheckTenantStorageQuota: QUOTA EXCEEDED")
		return fmt.Errorf("%w: %d/%d bytes (attempting to add %d bytes)",
			ErrStorageQuotaExceeded, currentStorage, tenant.MaxStorageBytes, additionalBytes)
	}

	logrus.Debug("CheckTenantStorageQuota: quota check passed")
	return nil
}

// Bucket permission management methods
func (am *authManager) GrantBucketAccess(ctx context.Context, bucketName, userID, tenantID, permissionLevel, grantedBy string, expiresAt int64) error {
	return am.store.GrantBucketAccess(bucketName, userID, tenantID, permissionLevel, grantedBy, expiresAt)
}

func (am *authManager) GrantBucketAccessScoped(ctx context.Context, bucketName, bucketTenantID, userID, tenantID, permissionLevel, grantedBy string, expiresAt int64) error {
	return am.store.GrantBucketAccessScoped(bucketName, bucketTenantID, userID, tenantID, permissionLevel, grantedBy, expiresAt)
}

func (am *authManager) RevokeBucketAccess(ctx context.Context, bucketName, userID, tenantID string) error {
	return am.store.RevokeBucketAccess(bucketName, userID, tenantID)
}

func (am *authManager) RevokeBucketAccessScoped(ctx context.Context, bucketName, bucketTenantID, userID, tenantID string) error {
	return am.store.RevokeBucketAccessScoped(bucketName, bucketTenantID, userID, tenantID)
}

// CheckBucketAccess answers whether a user may use a bucket, from its
// permission set. The level is derived from what the set allows: a policy and
// a bucket permission grant alike.
func (am *authManager) CheckBucketAccess(ctx context.Context, bucketName, userID string) (bool, string, error) {
	set, err := am.resolvePolicySet(ctx, userID, nil)
	if err != nil {
		return false, "", err
	}
	// Without a scope the question is about a bucket in the caller's own
	// account, which is the only one a bare name can safely mean.
	return bucketAccessFromSet(set, bucketName, set.TenantID)
}

func (am *authManager) CheckBucketAccessScoped(ctx context.Context, bucketName, bucketTenantID, userID string) (bool, string, error) {
	set, err := am.resolvePolicySet(ctx, userID, nil)
	if err != nil {
		return false, "", err
	}
	return bucketAccessFromSet(set, bucketName, bucketTenantID)
}

// bucketAccessFromSet reports whether a set grants anything on a bucket, and
// at which legacy level. The levels describe what the policies allow; callers
// and the console still use them.
func bucketAccessFromSet(set *PolicySet, bucketName, bucketTenantID string) (bool, string, error) {
	bucketARN := "arn:aws:s3:::" + bucketName
	objectARN := bucketARN + "/*"

	on := func(action, resource string) bool {
		return set.Allows(AccessRequest{Action: action, Resource: resource, Owner: OwnedBy(bucketTenantID)})
	}

	switch {
	case on(ActionPutBucketPolicy, bucketARN):
		return true, PermissionLevelAdmin, nil
	case on(ActionPutObject, objectARN):
		return true, PermissionLevelWrite, nil
	case on(ActionGetObject, objectARN), on(ActionListBucket, bucketARN):
		return true, PermissionLevelRead, nil
	}
	return false, "", nil
}

func (am *authManager) ListBucketPermissions(ctx context.Context, bucketName string) ([]*BucketPermission, error) {
	return am.store.ListBucketPermissions(bucketName)
}

func (am *authManager) ListBucketPermissionsScoped(ctx context.Context, bucketName, bucketTenantID string) ([]*BucketPermission, error) {
	return am.store.ListBucketPermissionsScoped(bucketName, bucketTenantID)
}

func (am *authManager) ListUserBucketPermissions(ctx context.Context, userID string) ([]*BucketPermission, error) {
	return am.store.ListUserBucketPermissions(userID)
}

func (am *authManager) generateAccessKeyID() (string, error) {
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	const randomLength = 16

	bytes := make([]byte, randomLength)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	// Convert random bytes to uppercase alphanumeric characters
	result := make([]byte, randomLength)
	for i := 0; i < randomLength; i++ {
		result[i] = charset[int(bytes[i])%len(charset)]
	}

	// AWS access keys start with AKIA (AWS Key ID Access)
	return "AKIA" + string(result), nil
}

// generateSecretAccessKey generates an AWS-compatible secret access key
// Format: 40 characters using base64 encoding (alphanumeric + / and +)
func (am *authManager) generateSecretAccessKey() (string, error) {
	// Generate 30 random bytes which will produce 40 base64 characters
	bytes := make([]byte, 30)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}

	// Use standard base64 encoding (compatible with AWS format)
	return base64.StdEncoding.EncodeToString(bytes), nil
}

type derivedKey struct {
	secret string
	key    []byte
}

// deriveStorageKey derives a 32-byte AES-256 key from the JWT secret for
// encrypting S3 secret access keys at rest. Uses PBKDF2-SHA256, once per secret.
func (am *authManager) deriveStorageKey() []byte {
	am.jwtSecretMu.RLock()
	jwtSec := am.config.JWTSecret
	am.jwtSecretMu.RUnlock()
	if d := am.storageKey.Load(); d != nil && d.secret == jwtSec {
		return d.key
	}
	key := pbkdf2.Key([]byte(jwtSec), []byte("maxiofs-key-enc-v1"), 310000, 32, sha256.New)
	am.storageKey.Store(&derivedKey{secret: jwtSec, key: key})
	return key
}

// encryptSecret encrypts a plaintext S3 secret for storage.
// Storage format: "enc:" + base64url(nonce || AES-256-GCM ciphertext+tag).
func (am *authManager) encryptSecret(plaintext string) (string, error) {
	block, err := aes.NewCipher(am.deriveStorageKey())
	if err != nil {
		return "", fmt.Errorf("encryptSecret: cipher init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("encryptSecret: gcm init: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("encryptSecret: nonce: %w", err)
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return "enc:" + base64.RawURLEncoding.EncodeToString(ciphertext), nil
}

// decryptSecret decrypts a value produced by encryptSecret.
// Returns the stored value unchanged when it lacks the "enc:" prefix so that
// existing plaintext keys continue to work (backward compatibility).
func (am *authManager) decryptSecret(stored string) (string, error) {
	if !strings.HasPrefix(stored, "enc:") {
		return stored, nil // legacy plaintext key — unchanged
	}
	raw, err := base64.RawURLEncoding.DecodeString(stored[4:])
	if err != nil {
		return "", fmt.Errorf("decryptSecret: base64 decode: %w", err)
	}
	block, err := aes.NewCipher(am.deriveStorageKey())
	if err != nil {
		return "", fmt.Errorf("decryptSecret: cipher init: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("decryptSecret: gcm init: %w", err)
	}
	nonceSize := gcm.NonceSize()
	if len(raw) < nonceSize {
		return "", fmt.Errorf("decryptSecret: ciphertext too short")
	}
	plaintext, err := gcm.Open(nil, raw[:nonceSize], raw[nonceSize:], nil)
	if err != nil {
		return "", fmt.Errorf("decryptSecret: authentication failed — key may be corrupted")
	}
	return string(plaintext), nil
}

// parseBasicToken parses and verifies a JWT token with HMAC-SHA256 signature
// parseS3SignatureV4 parses AWS Signature Version 4
func (am *authManager) parseS3SignatureV4(authHeader string, r *http.Request) (*S3SignatureV4, error) {
	// Parse Authorization header: AWS4-HMAC-SHA256 Credential=..., SignedHeaders=..., Signature=...
	logrus.WithField("auth_header", LoggedAuthorization(authHeader)).Debug("Starting parseS3SignatureV4")

	if !strings.HasPrefix(authHeader, "AWS4-HMAC-SHA256") {
		logrus.Error("Authorization header does not start with AWS4-HMAC-SHA256")
		return nil, ErrInvalidSignature
	}

	// Remove the "AWS4-HMAC-SHA256 " prefix
	authHeader = strings.TrimPrefix(authHeader, "AWS4-HMAC-SHA256 ")
	authHeader = strings.TrimSpace(authHeader)

	logrus.WithField("params_string", LoggedAuthorization(authHeader)).Debug("Extracted parameters string")

	sig := &S3SignatureV4{
		Algorithm: "AWS4-HMAC-SHA256",
		Date:      r.Header.Get("X-Amz-Date"),
		Region:    "us-east-1", // Default region
		Service:   "s3",
	}

	// Parse credential, signed headers, and signature
	// Split by "," to get each parameter (some clients don't add space after comma)
	params := strings.Split(authHeader, ",")
	logrus.WithField("params_count", len(params)).Debug("Split parameters")

	for _, param := range params {
		param = strings.TrimSpace(param) // Remove leading/trailing spaces
		kv := strings.SplitN(param, "=", 2)
		if len(kv) != 2 {
			logrus.WithField("param", param).Warn("Skipping invalid parameter")
			continue
		}

		switch kv[0] {
		case "Credential":
			sig.Credential = kv[1]
			// Extract access key and date from credential
			// Format: AccessKey/Date/Region/Service/aws4_request
			credParts := strings.Split(kv[1], "/")
			if len(credParts) >= 2 {
				sig.AccessKey = credParts[0]
				// Extract date from credential (YYYYMMDD format)
				if len(credParts[1]) >= 8 {
					sig.Date = credParts[1] // This should be YYYYMMDD
				}
			}
			if len(credParts) >= 3 {
				sig.Region = credParts[2]
			}
			if len(credParts) >= 4 {
				sig.Service = credParts[3]
			}
		case "SignedHeaders":
			sig.SignedHeaders = kv[1]
		case "Signature":
			sig.Signature = kv[1]
		}
	}

	// Temporary credentials carry their session token in this header; it is
	// validated (and required to be signed) only for ASIA keys.
	sig.SessionToken = r.Header.Get("X-Amz-Security-Token")

	// If Date wasn't set from credential, try X-Amz-Date header
	if sig.Date == "" || len(sig.Date) < 8 {
		amzDate := r.Header.Get("X-Amz-Date")
		if len(amzDate) >= 8 {
			sig.Date = amzDate[:8] // Extract YYYYMMDD
		}
	}

	if logrus.IsLevelEnabled(logrus.DebugLevel) {
		logrus.WithFields(logrus.Fields{
			"access_key":     sig.AccessKey,
			"date":           sig.Date,
			"region":         sig.Region,
			"service":        sig.Service,
			"signed_headers": sig.SignedHeaders,
			"credential":     sig.Credential,
		}).Debug("Parsed SigV4 signature")
	}

	return sig, nil
}

// parseS3SignatureV2 parses AWS Signature Version 2
func (am *authManager) parseS3SignatureV2(authHeader string, r *http.Request) (*S3SignatureV2, error) {
	// Parse Authorization header: AWS AccessKey:Signature
	if !strings.HasPrefix(authHeader, "AWS ") {
		return nil, ErrInvalidSignature
	}

	parts := strings.SplitN(authHeader[4:], ":", 2)
	if len(parts) != 2 {
		return nil, ErrInvalidSignature
	}

	return &S3SignatureV2{
		AccessKey: parts[0],
		Signature: parts[1],
	}, nil
}

// verifyS3SignatureV4 verifies AWS Signature Version 4
func (am *authManager) verifyS3SignatureV4(r *http.Request, sig *S3SignatureV4, secretKey string) bool {
	// AWS SigV4 signature verification
	// Reference: https://docs.aws.amazon.com/general/latest/gr/signature-version-4.html

	// Create canonical request
	canonicalRequest := am.createCanonicalRequest(r, sig.SignedHeaders)
	canonicalRequestHash := fmt.Sprintf("%x", sha256.Sum256([]byte(canonicalRequest)))

	// Create string to sign
	// Format: Algorithm + "\n" + RequestDateTime + "\n" + CredentialScope + "\n" + HashedCanonicalRequest
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s/%s/%s/aws4_request\n%s",
		r.Header.Get("X-Amz-Date"),
		sig.Date,
		sig.Region,
		sig.Service,
		canonicalRequestHash)

	// Calculate signature
	calculatedSig := am.calculateSignatureV4(stringToSign, secretKey, sig.Date, sig.Region, sig.Service)

	// Debug logging — log only non-sensitive fields
	logrus.WithFields(logrus.Fields{
		"access_key":     sig.AccessKey,
		"signed_headers": sig.SignedHeaders,
		"date":           sig.Date,
		"region":         sig.Region,
		"service":        sig.Service,
	}).Debug("SigV4 verification")

	if !hmac.Equal([]byte(calculatedSig), []byte(sig.Signature)) {
		return false
	}
	holdChunkSigning(r, sig, signingKeyV4(secretKey, sig.Date, sig.Region, sig.Service), calculatedSig)
	return true
}

// verifyS3SignatureV2 verifies AWS Signature Version 2.
// AWS SigV2 uses HMAC-SHA1 with standard base64 encoding (RFC 4648).
func (am *authManager) verifyS3SignatureV2(r *http.Request, sig *S3SignatureV2, secretKey string) bool {
	path := pathSignedV2(r)
	paths := []string{path}
	// A bucket addressed by path is signed "/bucket/" by botocore and others,
	// as AWS names a bucket addressed by host, and "/bucket" by the rest.
	if len(path) > 1 && strings.Count(path, "/") == 1 {
		paths = append(paths, path+"/")
	}
	for _, p := range paths {
		hash := hmac.New(sha1.New, []byte(secretKey))
		hash.Write([]byte(stringToSignV2(r, p)))
		if hmac.Equal([]byte(base64.StdEncoding.EncodeToString(hash.Sum(nil))), []byte(sig.Signature)) {
			return true
		}
	}
	return false
}

// URIEncode is a path escaped as SigV4 escapes it (RFC 3986): every byte but
// A-Z, a-z, 0-9, "-", "_", ".", "~" and "/" as %XX. An empty path is "/".
func URIEncode(path string) string {
	if path == "" {
		return "/"
	}
	var encoded strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || c == '/' {
			encoded.WriteByte(c)
		} else {
			fmt.Fprintf(&encoded, "%%%02X", c)
		}
	}
	return encoded.String()
}

// awsQueryEscape encodes query keys/values for AWS SigV4 canonical query string (RFC 3986).
// Go's url.QueryEscape uses '+' for spaces; AWS requires '%20'.
func awsQueryEscape(s string) string {
	escaped := url.QueryEscape(s)
	escaped = strings.ReplaceAll(escaped, "+", "%20")
	// AWS expects '~' to remain unescaped in canonical form.
	escaped = strings.ReplaceAll(escaped, "%7E", "~")
	return escaped
}

// createCanonicalRequest creates canonical request for SigV4
func (am *authManager) createCanonicalRequest(r *http.Request, signedHeaders string) string {

	method := r.Method

	pathForSigning := r.URL.Path
	if origPath, ok := OriginalSigV4PathFromContext(r.Context()); ok {
		pathForSigning = origPath
	}
	uri := URIEncode(pathForSigning)
	if uri == "" {
		uri = "/"
	}

	// Canonical Query String - sorted by key
	queryString := ""
	if r.URL.RawQuery != "" {
		values, _ := url.ParseQuery(r.URL.RawQuery)
		var keys []string
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		var pairs []string
		for _, k := range keys {
			vals := values[k]
			sort.Strings(vals)
			for _, v := range vals {
				pairs = append(pairs, awsQueryEscape(k)+"="+awsQueryEscape(v))
			}
		}
		queryString = strings.Join(pairs, "&")
	}

	// Canonical Headers - must be lowercase and sorted
	canonicalHeaders := ""
	if signedHeaders != "" {
		headerNames := strings.Split(signedHeaders, ";")
		for _, name := range headerNames {
			headerName := strings.ToLower(strings.TrimSpace(name))

			// A header sent more than once is signed with its values joined by
			// commas, each with its runs of spaces made one.
			var value string
			if headerName == "host" {
				value = strings.TrimSpace(r.Host)
			} else {
				sent := r.Header.Values(headerName)
				values := make([]string, len(sent))
				for i, v := range sent {
					values[i] = strings.Join(strings.Fields(v), " ")
				}
				value = strings.Join(values, ",")
			}
			canonicalHeaders += headerName + ":" + value + "\n"
		}
	}

	// Payload hash
	payloadHash := r.Header.Get("X-Amz-Content-Sha256")
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}

	canonicalRequest := method + "\n" +
		uri + "\n" +
		queryString + "\n" +
		canonicalHeaders + "\n" +
		signedHeaders + "\n" +
		payloadHash

	if logrus.IsLevelEnabled(logrus.DebugLevel) {
		logrus.WithFields(logrus.Fields{
			"method":            method,
			"uri":               uri,
			"query":             LoggedQuery(queryString),
			"canonical_headers": loggedCanonicalHeaders(canonicalHeaders),
			"signed_headers":    signedHeaders,
			"payload_hash":      payloadHash,
		}).Debug("Canonical request components")
	}

	return canonicalRequest
}

// createStringToSignV2 creates string to sign for SigV2.
func (am *authManager) createStringToSignV2(r *http.Request) string {
	return stringToSignV2(r, pathSignedV2(r))
}

// pathSignedV2 is the path of r as its client sent it.
func pathSignedV2(r *http.Request) string {
	path := "/"
	if r.URL != nil {
		path = r.URL.Path
		if origPath, ok := OriginalSigV4PathFromContext(r.Context()); ok {
			path = origPath
		}
		if path == "" {
			path = "/"
		}
	}
	return path
}

// stringToSignV2 is the SigV2 string to sign of r, its resource path.
func stringToSignV2(r *http.Request, path string) string {
	method := r.Method
	contentMD5 := r.Header.Get("Content-MD5")
	contentType := r.Header.Get("Content-Type")

	// Per SigV2 spec: if x-amz-date is present, the Date field must be empty.
	date := r.Header.Get("Date")
	if r.Header.Get("X-Amz-Date") != "" {
		date = ""
	}

	// CanonicalizedResource = path + recognized sub-resource query params (sorted).
	// Ref: https://docs.aws.amazon.com/AmazonS3/latest/userguide/RESTAuthentication.html
	resource := CanonicalizedResourceV2(path, r.URL.Query())

	return fmt.Sprintf("%s\n%s\n%s\n%s\n%s%s",
		method, contentMD5, contentType, date, CanonicalizedAmzHeadersV2(r.Header), resource)
}

// CanonicalizedAmzHeadersV2 is the CanonicalizedAmzHeaders of a SigV2 string
// to sign: the x-amz-* headers, names in lowercase, values trimmed, sorted.
func CanonicalizedAmzHeadersV2(header http.Header) string {
	amzHeaders := make(map[string][]string)
	for name, values := range header {
		lower := strings.ToLower(name)
		if strings.HasPrefix(lower, "x-amz-") {
			amzHeaders[lower] = append(amzHeaders[lower], values...)
		}
	}
	var amzKeys []string
	for k := range amzHeaders {
		amzKeys = append(amzKeys, k)
	}
	sort.Strings(amzKeys)

	var canonAmzHeaders strings.Builder
	for _, k := range amzKeys {
		// Join multiple values with comma, trim whitespace from each value.
		var trimmed []string
		for _, v := range amzHeaders[k] {
			trimmed = append(trimmed, strings.TrimSpace(v))
		}
		canonAmzHeaders.WriteString(k + ":" + strings.Join(trimmed, ",") + "\n")
	}
	return canonAmzHeaders.String()
}

// s3v2SubResources is the set of query-string parameters that AWS SigV2 requires
// to be included in the CanonicalizedResource element of the StringToSign, and
// those botocore signs too.
var s3v2SubResources = map[string]bool{
	"accelerate":                   true,
	"acl":                          true,
	"analytics":                    true,
	"cors":                         true,
	"delete":                       true,
	"inventory":                    true,
	"metrics":                      true,
	"object-lock":                  true,
	"replication":                  true,
	"restore":                      true,
	"select":                       true,
	"select-type":                  true,
	"storageClass":                 true,
	"tagging":                      true,
	"versions":                     true,
	"lifecycle":                    true,
	"location":                     true,
	"logging":                      true,
	"notification":                 true,
	"partNumber":                   true,
	"policy":                       true,
	"requestPayment":               true,
	"response-cache-control":       true,
	"response-content-disposition": true,
	"response-content-encoding":    true,
	"response-content-language":    true,
	"response-content-type":        true,
	"response-expires":             true,
	"torrent":                      true,
	"uploadId":                     true,
	"uploads":                      true,
	"versionId":                    true,
	"versioning":                   true,
	"website":                      true,
}

// SignedByV2 reports whether a SigV2 signature covers the query parameter.
func SignedByV2(parameter string) bool { return s3v2SubResources[parameter] }

// CanonicalizedResourceV2 builds the CanonicalizedResource component of the
// AWS SigV2 StringToSign. Any recognized sub-resource query parameters are
// appended to the path, sorted lexicographically, as required by the spec.
func CanonicalizedResourceV2(path string, query url.Values) string {
	var subParts []string
	for k, vals := range query {
		if !s3v2SubResources[k] {
			continue
		}
		if len(vals) > 0 && vals[0] != "" {
			subParts = append(subParts, k+"="+vals[0])
		} else {
			subParts = append(subParts, k)
		}
	}
	if len(subParts) == 0 {
		return path
	}
	sort.Strings(subParts)
	return path + "?" + strings.Join(subParts, "&")
}

// calculateSignatureV4 calculates AWS SigV4 signature
func (am *authManager) calculateSignatureV4(stringToSign, secretKey, date, region, service string) string {
	// AWS SigV4 signing key derivation
	// Reference: https://docs.aws.amazon.com/general/latest/gr/signature-v4-examples.html

	// Signature = HMAC-SHA256(SigningKey, StringToSign)
	signature := hmacSHA256(signingKeyV4(secretKey, date, region, service), []byte(stringToSign))

	return hex.EncodeToString(signature)
}

// signingKeyV4 is the SigV4 signing key of a secret for a date (YYYYMMDD, or
// longer), region and service.
func signingKeyV4(secretKey, date, region, service string) []byte {
	dateStamp := date
	if len(date) > 8 {
		dateStamp = date[:8]
	}
	dateKey := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	dateRegionKey := hmacSHA256(dateKey, []byte(region))
	dateRegionServiceKey := hmacSHA256(dateRegionKey, []byte(service))
	return hmacSHA256(dateRegionServiceKey, []byte("aws4_request"))
}

// hmacSHA256 helper function
func hmacSHA256(key, data []byte) []byte {
	hash := hmac.New(sha256.New, key)
	hash.Write(data)
	return hash.Sum(nil)
}

// GetUserFromContext extracts the authenticated user from the request context
func GetUserFromContext(ctx context.Context) (*User, bool) {
	user, ok := ctx.Value("user").(*User)
	return user, ok
}

func IsAdminUser(ctx context.Context) bool {
	user, ok := GetUserFromContext(ctx)
	if !ok || user == nil {
		return false
	}
	for _, role := range user.Roles {
		if role == RoleAdmin {
			return true
		}
	}

	// Administration is maxiofs:SuperAdmin named on every resource: granted on
	// a bucket it is not administration, and "*" never is.
	set, ok := PolicySetFromContext(ctx)
	return ok && set != nil && set.UserID == user.ID &&
		EvaluateSessionPolicy(set.SessionPolicy, ActionSuperAdmin, "*") && namesOnEveryResource(set.Documents, ActionSuperAdmin)
}

// writeS3Error writes an S3-compatible XML error response and sets
// X-Amz-Request-Id and X-Amz-Id-2 headers required by compliant S3 clients
// (e.g. Veeam) even on auth failures.
func writeS3Error(w http.ResponseWriter, r *http.Request, code, message string, statusCode int) {
	// Generate S3-compatible tracing headers before WriteHeader so clients see them.
	w.Header().Set("Content-Type", "application/xml")
	if r != nil {
		NoteError(r.Context(), code, message)
	}
	requestID := generateS3RequestID()
	w.Header().Set("X-Amz-Request-Id", requestID)
	hostID := generateS3AmzId2()
	w.Header().Set("X-Amz-Id-2", hostID)
	// A HEAD answer has no body to name its code in.
	if r != nil && r.Method == http.MethodHead {
		w.Header().Set("x-amz-error-code", code)
	}
	w.WriteHeader(statusCode)

	// HEAD carries no body, as everywhere else in S3.
	if r != nil && r.Method == http.MethodHead {
		return
	}

	type S3Error struct {
		XMLName        xml.Name `xml:"Error"`
		Code           string   `xml:"Code"`
		Message        string   `xml:"Message"`
		Resource       string   `xml:"Resource,omitempty"`
		AWSAccessKeyId string   `xml:"AWSAccessKeyId,omitempty"`
		RequestId      string   `xml:"RequestId,omitempty"`
		HostId         string   `xml:"HostId,omitempty"`
	}

	errorResponse := S3Error{
		Code:      code,
		Message:   message,
		Resource:  r.URL.Path,
		RequestId: requestID,
		HostId:    hostID,
	}

	// AWS names the key back for credential errors, so a client can tell which
	// of several it signed with.
	if code == "InvalidAccessKeyId" || code == "SignatureDoesNotMatch" {
		errorResponse.AWSAccessKeyId = accessKeyFromRequest(r)
	}

	_, _ = w.Write([]byte(xml.Header))
	_ = xml.NewEncoder(w).Encode(errorResponse)
}

// accessKeyFromRequest pulls the key out of a SigV4 header or a presigned URL,
// without validating anything: it is only echoed back on an error.
func accessKeyFromRequest(r *http.Request) string {
	if r == nil {
		return ""
	}
	if key := r.URL.Query().Get("AWSAccessKeyId"); key != "" {
		return key
	}
	if cred := r.URL.Query().Get("X-Amz-Credential"); cred != "" {
		return strings.SplitN(cred, "/", 2)[0]
	}

	const marker = "Credential="
	auth := r.Header.Get("Authorization")
	idx := strings.Index(auth, marker)
	if idx < 0 {
		return ""
	}
	rest := auth[idx+len(marker):]
	if cut := strings.IndexAny(rest, "/,"); cut >= 0 {
		rest = rest[:cut]
	}
	return strings.TrimSpace(rest)
}

// generateS3RequestID generates a 16-char uppercase hex request ID (matches S3 format).
func generateS3RequestID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return strings.ToUpper(hex.EncodeToString(b))
}

// generateS3AmzId2 generates a 64-char hex host ID (matches S3 x-amz-id-2 format).
func generateS3AmzId2() string {
	b := make([]byte, 32)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// CheckRateLimit reports whether a sign-in from ip may be tried: it failed
// fewer times than the limit within the window. A sign-in that succeeds is
// not counted, so many users behind one address are not held up.
// Reads ratelimit_enabled and ratelimit_login_per_minute from settings on every call (hot-reload).
func (am *authManager) CheckRateLimit(ip string) bool {
	if am.settingsManager != nil {
		// Hot-reload: disable entirely if setting is false
		if enabled, err := am.settingsManager.GetBool("security.ratelimit_enabled"); err == nil && !enabled {
			return true
		}
		// Hot-reload: update max attempts dynamically
		if max, err := am.settingsManager.GetInt("security.ratelimit_login_per_minute"); err == nil && max > 0 {
			am.rateLimiter.UpdateMaxAttempts(max)
		}
	}
	return am.rateLimiter.AllowLogin(ip)
}

// IsAccountLocked checks if an account is currently locked
// Returns: (isLocked, lockedUntilTimestamp, error)
func (am *authManager) IsAccountLocked(ctx context.Context, userID string) (bool, int64, error) {
	failedAttempts, lockedUntil, err := am.store.GetAccountLockStatus(userID)
	if err != nil {
		return false, 0, err
	}

	now := time.Now().Unix()

	// Check if account is locked
	if lockedUntil > 0 && now < lockedUntil {
		return true, lockedUntil, nil
	}

	// Auto-unlock if lock period has expired
	if lockedUntil > 0 && now >= lockedUntil {
		am.store.UnlockAccount(userID)
		logrus.WithFields(logrus.Fields{
			"user_id": userID,
		}).Info("Account auto-unlocked after lock period expired")
		return false, 0, nil
	}

	_ = failedAttempts // Silence unused variable warning

	return false, 0, nil
}

// LockAccount manually locks a user account
func (am *authManager) LockAccount(ctx context.Context, userID string) error {
	// Get lockout duration from settings (default: 900 seconds = 15 minutes)
	lockDuration := int64(15 * 60) // 15 minutes in seconds (default)
	if am.settingsManager != nil {
		if duration, err := am.settingsManager.GetInt("security.lockout_duration"); err == nil {
			lockDuration = int64(duration)
		}
	}

	err := am.store.LockAccount(userID, lockDuration)
	if err != nil {
		return err
	}

	logrus.WithFields(logrus.Fields{
		"user_id":          userID,
		"duration_minutes": lockDuration / 60,
	}).Info("Account manually locked")

	// Log audit event for user blocked
	user, _ := am.store.GetUserByID(userID)
	if user != nil {
		am.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:     user.TenantID,
			UserID:       user.ID,
			Username:     user.Username,
			EventType:    audit.EventTypeUserBlocked,
			ResourceType: audit.ResourceTypeUser,
			ResourceID:   user.ID,
			ResourceName: user.Username,
			Action:       audit.ActionBlock,
			Status:       audit.StatusSuccess,
			Details: map[string]interface{}{
				"duration_minutes": lockDuration / 60,
			},
		})
	}

	am.usersChanged()
	return nil
}

// UnlockAccount unlocks a user account. Who may is the caller's to decide: an
// administrator of the user, by role or by permission.
func (am *authManager) UnlockAccount(ctx context.Context, adminUserID, targetUserID string) error {
	// Get admin user
	admin, err := am.store.GetUserByID(adminUserID)
	if err != nil {
		return fmt.Errorf("admin user not found: %w", err)
	}

	// Get target user
	target, err := am.store.GetUserByID(targetUserID)
	if err != nil {
		return fmt.Errorf("target user not found: %w", err)
	}

	// Each node counts its own failed sign-ins: the unlock must reach them all.
	err = am.store.ClearAccountLock(targetUserID)
	if err != nil {
		return err
	}

	logrus.WithFields(logrus.Fields{
		"admin_user_id":  adminUserID,
		"target_user_id": targetUserID,
	}).Info("Account unlocked by admin")

	// Log audit event for user unblocked
	am.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     target.TenantID,
		UserID:       admin.ID,
		Username:     admin.Username,
		EventType:    audit.EventTypeUserUnblocked,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   target.ID,
		ResourceName: target.Username,
		Action:       audit.ActionUnblock,
		Status:       audit.StatusSuccess,
		Details: map[string]interface{}{
			"unlocked_by_admin": admin.Username,
		},
	})

	am.usersChanged()
	return nil
}

// RecordFailedLogin counts a failed sign-in against the address it came from
// and, when userID names an account, against that account.
func (am *authManager) RecordFailedLogin(ctx context.Context, userID, ip string) error {
	logrus.WithFields(logrus.Fields{
		"user_id": userID,
		"ip":      ip,
	}).Debug("RecordFailedLogin called")

	if ip != "" {
		am.rateLimiter.RecordFailedAttempt(ip)
	}
	if userID == "" {
		return nil
	}

	// Increment failed attempts in database
	err := am.store.IncrementFailedLoginAttempts(userID)
	if err != nil {
		return err
	}

	// Get current attempt count
	failedAttempts, lockedUntil, err := am.store.GetAccountLockStatus(userID)
	if err != nil {
		return err
	}

	logrus.WithFields(logrus.Fields{
		"user_id":         userID,
		"ip":              ip,
		"failed_attempts": failedAttempts,
		"locked_until":    lockedUntil,
	}).Warn("Failed login attempt recorded")

	// Get max failed attempts from settings (default: 5)
	maxFailedAttempts := 5
	if am.settingsManager != nil {
		if max, err := am.settingsManager.GetInt("security.max_failed_attempts"); err == nil {
			maxFailedAttempts = max
		}
	}

	// Check if account should be locked due to failed attempts
	if failedAttempts >= maxFailedAttempts {
		// Get lockout duration from settings (default: 900 seconds = 15 minutes)
		lockDuration := int64(15 * 60) // 15 minutes in seconds
		if am.settingsManager != nil {
			if duration, err := am.settingsManager.GetInt("security.lockout_duration"); err == nil {
				lockDuration = int64(duration)
			}
		}

		lockErr := am.store.LockAccount(userID, lockDuration)
		if lockErr != nil {
			logrus.WithError(lockErr).Error("Failed to lock account")
		} else {
			newLockedUntil := time.Now().Unix() + lockDuration
			logrus.WithFields(logrus.Fields{
				"user_id":               userID,
				"attempts":              failedAttempts,
				"max_failed_attempts":   maxFailedAttempts,
				"lockout_duration_mins": lockDuration / 60,
				"locked_until":          time.Unix(newLockedUntil, 0).Format(time.RFC3339),
			}).Warn("Account locked due to failed login attempts")

			// Notify via callback if set
			logrus.WithField("callback_set", am.userLockedCallback != nil).Info("Checking user locked callback")
			if am.userLockedCallback != nil {
				user, err := am.store.GetUserByID(userID)
				if err != nil {
					logrus.WithError(err).Error("Failed to get user for callback")
				} else if user != nil {
					logrus.WithField("user_id", userID).Info("Calling user locked callback")
					am.userLockedCallback(user)

					// Log audit event for automatic account lock
					am.logAuditEvent(ctx, &audit.AuditEvent{
						TenantID:     user.TenantID,
						UserID:       user.ID,
						Username:     user.Username,
						EventType:    audit.EventTypeUserBlocked,
						ResourceType: audit.ResourceTypeUser,
						ResourceID:   user.ID,
						ResourceName: user.Username,
						Action:       audit.ActionBlock,
						Status:       audit.StatusSuccess,
						IPAddress:    ip,
						Details: map[string]interface{}{
							"reason":           "max_failed_attempts",
							"failed_attempts":  failedAttempts,
							"duration_minutes": lockDuration / 60,
						},
					})
				} else {
					logrus.Warn("User is nil, cannot call callback")
				}
			} else {
				logrus.Warn("User locked callback is NOT set")
			}
		}
	}

	// Log audit event for failed login
	user, _ := am.store.GetUserByID(userID)
	if user != nil {
		am.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:  user.TenantID,
			UserID:    user.ID,
			Username:  user.Username,
			EventType: audit.EventTypeLoginFailed,
			Action:    audit.ActionLogin,
			Status:    audit.StatusFailed,
			IPAddress: ip,
			Details: map[string]interface{}{
				"failed_attempts": failedAttempts,
			},
		})
	}

	return nil
}

// RecordSuccessfulLogin records a successful login and resets failed attempts
func (am *authManager) RecordSuccessfulLogin(ctx context.Context, userID string) error {
	// Reset failed attempts
	err := am.store.ResetFailedLoginAttempts(userID)
	if err != nil {
		return err
	}

	logrus.WithFields(logrus.Fields{
		"user_id": userID,
	}).Info("Successful login - failed attempts reset")

	return nil
}

// Setup2FA initiates 2FA setup for a user
// Returns the TOTP secret, QR code, and URL for the user to scan
func (m *authManager) Setup2FA(ctx context.Context, userID string) (*TOTPSetup, error) {
	// Get user to retrieve username
	user, err := m.store.GetUserByID(userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	// Generate TOTP secret
	issuer := "MaxIOFS"
	setup, err := Generate2FASecret(user.Username, issuer)
	if err != nil {
		return nil, fmt.Errorf("failed to generate 2FA secret: %w", err)
	}

	return setup, nil
}

// Enable2FA enables 2FA for a user after verifying the TOTP code
// Returns backup codes that the user MUST save
func (m *authManager) Enable2FA(ctx context.Context, userID, code string, secret string) ([]string, error) {
	enabled, _, err := m.Get2FAStatus(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("failed to read 2FA status: %w", err)
	}
	if enabled {
		return nil, ErrTwoFactorAlreadyEnabled
	}

	// Verify the TOTP code
	if !VerifyTOTPCode(secret, code) {
		return nil, ErrInvalid2FACode
	}

	// Generate backup codes
	backupCodes, err := GenerateBackupCodes()
	if err != nil {
		return nil, fmt.Errorf("failed to generate backup codes: %w", err)
	}

	// Hash backup codes for storage
	hashedCodes := make([]string, len(backupCodes))
	for i, code := range backupCodes {
		hashed, err := HashBackupCode(code)
		if err != nil {
			return nil, fmt.Errorf("failed to hash backup code: %w", err)
		}
		hashedCodes[i] = hashed
	}

	// Update user in database
	err = m.store.Enable2FA(ctx, userID, secret, hashedCodes)
	if err != nil {
		return nil, fmt.Errorf("failed to enable 2FA: %w", err)
	}

	// Log audit event for 2FA enabled
	user, _ := m.store.GetUserByID(userID)
	if user != nil {
		m.logAuditEvent(ctx, &audit.AuditEvent{
			TenantID:     user.TenantID,
			UserID:       user.ID,
			Username:     user.Username,
			EventType:    audit.EventType2FAEnabled,
			ResourceType: audit.ResourceTypeUser,
			ResourceID:   user.ID,
			ResourceName: user.Username,
			Action:       audit.ActionEnable,
			Status:       audit.StatusSuccess,
		})
	}

	m.usersChanged()
	return backupCodes, nil
}

// Disable2FA disables 2FA for a user
// Only global admins can disable 2FA for other users
func (m *authManager) Disable2FA(ctx context.Context, userID, requestingUserID string, isGlobalAdmin bool) error {
	// If disabling for another user, must be global admin
	if userID != requestingUserID && !isGlobalAdmin {
		return fmt.Errorf("only global administrators can disable 2FA for other users")
	}

	// Get user info before disabling
	user, err := m.store.GetUserByID(userID)
	if err != nil {
		return fmt.Errorf("failed to get user: %w", err)
	}

	err = m.store.Disable2FA(ctx, userID)
	if err != nil {
		return fmt.Errorf("failed to disable 2FA: %w", err)
	}

	// Log audit event for 2FA disabled
	details := make(map[string]interface{})
	if userID != requestingUserID {
		requestingUser, _ := m.store.GetUserByID(requestingUserID)
		if requestingUser != nil {
			details["disabled_by_admin"] = requestingUser.Username
		}
	}

	m.logAuditEvent(ctx, &audit.AuditEvent{
		TenantID:     user.TenantID,
		UserID:       user.ID,
		Username:     user.Username,
		EventType:    audit.EventType2FADisabled,
		ResourceType: audit.ResourceTypeUser,
		ResourceID:   user.ID,
		ResourceName: user.Username,
		Action:       audit.ActionDisable,
		Status:       audit.StatusSuccess,
		Details:      details,
	})

	m.usersChanged()
	return nil
}

// Verify2FACode verifies a TOTP code or backup code for a user
// Returns true if valid, false otherwise
func (m *authManager) Verify2FACode(ctx context.Context, userID, code string) (bool, error) {
	user, err := m.store.GetUserWith2FA(ctx, userID)
	if err != nil {
		return false, fmt.Errorf("failed to get user: %w", err)
	}
	if !user.TwoFactorEnabled {
		return false, fmt.Errorf("2FA is not enabled for this user")
	}
	if !IsBackupCode(code) {
		return VerifyTOTPCode(user.TwoFactorSecret, code), nil
	}

	hashed, ok := matchingBackupCode(user.BackupCodes, code)
	if !ok {
		return false, nil
	}
	switch err := m.store.MarkBackupCodeUsed(ctx, userID, hashed); {
	case errors.Is(err, errBackupCodeSpent):
		return false, nil
	case err != nil:
		return false, err
	}
	m.usersChanged()
	return true, nil
}

// matchingBackupCode returns the hash among hashes that code matches.
func matchingBackupCode(hashes []string, code string) (string, bool) {
	for _, hashed := range hashes {
		if VerifyBackupCode(code, hashed) {
			return hashed, true
		}
	}
	return "", false
}

// RegenerateBackupCodes generates new backup codes for a user
func (m *authManager) RegenerateBackupCodes(ctx context.Context, userID string) ([]string, error) {
	// Generate new backup codes
	backupCodes, err := GenerateBackupCodes()
	if err != nil {
		return nil, fmt.Errorf("failed to generate backup codes: %w", err)
	}

	// Hash backup codes
	hashedCodes := make([]string, len(backupCodes))
	for i, code := range backupCodes {
		hashed, err := HashBackupCode(code)
		if err != nil {
			return nil, fmt.Errorf("failed to hash backup code: %w", err)
		}
		hashedCodes[i] = hashed
	}

	// Update user in database
	err = m.store.UpdateBackupCodes(ctx, userID, hashedCodes)
	if err != nil {
		return nil, fmt.Errorf("failed to update backup codes: %w", err)
	}

	m.usersChanged()
	return backupCodes, nil
}

// Get2FAStatus returns the 2FA status for a user
func (m *authManager) Get2FAStatus(ctx context.Context, userID string) (bool, int64, error) {
	user, err := m.store.GetUserByID(userID)
	if err != nil {
		return false, 0, fmt.Errorf("failed to get user: %w", err)
	}

	return user.TwoFactorEnabled, user.TwoFactorSetupAt, nil
}

// --- Capability management (authManager wrappers) ---

// HasCapability answers whether a user may perform a kind of operation at
// all, from its permission set. A capability names a group of actions.
func (m *authManager) HasCapability(ctx context.Context, userID string, roles []string, capability string) (bool, error) {
	set, err := m.resolvePolicySet(ctx, userID, roles)
	if err != nil {
		return false, err
	}
	return setGrantsCapability(set, capability), nil
}

// setGrantsCapability reports whether a permission set allows any of the
// actions the capability names. Any, not all: a policy granting only
// s3:GetObject may download. Whether on this bucket is CheckBucketAccess's
// question.
func setGrantsCapability(set *PolicySet, capability string) bool {
	for _, name := range PoliciesForCapability(capability) {
		entry, ok := CatalogEntry(name)
		if !ok {
			continue
		}
		for _, action := range entry.Actions {
			if set.AllowsAnywhere(action) {
				return true
			}
		}
	}
	return false
}

// CheckCapabilityInContext is a convenience helper for handlers — returns true when the
// user in ctx has the given capability. Admin role always returns true.
func CheckCapabilityInContext(ctx context.Context, am Manager, capability string) bool {
	user, ok := GetUserFromContext(ctx)
	if !ok {
		return false
	}
	allowed, err := am.HasCapability(ctx, user.ID, user.Roles, capability)
	if err != nil {
		return false
	}
	return allowed
}
