package idp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/sirupsen/logrus"
)

// Manager orchestrates identity provider operations
type Manager struct {
	store     *Store
	secret    func() string             // returns the key bind passwords and client secrets are encrypted with
	providers map[string]cachedProvider // Provider instances, with the stored row each was built from
	mu        sync.RWMutex
}

// cachedProvider is a provider instance and the stored row it was built from.
type cachedProvider struct {
	provider Provider
	version  string
}

// providerVersion is what a provider instance depends on in its stored row.
// The secrets are compared as stored, encrypted.
func providerVersion(idp *IdentityProvider) string {
	data, _ := json.Marshal(struct {
		Type      string
		Status    string
		Config    ProviderConfig
		UpdatedAt int64
	}{idp.Type, idp.Status, idp.Config, idp.UpdatedAt})
	return string(data)
}

// cryptoSecret is the current key; none leaves secrets unencrypted.
func (m *Manager) cryptoSecret() string {
	if m.secret == nil {
		return ""
	}
	return m.secret()
}

// NewManager creates a new IDP manager
func NewManager(store *Store, secret func() string) *Manager {
	return &Manager{
		store:     store,
		secret:    secret,
		providers: make(map[string]cachedProvider),
	}
}

// generateID generates a new unique ID with the given prefix
func generateID(prefix string) string {
	b := make([]byte, 8)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// CreateProvider creates a new identity provider
func (m *Manager) CreateProvider(ctx context.Context, idp *IdentityProvider) error {
	if err := refusedConfig(idp, m.cryptoSecret()); err != nil {
		return err
	}
	if idp.ID == "" {
		idp.ID = generateID("idp-")
	}

	now := time.Now().Unix()
	idp.CreatedAt = now
	idp.UpdatedAt = now

	if idp.Status == "" {
		idp.Status = StatusTesting
	}

	// Encrypt sensitive fields before storage
	if err := m.encryptConfig(&idp.Config); err != nil {
		return fmt.Errorf("failed to encrypt config: %w", err)
	}

	if err := m.store.CreateProvider(idp); err != nil {
		return err
	}

	// Decrypt back for the caller
	m.decryptConfig(&idp.Config)

	logrus.WithFields(logrus.Fields{
		"id":   idp.ID,
		"name": idp.Name,
		"type": idp.Type,
	}).Info("Identity provider created")

	return nil
}

// UpdateProvider updates an existing identity provider
func (m *Manager) UpdateProvider(ctx context.Context, idp *IdentityProvider) error {
	if err := refusedConfig(idp, m.cryptoSecret()); err != nil {
		return err
	}
	idp.UpdatedAt = time.Now().Unix()

	// Encrypt sensitive fields before storage
	if err := m.encryptConfig(&idp.Config); err != nil {
		return fmt.Errorf("failed to encrypt config: %w", err)
	}

	if err := m.store.UpdateProvider(idp); err != nil {
		return err
	}

	// Invalidate cached provider
	m.mu.Lock()
	delete(m.providers, idp.ID)
	m.mu.Unlock()

	// Decrypt back for the caller
	m.decryptConfig(&idp.Config)

	logrus.WithField("id", idp.ID).Info("Identity provider updated")
	return nil
}

// DeleteProvider removes an identity provider
func (m *Manager) DeleteProvider(ctx context.Context, providerID string) error {
	if err := m.store.DeleteProvider(providerID); err != nil {
		return err
	}

	m.mu.Lock()
	delete(m.providers, providerID)
	m.mu.Unlock()

	logrus.WithField("id", providerID).Info("Identity provider deleted")
	return nil
}

// GetProvider retrieves an identity provider by ID
func (m *Manager) GetProvider(ctx context.Context, providerID string) (*IdentityProvider, error) {
	idp, err := m.store.GetProvider(providerID)
	if err != nil {
		return nil, err
	}

	// Decrypt sensitive fields for the caller
	m.decryptConfig(&idp.Config)
	return idp, nil
}

// GetProviderMasked retrieves a provider with secrets masked (for API responses)
func (m *Manager) GetProviderMasked(ctx context.Context, providerID string) (*IdentityProvider, error) {
	idp, err := m.store.GetProvider(providerID)
	if err != nil {
		return nil, err
	}

	// Mask secrets instead of decrypting
	m.maskConfig(&idp.Config)
	return idp, nil
}

// ListProviders lists identity providers
func (m *Manager) ListProviders(ctx context.Context, tenantID string) ([]*IdentityProvider, error) {
	providers, err := m.store.ListProviders(tenantID)
	if err != nil {
		return nil, err
	}

	// Mask secrets in the response
	for _, p := range providers {
		m.maskConfig(&p.Config)
	}

	return providers, nil
}

// ListActiveOAuthProviders lists active OAuth providers for login page
func (m *Manager) ListActiveOAuthProviders(ctx context.Context) ([]*IdentityProvider, error) {
	providers, err := m.store.ListActiveOAuthProviders()
	if err != nil {
		return nil, err
	}

	// Only return minimal info needed for login buttons
	for _, p := range providers {
		m.maskConfig(&p.Config)
	}

	return providers, nil
}

// ReadsDirectory reports whether a provider's directory can be read: an LDAP
// directory, a Keycloak realm, a Google Workspace or a Microsoft tenant.
func (m *Manager) ReadsDirectory(ctx context.Context, providerID string) bool {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return false
	}
	reader, ok := provider.(DirectoryReader)
	return ok && reader.ReadsDirectory()
}

// TestConnection checks a provider's configuration against it, step by step.
func (m *Manager) TestConnection(ctx context.Context, providerID string) ([]Check, error) {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.TestConnection(ctx), nil
}

// SearchUsers searches for users in an external directory
func (m *Manager) SearchUsers(ctx context.Context, providerID, query string, limit int) ([]ExternalUser, error) {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.SearchUsers(ctx, query, limit)
}

// SearchGroups searches for groups in an external directory
func (m *Manager) SearchGroups(ctx context.Context, providerID, query string, limit int) ([]ExternalGroup, error) {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.SearchGroups(ctx, query, limit)
}

// GetGroupMembers returns members of a specific group
func (m *Manager) GetGroupMembers(ctx context.Context, providerID, groupID string) ([]ExternalUser, error) {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.GetGroupMembers(ctx, groupID)
}

// ErrProviderInactive is the error of a sign-in through a provider turned
// inactive: it signs nobody in.
var ErrProviderInactive = errors.New("the identity provider is inactive")

// signInProvider is the provider a sign-in goes through, refused when the
// provider is inactive, as RevalidateSession ends the sign-ins it had.
func (m *Manager) signInProvider(providerID string) (Provider, error) {
	stored, err := m.store.GetProvider(providerID)
	if err != nil {
		return nil, err
	}
	if stored.Status == StatusInactive {
		return nil, ErrProviderInactive
	}
	return m.getOrCreateProvider(providerID)
}

// AuthenticateExternal authenticates a user against an external provider
func (m *Manager) AuthenticateExternal(ctx context.Context, providerID, username, password string) (*ExternalUser, error) {
	provider, err := m.signInProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.AuthenticateUser(ctx, username, password)
}

// GetOAuthAuthURL gets the OAuth authorization URL for a provider
func (m *Manager) GetOAuthAuthURL(ctx context.Context, providerID, state, loginHint string) (string, error) {
	provider, err := m.signInProvider(providerID)
	if err != nil {
		return "", err
	}

	return provider.GetAuthURL(state, loginHint)
}

// FindOAuthProvidersByPreset returns all active OAuth providers matching a preset type
func (m *Manager) FindOAuthProvidersByPreset(ctx context.Context, preset string) ([]*IdentityProvider, error) {
	providers, err := m.store.ListActiveOAuthProviders()
	if err != nil {
		return nil, err
	}

	var result []*IdentityProvider
	for _, p := range providers {
		pPreset := "custom"
		if p.Config.OAuth2 != nil && p.Config.OAuth2.Preset != "" {
			pPreset = p.Config.OAuth2.Preset
		}
		if pPreset == preset {
			result = append(result, p)
		}
	}

	return result, nil
}

// HandleOAuthCallback exchanges an OAuth code for user info
func (m *Manager) HandleOAuthCallback(ctx context.Context, providerID, code string) (*ExternalUser, error) {
	provider, err := m.signInProvider(providerID)
	if err != nil {
		return nil, err
	}

	return provider.ExchangeCode(ctx, code)
}

// RevalidateSession asks the provider whether the user of grant may stay
// signed in. A provider deleted or turned inactive ended every sign-in; one
// that cannot tell answers nil.
func (m *Manager) RevalidateSession(ctx context.Context, providerID string, grant Grant) (*ExternalUser, error) {
	provider, err := m.sessionProvider(providerID)
	if err != nil {
		return nil, err
	}
	revalidator, ok := provider.(SessionRevalidator)
	if !ok {
		return nil, nil
	}
	return revalidator.Revalidate(ctx, grant)
}

// SignInsEnded is, as ErrSessionEnded, the end of every sign-in providerID
// gave: it was deleted, turned inactive, or is configured as it may not be.
func (m *Manager) SignInsEnded(ctx context.Context, providerID string) error {
	_, err := m.sessionProvider(providerID)
	return err
}

// sessionProvider is the provider the sign-ins it gave are asked about, or
// ErrSessionEnded when it ended them all.
func (m *Manager) sessionProvider(providerID string) (Provider, error) {
	stored, err := m.store.GetProvider(providerID)
	if errors.Is(err, ErrProviderNotFound) {
		return nil, fmt.Errorf("%w: the identity provider was deleted", ErrSessionEnded)
	}
	if err != nil {
		return nil, err
	}
	if stored.Status == StatusInactive {
		return nil, fmt.Errorf("%w: the identity provider is inactive", ErrSessionEnded)
	}
	provider, err := m.getOrCreateProvider(providerID)
	if errors.Is(err, ErrInvalidConfig) {
		return nil, fmt.Errorf("%w: %w", ErrSessionEnded, err)
	}
	return provider, err
}

// refusedConfig is the refusal of a configuration provider may not have; nil
// for any other.
func refusedConfig(provider *IdentityProvider, cryptoSecret string) error {
	if _, err := NewProvider(provider, cryptoSecret); errors.Is(err, ErrInvalidConfig) {
		return err
	}
	return nil
}

// VerifyLogoutToken checks a back-channel logout token a provider sent and
// gives the subject and the session it ends.
func (m *Manager) VerifyLogoutToken(ctx context.Context, providerID, token string) (string, string, error) {
	provider, err := m.getOrCreateProvider(providerID)
	if err != nil {
		return "", "", err
	}
	verifier, ok := provider.(LogoutVerifier)
	if !ok {
		return "", "", fmt.Errorf("identity provider %s does not send back-channel logouts", providerID)
	}
	return verifier.VerifyLogoutToken(ctx, token)
}

// AuthenticateWithIDToken resolves the external user of an ID token the
// provider issued for this client. Only OAuth2 providers take one; anything
// else is an error rather than a silent success.
func (m *Manager) AuthenticateWithIDToken(ctx context.Context, providerID, idToken string) (*ExternalUser, error) {
	provider, err := m.signInProvider(providerID)
	if err != nil {
		return nil, err
	}

	authenticator, ok := provider.(IDTokenAuthenticator)
	if !ok {
		return nil, fmt.Errorf("provider %s does not support token authentication", providerID)
	}

	return authenticator.AuthenticateWithIDToken(ctx, idToken)
}

// CreateGroupMapping creates a new group mapping
func (m *Manager) CreateGroupMapping(ctx context.Context, mapping *GroupMapping) error {
	if mapping.ID == "" {
		mapping.ID = generateID("gmap-")
	}

	now := time.Now().Unix()
	mapping.CreatedAt = now
	mapping.UpdatedAt = now

	return m.store.CreateGroupMapping(mapping)
}

// UpdateGroupMapping updates a group mapping
func (m *Manager) UpdateGroupMapping(ctx context.Context, mapping *GroupMapping) error {
	mapping.UpdatedAt = time.Now().Unix()
	return m.store.UpdateGroupMapping(mapping)
}

// DeleteGroupMapping deletes a group mapping
func (m *Manager) DeleteGroupMapping(ctx context.Context, mappingID string) error {
	return m.store.DeleteGroupMapping(mappingID)
}

// GetGroupMapping retrieves a group mapping by ID
func (m *Manager) GetGroupMapping(ctx context.Context, mappingID string) (*GroupMapping, error) {
	return m.store.GetGroupMapping(mappingID)
}

// ListGroupMappings lists group mappings for a provider
func (m *Manager) ListGroupMappings(ctx context.Context, providerID string) ([]*GroupMapping, error) {
	return m.store.ListGroupMappings(providerID)
}

// CountLinkedUsers returns the number of users linked to a provider
func (m *Manager) CountLinkedUsers(ctx context.Context, providerID, providerType string) (int, error) {
	return m.store.CountUsersWithProvider(providerID, providerType)
}

// Store returns the underlying store for direct access if needed
func (m *Manager) Store() *Store {
	return m.store
}

// getOrCreateProvider returns the provider instance built from the stored row.
// The row is read every time: a change made on another node of a cluster
// reaches this one through the database, not through this cache.
func (m *Manager) getOrCreateProvider(providerID string) (Provider, error) {
	idp, err := m.store.GetProvider(providerID)
	if err != nil {
		m.mu.Lock()
		delete(m.providers, providerID)
		m.mu.Unlock()
		return nil, err
	}
	version := providerVersion(idp)

	m.mu.RLock()
	cached, ok := m.providers[providerID]
	m.mu.RUnlock()
	if ok && cached.version == version {
		return cached.provider, nil
	}

	// Decrypt config
	m.decryptConfig(&idp.Config)

	// Create provider instance
	provider, err := NewProvider(idp, m.cryptoSecret())
	if err != nil {
		return nil, fmt.Errorf("failed to create provider instance: %w", err)
	}

	m.mu.Lock()
	m.providers[providerID] = cachedProvider{provider: provider, version: version}
	m.mu.Unlock()

	return provider, nil
}

// encryptConfig encrypts sensitive fields in the config
func (m *Manager) encryptConfig(config *ProviderConfig) error {
	if config.LDAP != nil && config.LDAP.BindPassword != "" {
		encrypted, err := Encrypt(config.LDAP.BindPassword, m.cryptoSecret())
		if err != nil {
			return err
		}
		config.LDAP.BindPassword = encrypted
	}

	if config.OAuth2 != nil && config.OAuth2.ClientSecret != "" {
		encrypted, err := Encrypt(config.OAuth2.ClientSecret, m.cryptoSecret())
		if err != nil {
			return err
		}
		config.OAuth2.ClientSecret = encrypted
	}

	if config.OAuth2 != nil && config.OAuth2.DirectoryKey != "" {
		encrypted, err := Encrypt(config.OAuth2.DirectoryKey, m.cryptoSecret())
		if err != nil {
			return err
		}
		config.OAuth2.DirectoryKey = encrypted
	}

	return nil
}

// decryptConfig decrypts sensitive fields in the config
func (m *Manager) decryptConfig(config *ProviderConfig) {
	if config.LDAP != nil && config.LDAP.BindPassword != "" {
		decrypted, err := Decrypt(config.LDAP.BindPassword, m.cryptoSecret())
		if err != nil {
			logrus.WithError(err).Warn("Failed to decrypt LDAP bind password")
			return
		}
		config.LDAP.BindPassword = decrypted
	}

	if config.OAuth2 != nil && config.OAuth2.ClientSecret != "" {
		decrypted, err := Decrypt(config.OAuth2.ClientSecret, m.cryptoSecret())
		if err != nil {
			logrus.WithError(err).Warn("Failed to decrypt OAuth client secret")
			return
		}
		config.OAuth2.ClientSecret = decrypted
	}

	if config.OAuth2 != nil && config.OAuth2.DirectoryKey != "" {
		decrypted, err := Decrypt(config.OAuth2.DirectoryKey, m.cryptoSecret())
		if err != nil {
			logrus.WithError(err).Warn("Failed to decrypt the directory key")
			return
		}
		config.OAuth2.DirectoryKey = decrypted
	}
}

// MaskedSecret is what a provider's secret is shown as.
const MaskedSecret = "********"

// maskConfig replaces sensitive fields with a masked value
func (m *Manager) maskConfig(config *ProviderConfig) {
	if config.LDAP != nil && config.LDAP.BindPassword != "" {
		config.LDAP.BindPassword = MaskedSecret
	}

	if config.OAuth2 != nil && config.OAuth2.ClientSecret != "" {
		config.OAuth2.ClientSecret = MaskedSecret
	}

	if config.OAuth2 != nil && config.OAuth2.DirectoryKey != "" {
		config.OAuth2.DirectoryKey = MaskedSecret
	}
}

// KeepMaskedSecrets puts back in updated the secrets of existing that came
// back as they were shown, masked.
func KeepMaskedSecrets(updated, existing *ProviderConfig) {
	if updated.LDAP != nil && existing.LDAP != nil {
		keepMasked(&updated.LDAP.BindPassword, existing.LDAP.BindPassword)
	}
	if updated.OAuth2 != nil && existing.OAuth2 != nil {
		keepMasked(&updated.OAuth2.ClientSecret, existing.OAuth2.ClientSecret)
		keepMasked(&updated.OAuth2.DirectoryKey, existing.OAuth2.DirectoryKey)
	}
}

func keepMasked(sent *string, kept string) {
	if *sent == MaskedSecret {
		*sent = kept
	}
}
