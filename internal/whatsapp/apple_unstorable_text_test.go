package whatsapp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportAppleSkipsUnchangedMessageWithNUL(t *testing.T) {
	path := createAppleChatFixture(t)
	execAppleFixture(t, path, `UPDATE ZWAMESSAGE SET ZTEXT = 'before' || char(0) || 'after' WHERE ZSTANZAID = 'direct-in';
		UPDATE ZWACHATSESSION SET ZLASTMESSAGEDATE = 700000900 WHERE Z_PK = 1`)
	st := testutil.NewTestStore(t)
	_, err := NewImporter(st, nil).Import(t.Context(), path, appleTestOptions())
	require.NoError(t, err)
	// Another message makes the import read the chat again.
	execAppleFixture(t, path, `INSERT INTO ZWAMESSAGE (Z_PK, ZCHATSESSION, ZSTANZAID, ZISFROMME, ZMESSAGEDATE, ZTEXT, ZMESSAGETYPE, ZFROMJID)
		VALUES (90, 1, 'new', 0, 700000901, 'new text', 0, '15555550101@s.whatsapp.net')`)
	summary, err := NewImporter(st, nil).Import(t.Context(), path, appleTestOptions())
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.MessagesAdded)
	assert.Zero(t, summary.MessagesUpdated)
}
