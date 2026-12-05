package server

import (
	"net/http"
	"testing"

	"github.com/maxiofs/maxiofs/internal/config"
	"github.com/stretchr/testify/assert"
)

// The servers listen where the configuration says, the cluster's on port
// 8082 unless another is set, and none waits on a client for ever.
func TestTheServersListenWhereSetAndWaitOnNoClientForEver(t *testing.T) {
	for _, tc := range []struct{ listen, want string }{{"", ":8082"}, {"10.0.0.1:9000", "10.0.0.1:9000"}} {
		cfg := &config.Config{Listen: ":8080", ConsoleListen: ":8081", ClusterListen: tc.listen}
		api, console, cluster := newHTTPServers(cfg, &NotificationHub{})
		assert.Equal(t, ":8080", api.Addr)
		assert.Equal(t, ":8081", console.Addr)
		assert.Equal(t, tc.want, cluster.Addr)
		for _, srv := range []*http.Server{api, console, cluster} {
			assert.Positive(t, srv.ReadHeaderTimeout, srv.Addr)
			assert.Positive(t, srv.IdleTimeout, srv.Addr)
		}
	}
}
