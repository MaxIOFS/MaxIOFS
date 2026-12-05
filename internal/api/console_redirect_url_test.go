package api

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

// A browser sent from the S3 port to the console goes to the host it asked
// for, on the console's port, 8081 when it names none. An IPv6 host is
// written as a URL names one.
func TestTheConsoleURLOfABrowsersRequest(t *testing.T) {
	for _, tc := range []struct {
		listen, host string
		secure       bool
		want         string
	}{
		{":9001", "s3.lan:8080", false, "http://s3.lan:9001/"},
		{"0.0.0.0:9001", "s3.lan", true, "https://s3.lan:9001/"},
		{"", "10.0.0.2:8080", false, "http://10.0.0.2:8081/"},
		{"not an address", "s3.lan", false, "http://s3.lan:8081/"},
		{"[::]:9001", "[fd00::1]:8080", false, "http://[fd00::1]:9001/"},
		{":9001", "[fd00::1]", false, "http://[fd00::1]:9001/"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = tc.host
		if tc.secure {
			r.TLS = &tls.ConnectionState{}
		}
		h := &Handler{consoleListen: tc.listen}
		assert.Equal(t, tc.want, h.fallbackConsoleURLFromRequest(r), "%+v", tc)
	}
}
