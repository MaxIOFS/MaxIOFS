package cluster

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// A TIMESTAMP is read as SQLite drivers return it: a time, a number, or text
// in the formats SQLite and Go write. What is none of them is not a time.
func TestSQLiteTimestamps(t *testing.T) {
	unix := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).Unix()
	for _, tc := range []struct {
		raw  any
		want int64
		ok   bool
	}{
		{nil, 0, false},
		{time.Unix(unix, 0), unix, true},
		{int64(unix), unix, true},
		{int(unix), unix, true},
		{int32(7), 7, true},
		{[]byte("1796378400"), unix, true},
		{" 1796378400 ", unix, true},
		{"2026-12-04T10:00:00Z", unix, true},
		{"2026-12-04T07:00:00.5-03:00", unix, true},
		{"2026-12-04 07:00:00.123-03:00", unix, true},
		{"2026-12-04 07:00:00.123 -03:00", unix, true},
		{"2026-12-04 10:00:00.123", unix, true},
		{"2026-12-04 10:00:00", unix, true},
		{"", 0, false},
		{"   ", 0, false},
		{"yesterday", 0, false},
		{1.5, 0, false},
	} {
		got, ok := SQLiteTimestampUnix(tc.raw)
		assert.Equal(t, tc.ok, ok, "%#v", tc.raw)
		assert.Equal(t, tc.want, got, "%#v", tc.raw)
	}
}
