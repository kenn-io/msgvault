package duckdbutil

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParquetDifferencePreservesNullAndMultiplicity(t *testing.T) {
	db, err := Open(t.Context(), BuilderPolicy(t.TempDir()))
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	a := "SELECT * FROM (VALUES (1, NULL),(1, NULL),(2, 'x'),(3, NULL),(4, 'y')) t(id, detail)"
	b := "SELECT * FROM (VALUES (3, NULL),(4, 'y'),(1, NULL),(2, NULL)) t(id, detail)"
	var difference string
	err = db.QueryRowContext(t.Context(), "SELECT string_agg(id || ':' || coalesce(detail,'null'), ',' ORDER BY id, detail) FROM ("+ParquetDifferenceSQL(a, b)+")").Scan(&difference)
	require.NoError(t, err)
	assert.Equal(t, "1:null,2:x,2:null", difference)
}

func TestLinkParquetFilesNeverOverwritesStagedFiles(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	old, staged := t.TempDir(), t.TempDir()
	require.Error(LinkParquetFiles(old, staged))
	for _, dir := range []string{old, staged} {
		require.NoError(os.WriteFile(filepath.Join(dir, "data.parquet"), []byte(dir), 0600))
	}
	require.Error(LinkParquetFiles(old, staged))
	for _, dir := range []string{old, staged} {
		data, err := os.ReadFile(filepath.Join(dir, "data.parquet"))
		require.NoError(err)
		assert.Equal(dir, string(data))
	}
}
