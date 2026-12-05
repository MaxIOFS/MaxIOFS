package server

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A node joined at its console's address is reached, node to node, at that
// host on this node's cluster port, 8082 when it names none. An IPv6 host is
// written as a URL names one.
func TestAJoinedNodesClusterURL(t *testing.T) {
	s := newClusterTestNode(t)
	for _, tc := range []struct{ listen, console, want string }{
		{":9000", "https://10.0.0.2:8081", "https://10.0.0.2:9000"},
		{":9000", "https://[fd00::2]:8081", "https://[fd00::2]:9000"},
		{":9000", "http://node2.lan:8081/x", "https://node2.lan:9000"},
		{"10.0.0.1:", "https://10.0.0.2:8081", "https://10.0.0.2:8082"},
		{"", "https://10.0.0.2:8081", "https://10.0.0.2:8082"},
		{"not an address", "https://10.0.0.2:8081", "https://10.0.0.2:8082"},
	} {
		s.config.ClusterListen = tc.listen
		assert.Equal(t, tc.want, s.remoteClusterURL(tc.console), "%+v", tc)
	}
}
