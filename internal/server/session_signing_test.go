package server

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A console token is signed with a key of the encryption secret, which is
// random and the cluster's: a token signed with the JWT secret alone, as every
// server that left jwt_secret empty shared it, is refused. One the server
// issues is taken.
func TestATokenSignedWithTheJWTSecretAloneIsRefused(t *testing.T) {
	server := getSharedServer()
	ctx := context.Background()
	admin, err := server.authManager.GetUserByUsername(ctx, "admin")
	require.NoError(t, err)
	var jwtSecret string
	require.NoError(t, server.db.QueryRowContext(ctx, `SELECT value FROM system_settings WHERE key = 'jwt_secret'`).Scan(&jwtSecret))

	now := time.Now()
	claims := auth.JWTClaims{
		RegisteredClaims: jwt.RegisteredClaims{Issuer: "maxiofs", Subject: admin.ID, Audience: jwt.ClaimStrings{"maxiofs-api"},
			ExpiresAt: jwt.NewNumericDate(now.Add(time.Hour)), IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now)},
		UserID: admin.ID, AccessKey: admin.Username, Roles: admin.Roles, TokenType: auth.TokenTypeAccess,
	}
	for name, secret := range map[string]string{"the stored JWT secret": jwtSecret, "the old default": "abcdefghijklmnopqrstuvwxyzABCDEF"} {
		forged, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
		require.NoError(t, err)
		_, err = server.authManager.ValidateJWT(ctx, forged)
		assert.ErrorIs(t, err, auth.ErrInvalidToken, name)
	}

	issued, err := server.authManager.GenerateJWT(ctx, admin)
	require.NoError(t, err)
	user, err := server.authManager.ValidateJWT(ctx, issued)
	require.NoError(t, err)
	assert.Equal(t, admin.ID, user.ID)
}
