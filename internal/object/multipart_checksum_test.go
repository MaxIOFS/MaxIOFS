package object

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/maxiofs/maxiofs/internal/metadata"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A copy on another node keeps the checksum of an object written in parts,
// which its bytes alone do not give, and so does the entry.
func TestAReplicaKeepsTheChecksumOfTheParts(t *testing.T) {
	source := &Object{Key: "k", ETag: "e-2", Parts: []metadata.PartRun{{Size: 3, Count: 2}},
		ChecksumAlgorithm: "CRC32", ChecksumValue: "AAAAAA==-2", ChecksumType: ChecksumComposite, PartChecksums: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	sent, err := json.Marshal(AttributesOf(source))
	require.NoError(t, err)
	var received ReplicatedAttributes
	require.NoError(t, json.Unmarshal(sent, &received))
	replica := &Object{Key: "k"}
	applyReplicatedAttributes(WithReplicatedAttributes(context.Background(), received), replica)

	for name, o := range map[string]*Object{"replica": replica, "entry": fromMetadataObject(toMetadataObject(source))} {
		assert.Equal(t, source.ChecksumAlgorithm, o.ChecksumAlgorithm, name)
		assert.Equal(t, source.ChecksumValue, o.ChecksumValue, name)
		assert.Equal(t, source.ChecksumType, o.ChecksumType, name)
		assert.Equal(t, "BQYHCA==", o.PartChecksum(2), name)
		assert.Empty(t, o.PartChecksum(3), name)
	}
}
