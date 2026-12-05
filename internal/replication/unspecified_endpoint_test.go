package replication

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An endpoint at an unspecified address reaches this machine: it is refused
// where the rule is set and where the connection is made, IPv4 or IPv6.
func TestAnEndpointAtAnUnspecifiedAddressIsRefused(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "[::]"} {
		assert.Error(t, validateReplicationEndpoint("http://"+host+":9000", false), host)

		conn, err := ssrfBlockingReplicationDialer()(context.Background(), "tcp", host+":9000")
		if conn != nil {
			_ = conn.Close()
		}
		require.Error(t, err, host)
		assert.Contains(t, err.Error(), "private/internal", host)
	}
}
