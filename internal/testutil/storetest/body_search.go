package storetest

import (
	"time"

	"github.com/stretchr/testify/require"
)

// PersistBodySearchProbe indexes two conversations matching "needle" and
// returns the newer message's ID. The older hit still counts for has_more,
// but extracting its excerpt will fail the canonical body check.
func (f *Fixture) PersistBodySearchProbe() int64 {
	f.T.Helper()
	newer := f.PersistEmail(EmailSpec{
		Thread: "newer", From: "writer@example.org", Body: "found the needle", SentAt: time.Unix(200, 0).UTC(),
	})
	older := f.PersistEmail(EmailSpec{
		Thread: "older", From: "writer@example.org", Body: "needle", SentAt: time.Unix(100, 0).UTC(),
	})
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(f.T, err)
	_, err = f.Store.DB().ExecContext(f.T.Context(), f.Store.Rebind(
		"UPDATE message_bodies SET body_text = ? WHERE message_id = ?"), "changed after indexing", older)
	require.NoError(f.T, err)
	return newer
}
