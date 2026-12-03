package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base64"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request signed with Signature V2 is good 15 minutes either side of the
// server's time, as AWS takes it and as V4 is: one captured cannot be sent
// again later. Its time is its x-amz-date, else its Date, as its string to
// sign takes them; one with neither is refused.
func TestASigV2RequestIsGoodFifteenMinutes(t *testing.T) {
	managerInterface, tmpDir := setupTestAuthManager(t)
	defer cleanupTestAuthManager(t, tmpDir)
	manager := managerInterface.(*authManager)
	ctx := context.Background()
	user := &User{Username: "v2user", Email: "v2@example.com", Password: "password123", Roles: []string{"user"}}
	require.NoError(t, managerInterface.CreateUser(ctx, user))
	key, err := managerInterface.GenerateAccessKey(ctx, user.ID)
	require.NoError(t, err)

	signed := func(headers map[string]string) *http.Request {
		req, _ := http.NewRequest(http.MethodGet, "/bucket/object.txt", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		mac := hmac.New(sha1.New, []byte(key.SecretAccessKey))
		mac.Write([]byte(manager.createStringToSignV2(req)))
		req.Header.Set("Authorization", "AWS "+key.AccessKeyID+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
		return req
	}
	at := func(d time.Duration) string { return time.Now().Add(d).UTC().Format(http.TimeFormat) }

	refused := map[string]map[string]string{
		"20 minutes old":    {"Date": at(-20 * time.Minute)},
		"20 minutes ahead":  {"Date": at(20 * time.Minute)},
		"without a time":    {},
		"an old x-amz-date": {"Date": at(0), "X-Amz-Date": at(-20 * time.Minute)},
	}
	for name, headers := range refused {
		_, err := managerInterface.ValidateS3SignatureV2(ctx, signed(headers))
		assert.ErrorIs(t, err, ErrTimestampSkew, name)
	}

	taken := map[string]map[string]string{
		"now":                         {"Date": at(0)},
		"10 minutes old":              {"Date": at(-10 * time.Minute)},
		"with a numeric zone":         {"Date": time.Now().UTC().Format(time.RFC1123Z)},
		"an old Date, x-amz-date now": {"Date": at(-time.Hour), "X-Amz-Date": at(0)},
	}
	for name, headers := range taken {
		got, err := managerInterface.ValidateS3SignatureV2(ctx, signed(headers))
		require.NoError(t, err, name)
		assert.Equal(t, user.ID, got.ID, name)
	}
}
