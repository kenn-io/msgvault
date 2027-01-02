package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportEMLDirMergesDuplicateMessageLabels(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	aDir := filepath.Join(root, "A.mailbox")
	bDir := filepath.Join(aDir, "B.mailbox")
	require.NoError(os.MkdirAll(bDir, 0o700))

	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject("Plain EML").
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<plain-eml@example.com>").
		Body("Imported from an EML tree.\n").
		Bytes()
	require.NoError(os.WriteFile(filepath.Join(aDir, "first.eml"), raw, 0o600))
	require.NoError(os.WriteFile(filepath.Join(bDir, "duplicate.eml"), raw, 0o600))

	summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "alice@example.com",
		NoResume:   true,
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MessagesAdded)
	assert.Equal(int64(1), summary.MessagesSkipped)

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount))
	assert.Equal(1, messageCount)

	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT l.name
		FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		ORDER BY l.name`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var labels []string
	for rows.Next() {
		var label string
		require.NoError(rows.Scan(&label))
		labels = append(labels, label)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"A", "A/B"}, labels)

	var sourceType, rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT s.source_type, mr.raw_format
		FROM messages m
		JOIN sources s ON s.id = m.source_id
		JOIN message_raw mr ON mr.message_id = m.id`).Scan(&sourceType, &rawFormat))
	assert.Equal("eml", sourceType)
	assert.Equal("mime", rawFormat)
}

func TestDirectoryImportRepairsInterruptedSave(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Inbox.mailbox")
			path := filepath.Join(root, "one.eml")
			importDir := ImportEMLDir
			if format == "maildir" {
				importDir = ImportMaildir
				email.Maildir(t, root)
				path = filepath.Join(root, "cur", "one")
			} else {
				require.NoError(t, os.MkdirAll(root, 0o700))
			}
			raw := email.NewMessage().From("a@example.com").Subject("repair").Body("body").WithAttachment("a.txt", "text/plain", []byte("attachment")).Bytes()
			require.NoError(t, os.WriteFile(path, raw, 0o600))
			opts := EMLImportOptions{Identifier: "me@example.com", NoResume: true, AttachmentsDir: filepath.Join(tmp, "attachments")}
			crash := opts
			crash.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labels []int64, sourceMsgID, rawHash string, raw []byte, date time.Time, log *slog.Logger) error {
				err := strictRawMessageIngester(nil, nil)(ctx, st, sourceID, identifier, attachmentsDir, labels, sourceMsgID, rawHash, raw, date, log)
				require.NoError(t, err)
				_, err = st.DB().ExecContext(ctx, `DELETE FROM attachments`)
				require.NoError(t, err)
				panic("interrupted")
			}
			require.Panics(t, func() { _, _ = importDir(t.Context(), st, root, crash) })
			_, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestImportEMLDirRequiresIdentifier(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "A.mailbox")
	require.NoError(os.Mkdir(root, 0o700))
	require.NoError(os.WriteFile(filepath.Join(root, "message.eml"), []byte("Subject: test\r\n\r\nbody"), 0o600))

	summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{})

	assert.Nil(summary)
	assert.ErrorContains(err, "identifier is required")
}

func TestImportEMLDirReturnsCancellation(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "A.mailbox")
	require.NoError(os.Mkdir(root, 0o700))
	require.NoError(os.WriteFile(
		filepath.Join(root, "message.eml"),
		[]byte("Subject: test\r\n\r\nbody"),
		0o600,
	))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	summary, err := ImportEMLDir(ctx, st, root, EMLImportOptions{
		Identifier: "cancelled@example.test",
	})

	assert.NotNil(t, summary, "cancellation should retain progress for reporting")
	require.ErrorIs(err, context.Canceled)
	assert.Zero(t, summary.MailboxesImported,
		"an interrupted mailbox must not count as imported")
}

func TestImportEMLDirResumesAfterInterruptedFileBoundary(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")
	writeTestEML(t, filepath.Join(mailbox, "2.eml"), "Two")

	ctx, cancel := context.WithCancel(t.Context())
	ingestCalls := 0
	first, err := ImportEMLDir(ctx, st, root, EMLImportOptions{
		Identifier:         "resume@example.test",
		CheckpointInterval: 1,
		IngestFunc: func(
			ctx context.Context, st *store.Store,
			sourceID int64, identifier, attachmentsDir string,
			labelIDs []int64, sourceMsgID, rawHash string,
			raw []byte, fallbackDate time.Time,
			log *slog.Logger,
		) error {
			ingestCalls++
			err := IngestRawMessage(
				ctx, st, sourceID, identifier, attachmentsDir,
				labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log,
				nil)
			if err == nil && ingestCalls == 1 {
				cancel()
			}
			return err
		},
	})
	require.ErrorIs(err, context.Canceled)
	require.NotNil(first)
	assert.Equal(int64(1), first.MessagesAdded)
	interrupted, err := st.GetLatestSync(first.SourceID)
	require.NoError(err)
	assert.Equal(store.SyncStatusRunning, interrupted.Status)

	resumed, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier:         "resume@example.test",
		CheckpointInterval: 1,
	})
	require.NoError(err)
	assert.True(resumed.WasResumed)
	assert.Equal(int64(1), resumed.MessagesAdded)
	assert.Equal(int64(1), resumed.MessagesSkipped)
	assert.Equal(int64(2), resumed.MessagesProcessed)
	completed, err := st.GetLatestSync(resumed.SourceID)
	require.NoError(err)
	assert.NotEqual(interrupted.ID, completed.ID,
		"a resumed import must use a new sync generation")
	var interruptedStatus string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT status FROM sync_runs WHERE id = ?`, interrupted.ID,
	).Scan(&interruptedStatus))
	assert.Equal(store.SyncStatusFailed, interruptedStatus)

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount))
	assert.Equal(2, messageCount)
}

func TestImportEMLDirResumesFailedCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")

	first, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier:         "failed-resume@example.test",
		CheckpointInterval: 1,
		IngestFunc: func(
			context.Context, *store.Store,
			int64, string, string, []int64, string, string,
			[]byte, time.Time, *slog.Logger,
		) error {
			return errors.New("injected ingest failure")
		},
	})
	require.NoError(err)
	require.NotNil(first)
	assert.True(first.HardErrors)
	assert.Equal(int64(1), first.Errors)

	resumed, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier:         "failed-resume@example.test",
		CheckpointInterval: 1,
	})
	require.NoError(err)
	assert.True(resumed.WasResumed)
	assert.Equal(int64(1), resumed.MessagesAdded)

	latest, err := st.GetLatestSync(resumed.SourceID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, latest.Status)
	assert.Zero(latest.ErrorsCount, "a fully recovered scan must be classified as successful")
}

func TestImportEMLDirRejectsConcurrentSourceExecution(t *testing.T) {
	requirements := require.New(t)
	checks := assert.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	requirements.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")
	absRoot, err := filepath.Abs(root)
	requirements.NoError(err)

	source, err := st.GetOrCreateSource("eml", "concurrent@example.test")
	requirements.NoError(err)
	execution, err := st.AcquireSyncExecutionContext(t.Context(), source.ID)
	requirements.NoError(err)
	t.Cleanup(func() { _ = execution.Release() })
	runID, err := execution.StartSyncContext(t.Context(), "import-eml", "")
	requirements.NoError(err)
	requirements.NoError(saveEMLCheckpoint(
		t.Context(), st, runID, absRoot, 0, mailbox, "", nil, &store.Checkpoint{},
	))

	_, err = ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "concurrent@example.test",
	})
	requirements.ErrorIs(err, store.ErrSyncAlreadyActive)
	active, err := st.GetActiveSync(source.ID)
	requirements.NoError(err)
	checks.Equal(runID, active.ID)
	requirements.NoError(st.FailSync(runID, "test complete"))
}

func TestImportEMLDirIgnoresIncompatibleCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")

	source, err := st.GetOrCreateSource("eml", "mixed-imports@example.test")
	require.NoError(err)
	foreignSyncID, err := st.StartSync(source.ID, "import-mbox")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(foreignSyncID, &store.Checkpoint{
		PageToken: `{"file":"/tmp/archive.mbox","offset":1024}`,
	}))
	require.NoError(st.FailSync(foreignSyncID, "interrupted foreign import"))

	summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "mixed-imports@example.test",
	})

	require.NoError(err)
	assert.False(summary.WasResumed)
	assert.Equal(int64(1), summary.MessagesAdded)
}

func TestImportEMLDirResumeRescansFilesBeforeCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "2.eml"), "Two")

	ctx, cancel := context.WithCancel(t.Context())
	first, err := ImportEMLDir(ctx, st, root, EMLImportOptions{
		Identifier:         "resume-rescan@example.test",
		CheckpointInterval: 1,
		IngestFunc: func(
			ctx context.Context, st *store.Store,
			sourceID int64, identifier, attachmentsDir string,
			labelIDs []int64, sourceMsgID, rawHash string,
			raw []byte, fallbackDate time.Time,
			log *slog.Logger,
		) error {
			err := IngestRawMessage(
				ctx, st, sourceID, identifier, attachmentsDir,
				labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log,
				nil)
			if err == nil {
				cancel()
			}
			return err
		},
	})
	require.ErrorIs(err, context.Canceled)
	require.NotNil(first)
	assert.Equal(int64(1), first.MessagesAdded)

	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")
	resumed, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier:         "resume-rescan@example.test",
		CheckpointInterval: 1,
	})
	require.NoError(err)
	assert.True(resumed.WasResumed)
	assert.Equal(int64(1), resumed.MessagesAdded,
		"new files before the checkpoint must still be imported")

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messageCount))
	assert.Equal(2, messageCount)
}

func TestImportEMLDirResumeBlockedByNewMailbox(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		for _, change := range []string{"added", "removed"} {
			t.Run(format+"/"+change, func(t *testing.T) {
				st, tmp := openTestStore(t)
				root := filepath.Join(tmp, "MailMate")
				importDir := ImportEMLDir
				writeMailbox := func(box string) {
					dir := filepath.Join(root, box+".mailbox")
					message := filepath.Join(dir, "1.eml")
					if format == "maildir" {
						email.Maildir(t, dir)
						message = filepath.Join(dir, "new", "one")
					} else {
						require.NoError(t, os.MkdirAll(dir, 0o700))
					}
					writeTestEML(t, message, box)
				}
				if format == "maildir" {
					importDir = ImportMaildir
				}
				for _, box := range []string{"B", "C"} {
					writeMailbox(box)
				}
				opts := EMLImportOptions{Identifier: "resume@example.test", CheckpointInterval: 1}
				opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
					if strings.Contains(string(raw), "Subject: C") {
						return errors.New("injected ingest failure")
					}
					return IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
				}
				first, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				require.True(t, first.HardErrors)
				assert.Equal(t, int64(1), first.MessagesAdded)
				if change == "added" {
					writeMailbox("A")
				} else {
					require.NoError(t, os.RemoveAll(filepath.Join(root, "B.mailbox")))
				}
				opts.IngestFunc = nil
				resumed, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				assert.True(t, resumed.WasResumed)
				wantCount := 2
				if change == "added" {
					wantCount = 3
					assert.Equal(t, int64(2), resumed.MessagesAdded)
					assert.Equal(t, int64(1), resumed.MessagesSkipped)
				} else {
					assert.Equal(t, int64(1), resumed.MessagesAdded)
				}
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
				assert.Equal(t, wantCount, count)
				latest, err := st.GetLatestSync(resumed.SourceID)
				require.NoError(t, err)
				assert.Equal(t, store.SyncStatusCompleted, latest.Status)
			})
		}
	}
}

func TestImportResumeWithMissingFailedMessage(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		for _, failure := range []string{"read", "ingest"} {
			t.Run(format+"/"+failure, func(t *testing.T) {
				st, root := openTestStore(t)
				mailbox := filepath.Join(root, "Inbox.mailbox")
				message := filepath.Join(mailbox, "1.eml")
				importDir := ImportEMLDir
				if format == "maildir" {
					importDir = ImportMaildir
					email.Maildir(t, mailbox)
					message = filepath.Join(mailbox, "new", "one")
				} else {
					require.NoError(t, os.MkdirAll(mailbox, 0o700))
				}
				writeTestEML(t, message, "One")
				opts := EMLImportOptions{Identifier: "resume@example.test", CheckpointInterval: 1}
				if failure == "read" {
					opts.MaxMessageBytes = 1
				} else {
					opts.IngestFunc = func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
						return errors.New("injected ingest failure")
					}
				}
				first, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				require.True(t, first.HardErrors)
				require.NoError(t, os.RemoveAll(mailbox))
				opts.MaxMessageBytes, opts.IngestFunc = 0, nil
				for range 2 {
					resumed, err := importDir(t.Context(), st, root, opts)
					require.NoError(t, err)
					assert.True(t, resumed.WasResumed)
					assert.True(t, resumed.HardErrors)
					assert.Equal(t, int64(1), resumed.Errors)
					latest, err := st.GetLatestSync(resumed.SourceID)
					require.NoError(t, err)
					assert.Equal(t, store.SyncStatusFailed, latest.Status)
				}
				if format == "maildir" {
					email.Maildir(t, mailbox)
				} else {
					require.NoError(t, os.MkdirAll(mailbox, 0o700))
				}
				writeTestEML(t, message, "One")
				recovered, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				assert.True(t, recovered.WasResumed)
				assert.False(t, recovered.HardErrors)
				assert.Equal(t, int64(1), recovered.MessagesAdded)
			})
		}
	}
}

func TestImportEMLDirRejectsCheckpointForDifferentRoot(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "MailMate-B")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	writeTestEML(t, filepath.Join(mailbox, "1.eml"), "One")

	otherRoot, err := filepath.Abs(filepath.Join(tmp, "MailMate-A"))
	require.NoError(err)
	source, err := st.GetOrCreateSource("eml", "root@example.test")
	require.NoError(err)
	syncID, err := st.StartSync(source.ID, "import-eml")
	require.NoError(err)
	require.NoError(saveEMLCheckpoint(
		t.Context(), st, syncID, otherRoot, 0, "", "", nil, &store.Checkpoint{},
	))
	require.NoError(st.FailSync(syncID, "interrupted test import"))

	_, err = ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "root@example.test",
	})
	require.Error(err)
	require.ErrorContains(err, "different directory")
	require.ErrorContains(err, "--no-resume")
}

func writeTestEML(t *testing.T, path, subject string) {
	t.Helper()
	raw := email.NewMessage().
		From("Alice <alice@example.com>").
		To("Bob <bob@example.com>").
		Subject(subject).
		Date("Mon, 01 Jan 2024 12:00:00 +0000").
		Header("Message-ID", "<"+subject+"@example.test>").
		Body("Imported from an EML tree.\n").
		Bytes()
	require.NoError(t, os.WriteFile(path, raw, 0o600))
}

func TestImportEMLDirCustomRelayedSender(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, root := openTestStore(t)
	raw := []byte("From: Alice <relay@example.test>\r\nTo: reader@example.test\r\nX-Author: alice\r\nSubject: Notice\r\n\r\nHello")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	requirements.NoError(os.Mkdir(mailbox, 0o700))
	requirements.NoError(os.WriteFile(filepath.Join(mailbox, "message.eml"), raw, 0o600))
	_, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "reader@example.test", RelayedSenders: []mime.RelayedSenderRule{{Address: "relay@example.test", Header: "X-Author", IdentifierType: "example"}}})
	requirements.NoError(err)
	var identifier, envelope string
	var relayed bool
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT pi.identifier_value, mr.email_address, mr.is_relayed FROM messages m JOIN participant_identifiers pi ON pi.participant_id=m.sender_id AND pi.identifier_type='example' JOIN message_recipients mr ON mr.message_id=m.id AND mr.recipient_type='from'`).Scan(&identifier, &envelope, &relayed))
	assertions.Equal("alice", identifier)
	assertions.Equal("relay@example.test", envelope)
	assertions.True(relayed)
}

func TestRelayedSenderNamesAfterImport(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st, _ := openTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	requirements.NoError(err)
	for _, message := range []struct{ id, from, header string }{
		{"unnamed", "notifications@github.com", "X-GitHub-Sender: bob\r\n"},
		{"named", "Bob Author <notifications@github.com>", "X-GitHub-Sender: bob\r\n"},
		{"first", "Alice Author <notifications@github.com>", "X-GitHub-Sender: alice\r\n"},
		{"fallback", "Relay Service <notifications@github.com>", ""},
	} {
		raw := []byte("From: " + message.from + "\r\nTo: reader@example.test\r\n" + message.header + "Subject: Notice\r\n\r\nHello")
		requirements.NoError(IngestRawMessage(t.Context(), st, source.ID, source.Identifier, "", nil, message.id, message.id, raw, time.Time{}, slog.Default(), nil))
	}
	for id, want := range map[string]string{"unnamed": "Bob Author", "named": "Bob Author", "first": "Alice Author", "fallback": "Relay Service"} {
		var name string
		requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT p.display_name FROM messages m JOIN participants p ON p.id=m.sender_id WHERE m.source_message_id=?`, id).Scan(&name))
		assertions.Equal(want, name, id)
	}
}

func TestImportResumeAfterLastMailboxRemoved(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "mail")
			mailbox := filepath.Join(root, "Inbox.mailbox")
			importDir := ImportEMLDir
			errorText := "no .eml files found"
			message := filepath.Join(mailbox, "1.eml")
			if format == "maildir" {
				importDir = ImportMaildir
				errorText = "no Maildir mailboxes"
				email.Maildir(t, mailbox)
				message = filepath.Join(mailbox, "new", "message")
			} else {
				require.NoError(t, os.MkdirAll(mailbox, 0o700))
			}
			writeTestEML(t, message, "One")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := EMLImportOptions{Identifier: "resume@example.test", CheckpointInterval: 1}
			opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
				err := IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
				cancel()
				return err
			}
			first, err := importDir(ctx, st, root, opts)
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, int64(1), first.MessagesAdded)
			require.NoError(t, os.RemoveAll(mailbox))
			opts.IngestFunc = nil
			resumed, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.True(t, resumed.WasResumed)
			latest, err := st.GetLatestSync(resumed.SourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusCompleted, latest.Status)
			opts.NoResume = true
			_, err = importDir(t.Context(), st, root, opts)
			assert.ErrorContains(t, err, errorText)
		})
	}
}

func TestImportEmptyDirectoryDoesNotCreateSource(t *testing.T) {
	st, root := openTestStore(t)
	_, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "empty@example.test"})
	require.ErrorContains(t, err, "no .eml files found")
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), "eml", "empty@example.test")
	assert.ErrorIs(t, err, store.ErrSourceNotFound)
}

func TestImportEMLDirUnresolvedFilesSettle(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	mailbox := filepath.Join(tmp, "MailMate", "Inbox.mailbox")
	require.NoError(os.MkdirAll(mailbox, 0o700))
	unreadable, failed := filepath.Join(mailbox, "1.eml"), filepath.Join(mailbox, "2.eml")
	writeTestEML(t, unreadable, strings.Repeat("Long subject ", 200))
	writeTestEML(t, failed, "Two")
	opts := EMLImportOptions{Identifier: "eml@example.test", NoResume: true, MaxMessageBytes: 1000,
		IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
			return errors.New("disk full")
		}}
	summary, err := ImportEMLDir(t.Context(), st, filepath.Join(tmp, "MailMate"), opts)
	require.NoError(err)
	unresolvedSummary, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	groups := unresolvedSummary.Groups
	require.Equal([]store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseTooLarge, Count: 1, Examples: []string{unreadable}},
		{Cause: store.UnresolvedCauseSave, Count: 1, Examples: []string{failed}},
	}, groups)

	// A successful retry settles both failures.
	opts.MaxMessageBytes, opts.IngestFunc = 0, nil
	_, err = ImportEMLDir(t.Context(), st, filepath.Join(tmp, "MailMate"), opts)
	require.NoError(err)
	unresolvedSummary, err = st.SummarizeUnresolved(t.Context(), summary.SourceID)
	require.NoError(err)
	groups = unresolvedSummary.Groups
	require.Empty(groups)
}

func TestImportEMLAndMaildirAttachmentRecovery(t *testing.T) {
	for _, kind := range []string{"eml", "maildir"} {
		t.Run(kind, func(t *testing.T) {
			st, dir := openTestStore(t)
			raw := email.NewMessage().From("a@example.com").To("b@example.com").Subject("attachment").Body("body").WithAttachment("a.txt", "text/plain", []byte("attachment")).Bytes()
			path := filepath.Join(dir, "input")
			if kind == "eml" {
				path += ".mailbox"
			}
			switch kind {
			case "eml":
				require.NoError(t, os.Mkdir(path, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(path, "one.eml"), raw, 0600))
			case "maildir":
				require.NoError(t, os.MkdirAll(filepath.Join(path, "cur"), 0700))
				require.NoError(t, os.Mkdir(filepath.Join(path, "new"), 0700))
				require.NoError(t, os.Mkdir(filepath.Join(path, "tmp"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(path, "cur", "one"), raw, 0600))
			}
			bad := filepath.Join(dir, "blocked")
			require.NoError(t, os.WriteFile(bad, []byte("x"), 0600))
			run := func(attachments string) int64 {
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
			var messageID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&messageID))
			label, err := st.EnsureLabel(t.Context(), id, "Kept", "Kept", "user")
			require.NoError(t, err)
			require.NoError(t, st.AddMessageLabels(t.Context(), messageID, []int64{label}))
			run(filepath.Join(dir, "attachments"))
			labels, err := st.MessageLabelIDsContext(t.Context(), messageID)
			require.NoError(t, err)
			assert.Contains(t, labels, label, "a retry keeps existing labels")
			unresolved, err = st.SummarizeUnresolved(t.Context(), id)
			require.NoError(t, err)
			require.Zero(t, unresolved.Messages)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments").Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestImportOtherPathLeavesFailure(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "export")
			mailbox := filepath.Join(root, "Inbox.mailbox")
			original, renamed := filepath.Join(mailbox, "1.eml"), filepath.Join(mailbox, "2.eml")
			importDir := ImportEMLDir
			if format == "maildir" {
				importDir = ImportMaildir
				email.Maildir(t, mailbox)
				original, renamed = filepath.Join(mailbox, "cur", "one"), filepath.Join(mailbox, "cur", "two")
			} else {
				require.NoError(t, os.MkdirAll(mailbox, 0o700))
			}
			writeTestEML(t, original, "One")
			count := func(opts EMLImportOptions) int64 {
				t.Helper()
				opts.Identifier, opts.NoResume = "me@example.test", true
				summary, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				unresolved, err := st.SummarizeUnresolved(t.Context(), summary.SourceID)
				require.NoError(t, err)
				return unresolved.Messages
			}
			require.EqualValues(t, 1, count(EMLImportOptions{IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
				return errors.New("disk full")
			}}))
			require.NoError(t, os.Rename(original, renamed))
			require.EqualValues(t, 1, count(EMLImportOptions{}), "the same mail at another path leaves the failure")
			require.NoError(t, os.Rename(renamed, original))
			require.Zero(t, count(EMLImportOptions{}))
		})
	}
}

func TestImportEMLDirPreservesFirstHeaderAfterUTF8BOM(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Export")
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0o700))

	plain := []byte("From: Alice <alice@example.com>\r\nTo: Bob <bob@example.com>\r\nSubject: BOM EML\r\nMessage-ID: <bom-eml@example.com>\r\n\r\nHello.\r\n")
	withBOM := append([]byte{0xef, 0xbb, 0xbf}, plain...)
	require.NoError(t, os.WriteFile(filepath.Join(mailbox, "bom.eml"), withBOM, 0o600))

	summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "bob@example.com",
		NoResume:   true,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)

	var (
		messageID int64
		subject   string
		fromEmail string
	)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, m.subject, p.email_address
		FROM messages m
		JOIN participants p ON p.id = m.sender_id`).Scan(&messageID, &subject, &fromEmail))
	assert.Equal(t, "BOM EML", subject)
	assert.Equal(t, "alice@example.com", fromEmail)

	storedRaw, err := st.GetMessageRaw(messageID)
	require.NoError(t, err)
	assert.Equal(t, withBOM, storedRaw, "original raw bytes including BOM are preserved for stable hashing")

	// Reimporting the same BOM-prefixed file deduplicates cleanly without creating a second row.
	second, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{
		Identifier: "bob@example.com",
		NoResume:   true,
	})
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Equal(t, int64(1), second.MessagesSkipped)
}
