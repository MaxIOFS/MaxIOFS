package cluster

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A node takes the S3 requests of another at its API URL, or, without one that
// parses, at its endpoint.
func TestWhereANodeTakesS3Requests(t *testing.T) {
	for _, tc := range []struct{ apiURL, endpoint, want string }{
		{"http://10.0.0.2:8080/x?y=1#z", "", "http://10.0.0.2:8080"},
		{"https://10.0.0.2:8082", "https://10.0.0.2:8082", "https://10.0.0.2:8082"},
		{"http://[fd00::2]:8080", "", "http://[fd00::2]:8080"},
		{"http://fd00::2:8080", "https://[fd00::2]:8082", "https://[fd00::2]:8082"},
		{"", "https://10.0.0.2:8082/", "https://10.0.0.2:8082"},
		{"not a url", "https://10.0.0.2:8082", "https://10.0.0.2:8082"},
		{"", "", ""},
	} {
		assert.Equal(t, tc.want, buildInternalS3URL(&Node{APIURL: tc.apiURL, Endpoint: tc.endpoint}), "%+v", tc)
	}
}

// A node takes S3 requests on its cluster port: one that creates a cluster
// says so, and one whose row says otherwise, as an earlier release left it,
// puts it right when it starts, in a change the other nodes take.
func TestANodeSaysItTakesS3RequestsOnItsClusterPort(t *testing.T) {
	db, cleanup := setupTestDB(t)
	defer cleanup()
	m := NewManager(db)
	ctx := context.Background()
	_, err := m.InitializeCluster(ctx, "node-a", "", "https://10.0.0.1:8082")
	require.NoError(t, err)
	stored := func() (apiURL string, changedAt int64) {
		require.NoError(t, db.QueryRow(`SELECT n.api_url, n.changed_at FROM cluster_nodes n JOIN cluster_config c ON c.node_id = n.id`).
			Scan(&apiURL, &changedAt))
		return apiURL, changedAt
	}
	got, _ := stored()
	assert.Equal(t, "https://10.0.0.1:8082", got)

	require.NoError(t, m.AddNode(ctx, &Node{ID: "node-b", Name: "node-b", Endpoint: "https://10.0.0.2:8082", NodeToken: "token", Metadata: "{}"}))
	soon := time.Now().Add(time.Hour).Unix()
	_, err = db.Exec(`UPDATE cluster_nodes SET api_url = 'https://s3.example.com', changed_at = ?`, soon)
	require.NoError(t, err)

	NewManager(db)
	got, changed := stored()
	assert.Equal(t, "https://10.0.0.1:8082", got)
	assert.Greater(t, changed, soon, "newer than the row the other nodes have")
	NewManager(db)
	_, again := stored()
	assert.Equal(t, changed, again, "right already: not changed")

	var other string
	require.NoError(t, db.QueryRow(`SELECT api_url FROM cluster_nodes WHERE id = 'node-b'`).Scan(&other))
	assert.Equal(t, "https://s3.example.com", other, "another node's is that node's to change")
}
