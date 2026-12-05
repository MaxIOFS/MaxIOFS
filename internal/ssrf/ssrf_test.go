package ssrf

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlocked(t *testing.T) {
	for addr, blocked := range map[string]bool{
		"127.0.0.1": true, "127.255.255.255": true, "::1": true, "0.0.0.0": true, "0.1.2.3": true, "::": true,
		"10.0.0.1": true, "172.16.0.1": true, "172.31.255.255": true, "192.168.1.1": true,
		"100.100.100.200": true, "100.64.0.1": true, "169.254.169.254": true, "fe80::1": true, "ff02::1": true,
		"fc00::1": true, "fd00::1": true, "::ffff:127.0.0.1": true, "::ffff:10.0.0.1": true,
		"172.32.0.1": false, "100.128.0.1": false, "100.63.255.255": false, "8.8.8.8": false, "2001:db8::1": false,
		"1.1.1.1": false, "52.94.76.1": false, "2606:4700:4700::1111": false,
	} {
		assert.Equal(t, blocked, Blocked(net.ParseIP(addr)), addr)
	}
	assert.False(t, Blocked(nil))
}

// A host is dialed only when none of its addresses is blocked; one that is
// not dialed is refused before any connection.
func TestDialContext(t *testing.T) {
	dial := DialContext(&net.Dialer{Timeout: time.Second})
	for _, addr := range []string{"127.0.0.1:9", "[::]:9", "localhost:9"} {
		_, err := dial(context.Background(), "tcp", addr)
		assert.ErrorIs(t, err, ErrBlocked, addr)
	}
	_, err := dial(context.Background(), "tcp", "no port")
	assert.Error(t, err)
	_, err = dial(context.Background(), "tcp", "no-such-host.invalid:80")
	assert.Error(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err = dial(ctx, "tcp", "192.0.2.1:9")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBlocked, "a public address is dialed")
}
