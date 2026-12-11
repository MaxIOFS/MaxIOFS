package cluster

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each column a node reads goes to the other node as the value it stores.
func TestAColumnValueTravelsAsItIsStored(t *testing.T) {
	when := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		in, out any
	}{
		{nil, nil},
		{int64(-7), int64(-7)},
		{true, int64(1)},
		{false, int64(0)},
		{2.5, 2.5},
		{"text", "text"},
		{[]byte{1, 2}, []byte{1, 2}},
		{when, when},
	} {
		v, err := rowValueOf(c.in)
		require.NoError(t, err)
		got, err := v.value()
		require.NoError(t, err)
		assert.Equal(t, c.out, got, "%T %v", c.in, c.in)
	}

	// The driver reuses the bytes it scanned into.
	scanned := []byte{1, 2}
	v, err := rowValueOf(scanned)
	require.NoError(t, err)
	scanned[0] = 9
	assert.Equal(t, []byte{1, 2}, v.Blob)

	_, err = rowValueOf(int32(1))
	assert.Error(t, err)
	_, err = RowValue{Type: "uuid"}.value()
	assert.Error(t, err)
}
