package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestReviewImportAttachmentRecovery(t *testing.T) {
	for _, kind := range []string{"mbox", "eml", "maildir"} {
		t.Run(kind, func(t *testing.T) {
			st, dir := openTestStore(t)
			raw := email.NewMessage().From("a@example.com").To("b@example.com").Subject("attachment").Body("body").WithAttachment("a.txt", "text/plain", []byte("attachment")).Bytes()
			path := filepath.Join(dir, "input")
			if kind == "eml" {
				path += ".mailbox"
			}
			switch kind {
			case "mbox":
				require.NoError(t, os.WriteFile(path, append([]byte("From a@example.com Mon Jan 1 00:00:00 2024\n"), raw...), 0600))
			case "eml":
				require.NoError(t, os.Mkdir(path, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(path, "one.eml"), raw, 0600))
			case "maildir":
				require.NoError(t, os.MkdirAll(filepath.Join(path, "cur"), 0700))
				require.NoError(t, os.Mkdir(filepath.Join(path, "new"), 0700))
				require.NoError(t, os.Mkdir(filepath.Join(path, "tmp"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(path, "cur", "one:2,S"), raw, 0600))
			}
			bad := filepath.Join(dir, "blocked")
			require.NoError(t, os.WriteFile(bad, []byte("x"), 0600))
			run := func(attachments string) int64 {
				if kind == "mbox" {
					s, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "me@example.com", AttachmentsDir: attachments, NoResume: true})
					require.NoError(t, err)
					return s.SourceID
				}
				opts := EMLImportOptions{Identifier: "me@example.com", AttachmentsDir: attachments, NoResume: true}
				if kind == "maildir" {
					s, err := ImportMaildir(t.Context(), st, path, opts)
					require.NoError(t, err)
					return s.SourceID
				}
				s, err := ImportEMLDir(t.Context(), st, path, opts)
				require.NoError(t, err)
				return s.SourceID
			}
			id := run(bad)
			unresolved, err := st.SummarizeUnresolved(t.Context(), id)
			require.NoError(t, err)
			require.EqualValues(t, 1, unresolved.Messages)
			require.Equal(t, store.UnresolvedCauseAttachments, unresolved.Groups[0].Cause)
			run(filepath.Join(dir, "attachments"))
			unresolved, err = st.SummarizeUnresolved(t.Context(), id)
			require.NoError(t, err)
			require.Zero(t, unresolved.Messages)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments").Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestReviewGoogleGroupsLabelFailure(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger")
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "input.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nFrom: a@example.com\nX-Google-Groups: group\nX-Gmail-Labels: work\nSubject: One\n\nBody\n"), 0600))
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_labels BEFORE INSERT ON labels BEGIN SELECT RAISE(FAIL, 'label failed'); END`)
	require.NoError(t, err)
	opts := MboxImportOptions{SourceType: "google-groups", Identifier: "group@example.com", NoResume: true}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.EqualValues(t, 1, unresolved.Messages)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_labels`)
	require.NoError(t, err)
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Zero(t, unresolved.Messages)
}

func TestReviewMboxDuplicateRecovery(t *testing.T) {
	st, dir := openTestStore(t)
	path := filepath.Join(dir, "input.mbox")
	msg := "From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n\n"
	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat(msg, 2)), 0600))
	calls := 0
	opts := MboxImportOptions{Identifier: "me@example.com", IngestFunc: func(ctx context.Context, st *store.Store, id int64, identifier, dir string, labels []int64, key, hash string, msg *mbox.Message, log *slog.Logger) error {
		calls++
		if calls == 1 {
			return errors.New("temporary failure")
		}
		return ingestRawEmail(ctx, st, id, identifier, dir, labels, key, hash, msg, log)
	}}
	summary, err := ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(t, err)
	require.Zero(t, unresolved.Messages)
}
