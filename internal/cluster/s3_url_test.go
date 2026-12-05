package cluster

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A node's S3 API is reached at its API URL, or, without one that parses, at
// its endpoint's host on port 8080. An IPv6 host is written as a URL names
// one.
func TestANodesS3URL(t *testing.T) {
	for _, tc := range []struct{ apiURL, endpoint, want string }{
		{"http://10.0.0.2:8080/x?y=1#z", "", "http://10.0.0.2:8080"},
		{"https://node1.internal", "", "https://node1.internal"},
		{"http://[fd00::2]:8080", "", "http://[fd00::2]:8080"},
		{"http://fd00::2:8080", "https://[fd00::2]:8082", "http://[fd00::2]:8080"},
		{"", "https://10.0.0.2:8082", "http://10.0.0.2:8080"},
		{"", "https://[fd00::2]:8082", "http://[fd00::2]:8080"},
		{"not a url", "https://10.0.0.2:8082", "http://10.0.0.2:8080"},
		{"", "", ""},
		{"", "https://:8082", ""},
	} {
		assert.Equal(t, tc.want, buildInternalS3URL(&Node{APIURL: tc.apiURL, Endpoint: tc.endpoint}), "%+v", tc)
	}
}
