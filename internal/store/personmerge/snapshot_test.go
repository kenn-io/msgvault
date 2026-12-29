package personmerge

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPersonMergeSnapshotCodecIsDeterministicAndDetectsCorruption(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	displayName := "Survivor"
	participantID := int64(31)
	snapshot := Snapshot{
		Version: SnapshotVersion,
		Persons: []Person{{
			ID: 7, VCardUID: "uid-7", DisplayName: &displayName,
			Revision: 2, VCardProjectionRevision: 4,
			CreatedAt: "2026-08-18T12:00:00Z", UpdatedAt: "2026-08-19T01:02:03Z",
			ParticipantIDs: []int64{31, 32},
		}},
		Rows: []Row{{
			TableName: "person_media", RowID: 9, OriginSide: Survivor,
			ProvenanceKind: ParticipantExact,
			ParticipantID:  &participantID,
			Columns: []Column{
				{Name: "id", Value: Value{Kind: Integer, Integer: new(int64(9))}},
				{Name: "content_hash", Value: Value{Kind: Text, Text: new("sha256:abc")}},
				{Name: "inline_data", Value: Value{Kind: Bytes, Bytes: []byte{0, 1, 2, 255}}},
				{Name: "active_until", Value: Value{Kind: Null}},
			},
		}},
	}

	firstCompressed, firstHash, err := Encode(snapshot)
	require.NoError(err)
	secondCompressed, secondHash, err := Encode(snapshot)
	require.NoError(err)
	assert.Equal(firstHash, secondHash)
	assert.True(bytes.Equal(firstCompressed, secondCompressed), "zlib output must be deterministic")

	decoded, err := Decode(firstCompressed, firstHash)
	require.NoError(err)
	assert.Equal(snapshot, decoded)

	badHash := firstHash[:63] + "0"
	if badHash == firstHash {
		badHash = firstHash[:63] + "1"
	}
	_, err = Decode(firstCompressed, badHash)
	require.Error(err)
	require.ErrorIs(err, ErrSnapshotCorrupt)

	corrupt := append([]byte(nil), firstCompressed...)
	corrupt[len(corrupt)/2] ^= 0xff
	_, err = Decode(corrupt, firstHash)
	require.Error(err)
	require.ErrorIs(err, ErrSnapshotCorrupt)

	unknownVersion := snapshot
	unknownVersion.Version++
	unknownCompressed, unknownHash := encodeUncheckedPersonMergeSnapshot(t, unknownVersion)
	_, err = Decode(unknownCompressed, unknownHash)
	require.ErrorIs(err, ErrSnapshotCorrupt)
}

func encodeUncheckedPersonMergeSnapshot(
	t *testing.T, snapshot Snapshot,
) ([]byte, string) {
	t.Helper()
	canonical, err := json.Marshal(snapshot)
	require.NoError(t, err)
	digest := sha256.Sum256(canonical)
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	_, err = writer.Write(canonical)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return compressed.Bytes(), hex.EncodeToString(digest[:])
}

func TestNormalizePersonMergeSnapshotJSONPreservesLargeIntegers(t *testing.T) {
	value, err := NormalizeValue(
		[]byte(`{"large":9007199254740993,"small":1}`), "JSON",
	)
	require.NoError(t, err)
	require.NotNil(t, value.Text)
	assert.Equal(t, `{"large":9007199254740993,"small":1}`, *value.Text)
}
