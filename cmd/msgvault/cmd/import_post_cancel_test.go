package cmd

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A successful commit logs exactly one of these messages, depending on duration.
func importCommitLogged(data string) bool {
	return strings.Contains(data, "sql tx commit") || strings.Contains(data, "sql tx slow")
}

// A stop request can land as an import commits its last write. The import has
// succeeded by then, so it reports success and still records its owner.
func TestImportCancelAtSyncCompletionFinishes(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"whatsapp", []string{"import-whatsapp", "--phone=" + whatsappIdentityTestPhone, createWhatsAppIdentityFixture(t, false, false)}},
		{"messenger", []string{"import-messenger", "--me=test.user@facebook.messenger", messengerJSONFixture}},
		{"imazing", []string{"import-imazing-csv", "--me=+15550000001", "--timezone=UTC", writeIMazingCSVCommandFixture(t)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDaemonImportFixture(t)
			_, stderr, canceled, err := f.runCanceled(t, func(_, data string) bool {
				return importCommitLogged(data) && f.count(t, "sync_runs WHERE status = 'completed'") > 0
			}, tc.args...)
			require.True(t, canceled, "the cancel must land as the sync completes")
			require.NoError(t, err, stderr)
			assert.Equal(t, 1, f.count(t, "account_identities"))
			f.assertBuilds(t, f.count(t, "messages"))
		})
	}
}

func TestImportGvoiceCancelAtFinalCommitRecordsOwner(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, stderr, canceled, err := f.runCanceled(t, func(_, data string) bool {
		return importCommitLogged(data) && f.count(t, "conversations WHERE message_count > 0") > 0
	}, "import-gvoice", writeGvoiceCLIExport(t))
	require.True(t, canceled, "the cancel must land after the import commits")
	require.NoError(t, err, stderr)
	assert.Equal(t, 1, f.count(t, "account_identities WHERE address = '+15550000000'"))
}
