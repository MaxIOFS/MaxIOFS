package idp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

var (
	errSecretRequired = errors.New("an encryption secret is required")
	errUnreadable     = errors.New("neither secret decrypts it")
)

// reencrypt is value, encrypted with from, as encrypted with to. It is value
// itself when from is to or to encrypts it already, and errUnreadable when
// neither does.
func reencrypt(value, from, to string) (string, error) {
	plain, err := Decrypt(value, from)
	if err != nil {
		if _, err := Decrypt(value, to); err != nil {
			return value, errUnreadable
		}
		return value, nil
	}
	if from == to {
		return value, nil
	}
	return Encrypt(plain, to)
}

// ReencryptSecrets rewrites, inside tx, the bind passwords and client secrets
// encrypted with from as encrypted with to, and names the ones neither
// decrypts. With from equal to to it only names them.
func ReencryptSecrets(ctx context.Context, tx *sql.Tx, from, to string) ([]string, error) {
	if from == "" || to == "" {
		return nil, errSecretRequired
	}
	providers, err := storedProviders(ctx, tx)
	if err != nil {
		return nil, err
	}
	var unreadable []string
	for _, p := range providers {
		config, names, err := reencryptConfig(p, from, to)
		if err != nil {
			return nil, err
		}
		unreadable = append(unreadable, names...)
		if config == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE identity_providers SET config = ? WHERE id = ?`, config, p.id); err != nil {
			return nil, err
		}
	}
	return unreadable, nil
}

type storedProvider struct{ id, name, config string }

func storedProviders(ctx context.Context, tx *sql.Tx) ([]storedProvider, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, name, config FROM identity_providers`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var providers []storedProvider
	for rows.Next() {
		var p storedProvider
		if err := rows.Scan(&p.id, &p.name, &p.config); err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	return providers, rows.Err()
}

// reencryptConfig is p's config with its secrets re-encrypted, or "" when none
// is rewritten, and the names of the secrets neither secret decrypts.
func reencryptConfig(p storedProvider, from, to string) (string, []string, error) {
	var config ProviderConfig
	if err := json.Unmarshal([]byte(p.config), &config); err != nil {
		return "", nil, fmt.Errorf("identity provider %s: %w", p.name, err)
	}
	changed := false
	var unreadable []string
	for _, s := range secretsOf(&config) {
		if *s.value == "" {
			continue
		}
		out, err := reencrypt(*s.value, from, to)
		switch {
		case errors.Is(err, errUnreadable):
			unreadable = append(unreadable, fmt.Sprintf("identity provider %s (%s)", p.name, s.what))
		case err != nil:
			return "", nil, err
		case out != *s.value:
			*s.value, changed = out, true
		}
	}
	if !changed {
		return "", unreadable, nil
	}
	data, err := json.Marshal(config)
	return string(data), unreadable, err
}

type secret struct {
	value *string
	what  string
}

// secretsOf is the secrets a provider's config keeps encrypted.
func secretsOf(config *ProviderConfig) []secret {
	var secrets []secret
	if config.LDAP != nil {
		secrets = append(secrets, secret{&config.LDAP.BindPassword, "LDAP bind password"})
	}
	if config.OAuth2 != nil {
		secrets = append(secrets, secret{&config.OAuth2.DirectoryKey, "directory key"}, secret{&config.OAuth2.ClientSecret, "OAuth client secret"})
	}
	return secrets
}

// ReencryptSessionTokens rewrites, inside tx, the providers' refresh tokens
// kept with the console sessions as encrypted with to. A session whose token
// neither secret decrypts is ended: it could no longer be asked about.
func ReencryptSessionTokens(ctx context.Context, tx *sql.Tx, from, to string) ([]string, error) {
	if from == "" || to == "" {
		return nil, errSecretRequired
	}
	tokens, err := sessionTokens(ctx, tx)
	if err != nil {
		return nil, err
	}
	// A rewrite is later than the session's last change, or another node's
	// copy from before it would replace it.
	now := time.Now()
	for id, token := range tokens {
		out, err := reencrypt(token, from, to)
		switch {
		case errors.Is(err, errUnreadable):
			_, err = tx.ExecContext(ctx, `UPDATE console_sessions SET idp_refresh_token = '', revoked_at = ?,
				revoked_reason = 'the encryption secret changed', updated_at = MAX(?, updated_at + 1) WHERE id = ? AND revoked_at = 0`,
				now.Unix(), now.UnixNano(), id)
		case err == nil && out != token:
			_, err = tx.ExecContext(ctx, `UPDATE console_sessions SET idp_refresh_token = ?, updated_at = MAX(?, updated_at + 1) WHERE id = ?`,
				out, now.UnixNano(), id)
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, nil
}

// sessionTokens are the providers' refresh tokens kept with the console
// sessions, by session.
func sessionTokens(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, idp_refresh_token FROM console_sessions WHERE idp_refresh_token != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tokens := make(map[string]string)
	for rows.Next() {
		var id, token string
		if err := rows.Scan(&id, &token); err != nil {
			return nil, err
		}
		tokens[id] = token
	}
	return tokens, rows.Err()
}
