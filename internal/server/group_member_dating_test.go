package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/maxiofs/maxiofs/internal/auth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A change of a group's members dates the group later than any change before
// it, even in the same second; a change that changes nothing does not.
func TestAGroupIsDatedByItsMembers(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, id := range []string{"ann", "bob"} {
		consoleUserOf(t, s, id, "", auth.RoleUser)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO groups (id, name, created_at, updated_at) VALUES ('g1', 'g1', 1, 1)`)
	require.NoError(t, err)
	dated := func() int64 {
		var at int64
		require.NoError(t, s.db.QueryRowContext(ctx, `SELECT updated_at FROM groups WHERE id = 'g1'`).Scan(&at))
		return at
	}
	start := dated()
	require.NoError(t, s.authManager.AddGroupMember(ctx, "g1", "ann", "root"))
	first := dated()
	require.NoError(t, s.authManager.AddGroupMember(ctx, "g1", "bob", "root"))
	second := dated()
	require.NoError(t, s.authManager.RemoveGroupMember(ctx, "g1", "ann"))
	third := dated()
	assert.Less(t, start, first)
	assert.Less(t, first, second, "a later change in the same second is later")
	assert.Less(t, second, third)
	require.NoError(t, s.authManager.AddGroupMember(ctx, "g1", "bob", "root"))
	require.NoError(t, s.authManager.RemoveGroupMember(ctx, "g1", "nobody"))
	assert.Equal(t, third, dated(), "nothing changed")
}

// A copy of a group older than this node's, one a coordinator that stood
// down sent before the latest change, takes nothing: not the group, not its
// members.
func TestAnOlderCopyOfAGroupTakesNothing(t *testing.T) {
	s := newClusterTestNode(t)
	ctx := context.Background()
	for _, id := range []string{"ann", "bob"} {
		consoleUserOf(t, s, id, "", auth.RoleUser)
	}
	receive := func(body string) {
		req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		req = req.WithContext(context.WithValue(req.Context(), "cluster_node_id", "peer"))
		rec := httptest.NewRecorder()
		s.handleReceiveGroupSync(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	members := func() []string {
		rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM group_members WHERE group_id = 'g1'`)
		require.NoError(t, err)
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		sort.Strings(ids)
		return ids
	}
	receive(`{"id":"g1","name":"g1","display_name":"Latest","created_at":1,"updated_at":100,"member_ids":["ann"]}`)
	receive(`{"id":"g1","name":"g1","display_name":"Older","created_at":1,"updated_at":90,"member_ids":["ann","bob"]}`)
	assert.Equal(t, []string{"ann"}, members(), "older members are not taken")
	var name string
	require.NoError(t, s.db.QueryRowContext(ctx, `SELECT display_name FROM groups WHERE id = 'g1'`).Scan(&name))
	assert.Equal(t, "Latest", name)
	receive(`{"id":"g1","name":"g1","display_name":"Later","created_at":1,"updated_at":110,"member_ids":["bob"]}`)
	assert.Equal(t, []string{"bob"}, members())
}
