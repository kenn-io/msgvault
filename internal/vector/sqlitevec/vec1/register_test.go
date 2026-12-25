//go:build sqlite_vec

package vec1

import (
	"database/sql"
	"encoding/binary"
	"math"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoRegistersVec1OnSQLiteConnections(t *testing.T) {
	Auto()

	db, err := sql.Open("sqlite3", t.TempDir()+"/vec1.db")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	var version string
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT vec1_info()`).Scan(&version))
	assert.Contains(t, version, "version "+Version)

	_, err = db.ExecContext(t.Context(), `CREATE VIRTUAL TABLE items USING vec1(embedding)`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO items(rowid, embedding) VALUES (?, ?), (?, ?)`,
		int64(7), float32Blob(1, 0), int64(9), float32Blob(0, 1))
	require.NoError(t, err)

	var rowID int64
	require.NoError(t, db.QueryRowContext(
		t.Context(),
		`SELECT rowid FROM items(?) LIMIT 1`, float32Blob(0.9, 0.1)).Scan(&rowID))
	assert.Equal(t, int64(7), rowID)
}

func openVec1(t *testing.T) *sql.DB {
	t.Helper()
	Auto()
	db, err := sql.Open("sqlite3", t.TempDir()+"/vec1.db")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestTrainRefusesVectorsTooLargeToCompare(t *testing.T) {
	const fewest = 512 // that a quantizer can be trained with
	train := func(t *testing.T, scale float32, options string) error {
		t.Helper()
		db := openVec1(t)
		tx, err := db.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(t.Context(), `CREATE TABLE samples (embedding BLOB)`)
		require.NoError(t, err)
		for i := range fewest {
			vector := make([]float32, 16)
			for j := range vector {
				vector[j] = scale * float32((i*7+j*3)%11-5)
			}
			_, err = tx.ExecContext(t.Context(), `INSERT INTO samples VALUES (?)`, float32Blob(vector...))
			require.NoError(t, err)
		}
		var model []byte
		return tx.QueryRowContext(t.Context(), `SELECT vec1_train(embedding, ?) FROM samples`, options).Scan(&model)
	}
	for _, options := range []string{
		`{"distance":"l2","nbucket":4}`,
		`{"distance":"l2","quantizer":"opq","codesize":4,"nbucket":4}`,
	} {
		require.NoError(t, train(t, 1, options), options)
		require.NoError(t, train(t, 1e13, options), options)
		// The square of a distance is larger than a float32 can hold.
		require.ErrorContains(t, train(t, 1e20, options), "vector is too large", options)
	}
}

func TestModelWithoutTheDataItsFlagsNeedIsRefused(t *testing.T) {
	const index, residual, bitQuantizer = 1, 4, 8
	for name, flags := range map[string]uint32{
		"binary quantizer without codebooks": index | bitQuantizer,
		"residuals without buckets":          index | residual,
	} {
		t.Run(name, func(t *testing.T) {
			db := openVec1(t)
			_, err := db.ExecContext(t.Context(), `CREATE VIRTUAL TABLE items USING vec1(embedding)`)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `INSERT INTO items(rowid, embedding) VALUES (1, ?)`, float32Blob(1, 0, 1, 0, 1, 0, 1, 0))
			require.NoError(t, err)
			var model []byte
			// version, flags, dimensions, codebooks, buckets, distance
			for _, field := range []uint32{7, flags, 8, 0, 0, 1} {
				model = binary.BigEndian.AppendUint32(model, field)
			}
			_, err = db.ExecContext(t.Context(), `INSERT INTO items(cmd, arg) VALUES ('rebuild', ?)`, model)
			require.ErrorContains(t, err, "model is corrupt")
		})
	}
}

func float32Blob(values ...float32) []byte {
	blob := make([]byte, len(values)*4)
	for i, value := range values {
		binary.NativeEndian.PutUint32(blob[i*4:], math.Float32bits(value))
	}
	return blob
}
