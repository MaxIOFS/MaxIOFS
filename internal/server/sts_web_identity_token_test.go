package server

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A web identity is the provider's ID token for this client, as AWS takes it:
// an access token, an ID token for another client, from another issuer or
// expired signs nobody in.
func TestAWebIdentityIsAnIDTokenForThisClient(t *testing.T) {
	n := newSSONode(t)
	resolve := func(token string) error {
		_, err := n.server.resolveWebIdentity(context.Background(), httptest.NewRequest("POST", "/", nil), n.provider, token)
		return err
	}
	refused := map[string]string{
		"an access token":        "at",
		"one for another client": n.issuer.idToken(t, map[string]any{"aud": "another-app"}),
		"one expired":            n.issuer.idToken(t, map[string]any{"exp": time.Now().Add(-time.Minute).Unix()}),
		"one of another issuer":  startTestIssuer(t).idToken(t, nil),
		"one of another key":     n.issuer.idToken(t, map[string]any{"iss": "http://127.0.0.1:1"}),
	}
	for name, token := range refused {
		var denied *federationDenied
		assert.ErrorAs(t, resolve(token), &denied, name)
	}
	require.NoError(t, resolve(n.issuer.idToken(t, nil)))
}
