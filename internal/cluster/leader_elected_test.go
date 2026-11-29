package cluster

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A node that becomes the coordinator does what it does as one, once: a
// lease it renews is no new election.
func TestANewCoordinatorIsTold(t *testing.T) {
	m, cleanup := leaseNode(t)
	defer cleanup()
	var elected atomic.Int32
	m.OnElected(func() { elected.Add(1) })

	m.becomeLeader("node-a", 1, 2, 2)
	assert.Eventually(t, func() bool { return elected.Load() == 1 }, time.Second, 10*time.Millisecond)
	assert.True(t, m.IsLeader())
	m.becomeLeader("node-a", 1, 2, 2)
	time.Sleep(50 * time.Millisecond)
	assert.EqualValues(t, 1, elected.Load(), "a renewal")

	(&LeaderManager{log: m.log}).becomeLeader("node-b", 2, 2, 2)
}
