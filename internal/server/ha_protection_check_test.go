package server

import (
	"testing"

	"github.com/maxiofs/maxiofs/internal/cluster"
	"github.com/stretchr/testify/assert"
)

// A protection is taken when the cluster has the nodes it needs, each with the
// room for its share of the data and a fifth more; the nodes without it are
// named.
func TestAProtectionNeedsItsNodesAndTheirRoom(t *testing.T) {
	node := func(name string, used, total int64) *cluster.Node {
		return &cluster.Node{ID: name, Name: name, CapacityUsed: used, CapacityTotal: total}
	}
	roomy := []*cluster.Node{node("a", 100, 1000), node("b", 100, 1000), node("c", 100, 1000)}

	assert.NoError(t, haNodesSuffice(roomy, 3, false))
	assert.NoError(t, haNodesSuffice(roomy, 1, false))
	assert.NoError(t, haNodesSuffice(roomy, 0, true), "parity on three nodes")
	assert.ErrorContains(t, haNodesSuffice(roomy[:2], 3, false), "factor 3 requires 3 healthy node(s), cluster has 2")
	assert.ErrorContains(t, haNodesSuffice(roomy[:2], 0, true), "parity requires 3 healthy nodes, cluster has 2")

	// 300 bytes held over factor 1: each node needs 300 × 1.2 = 360 free.
	tight := []*cluster.Node{node("a", 100, 460), node("b", 100, 459), node("c", 100, 1000)}
	err := haNodesSuffice(tight, 1, false)
	assert.ErrorContains(t, err, "Insufficient free space on 1 node(s) (b)")
	assert.ErrorContains(t, err, "at least 360 bytes free")
	// Parity on three nodes: 300 × 3/2 over 3 nodes is 150, 180 with the headroom.
	assert.ErrorContains(t, haNodesSuffice([]*cluster.Node{node("a", 100, 250), node("b", 100, 1000), node("c", 100, 1000)}, 0, true),
		"(a)")
}
