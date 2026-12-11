package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A protection is taken when the cluster has the nodes it needs, and room for
// its data kept that way and a fifth more.
func TestAProtectionNeedsItsNodesAndRoomForTheData(t *testing.T) {
	copies := func(factor int) cluster.Protection { return cluster.Protection{Factor: factor} }
	parity := cluster.Protection{Parity: true}
	nodes := func(used ...int64) (nodes []*cluster.Node) {
		for _, u := range used {
			nodes = append(nodes, &cluster.Node{CapacityUsed: u, CapacityTotal: 1000})
		}
		return nodes
	}

	assert.ErrorContains(t, haNodesSuffice(nodes(0, 0), 0, copies(1), copies(3)), "factor 3 requires 3 healthy node(s), cluster has 2")
	assert.ErrorContains(t, haNodesSuffice(nodes(0, 0), 0, copies(1), parity), "parity requires 3 healthy nodes, cluster has 2")

	for _, tc := range []struct {
		name     string
		nodes    []*cluster.Node
		data     int64
		from, to cluster.Protection
		fits     bool
	}{
		{"more copies, with room for them", nodes(250, 250, 250), 750, copies(1), copies(3), true},
		{"three copies of 900 bytes, on disks of 1000", nodes(300, 300, 300), 900, copies(1), copies(3), false},
		{"fewer copies free room, however full the disks are", nodes(950, 950, 950), 950, copies(3), copies(2), true},
		{"and parity, instead of three copies", nodes(950, 950, 950), 950, copies(3), parity, true},
		{"two copies instead of parity", nodes(600, 600, 600), 1200, parity, copies(2), true},
		{"not with the disks this full", nodes(900, 900, 900), 1800, parity, copies(2), false},
		{"a new node takes most of it", nodes(700, 0), 700, copies(1), copies(2), true},
		{"or cannot", nodes(700, 600), 700, copies(1), copies(2), false},
		{"disks full of something else hold little data", nodes(900, 900, 900), 10, copies(1), copies(3), true},
		{"parity, where two copies do not fit", nodes(0, 0, 0), 1300, copies(1), parity, true},
		{"nor two copies instead of parity, on disks with other data", nodes(700, 700, 700), 1050, parity, copies(2), false},
		{"no data", nodes(1000, 1000), 0, copies(1), copies(2), true},
		{"disks not known yet", []*cluster.Node{{}, {}}, 700, copies(1), copies(2), true},
	} {
		err := haNodesSuffice(tc.nodes, tc.data, tc.from, tc.to)
		if tc.fits {
			assert.NoError(t, err, tc.name)
		} else {
			assert.ErrorContains(t, err, "Insufficient free space", tc.name)
		}
	}
}

// A change of protection that is refused answers 400 and changes nothing.
func TestARefusedChangeOfProtectionChangesNothing(t *testing.T) {
	c := newHACluster(t, 2, 1)
	a := c.nodes[0]
	for _, body := range []string{`{`, `{"factor":0}`, `{"factor":4}`, `{"factor":3}`, `{"parity":true}`} {
		w := httptest.NewRecorder()
		a.handleSetClusterHA(w, asGlobalAdmin(httptest.NewRequest(http.MethodPut, "/api/v1/cluster/ha", strings.NewReader(body)), nil))
		assert.Equal(t, http.StatusBadRequest, w.Code, body)
	}
	p, err := a.clusterManager.GetProtection(context.Background())
	require.NoError(t, err)
	assert.Equal(t, cluster.Protection{Factor: 1}, p)
}
