package client

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMailSyncUpdateSkipFoldersJSON(t *testing.T) {
	for _, tc := range []struct {
		name    string
		folders []string
		want    string
	}{
		{"omitted", nil, `{}`},
		{"empty", []string{}, `{"skip_folders":[]}`},
		{"populated", []string{"Junk"}, `{"skip_folders":["Junk"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(generated.MailSyncUpdate{SkipFolders: tc.folders})
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}
