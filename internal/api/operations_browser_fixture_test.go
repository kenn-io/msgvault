package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

type browserOperationPrivateSentinels struct {
	Name                  string `json:"name"`
	Address               string `json:"address"`
	Filename              string `json:"filename"`
	Provider              string `json:"provider"`
	Model                 string `json:"model"`
	Endpoint              string `json:"endpoint"`
	RawError              string `json:"raw_error"`
	ArchiveUID            string `json:"archive_uid"`
	DatabaseID            string `json:"database_id"`
	GenerationFingerprint string `json:"generation_fingerprint"`
	Credential            string `json:"credential"`
}

func loadBrowserOperationPrivateSentinels(t *testing.T) browserOperationPrivateSentinels {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "tests", "e2e", "fixtures", "operations-private-sentinels.json"))
	require.NoError(t, err)
	var sentinels browserOperationPrivateSentinels
	require.NoError(t, json.Unmarshal(raw, &sentinels))
	require.Len(t, sentinels.values(), 11)
	for _, sentinel := range sentinels.values() {
		require.NotEmpty(t, sentinel)
	}
	return sentinels
}

func (s browserOperationPrivateSentinels) values() []string {
	return []string{
		s.Name, s.Address, s.Filename, s.Provider, s.Model, s.Endpoint,
		s.RawError, s.ArchiveUID, s.DatabaseID, s.GenerationFingerprint, s.Credential,
	}
}

func (s browserOperationPrivateSentinels) numericDatabaseID(t *testing.T) int64 {
	t.Helper()

	id, err := strconv.ParseInt(s.DatabaseID, 10, 64)
	require.NoError(t, err)
	require.Positive(t, id)
	return id
}
