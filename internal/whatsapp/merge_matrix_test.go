package whatsapp

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// archiveBaseline models the starting archive state before running a matrix
// sequence: fresh empty storage, or an archive previously written by v0.29.0,
// January, or current main builds.
type archiveBaseline string

const (
	baselineEmpty   archiveBaseline = "empty"
	baselineV029    archiveBaseline = "v0.29.0"
	baselineJanuary archiveBaseline = "january"
	baselineMain    archiveBaseline = "main"
)

var allArchiveBaselines = []archiveBaseline{
	baselineEmpty,
	baselineV029,
	baselineJanuary,
	baselineMain,
}

func createMatrixAndroidDB(t *testing.T, extraDDL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "msgstore.db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	_, err = db.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE jid (
			_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT
		);
		CREATE TABLE chat (
			_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER,
			subject TEXT, group_type INTEGER DEFAULT 0, sort_timestamp INTEGER
		);
		CREATE TABLE message (
			_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER,
			key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER,
			message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER
		);
		CREATE TABLE message_media (
			message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER,
			file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER,
			media_caption TEXT
		);
		CREATE TABLE message_quoted (
			message_row_id INTEGER PRIMARY KEY, key_id TEXT
		);
		CREATE TABLE message_add_on (
			_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER,
			chat_row_id INTEGER, from_me INTEGER, sender_jid_row_id INTEGER,
			timestamp INTEGER, message_add_on_type INTEGER
		);
		CREATE TABLE message_add_on_reaction (
			message_add_on_row_id INTEGER PRIMARY KEY, reaction TEXT,
			sender_timestamp INTEGER
		);
		INSERT INTO jid VALUES (1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 0, 1700000010000);
	`+extraDDL)
	require.NoError(t, err)
	return path
}

// shapeArchiveBaseline rewrites a seeded store so its raw payloads and
// attachment rows match archives written by v0.29.0, January, or main.
func shapeArchiveBaseline(t *testing.T, st *store.Store, sourceID int64, baseline archiveBaseline) {
	t.Helper()
	if baseline == baselineEmpty || baseline == baselineMain {
		return
	}
	ctx := t.Context()

	var keys []string
	func() {
		rows, err := st.DB().QueryContext(
			ctx,
			st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ?`),
			sourceID,
		)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		for rows.Next() {
			var k string
			require.NoError(t, rows.Scan(&k))
			keys = append(keys, k)
		}
		require.NoError(t, rows.Err())
	}()

	if len(keys) == 0 {
		return
	}

	stored, err := st.StoredMessagesContext(ctx, sourceID, "whatsapp_json", keys)
	require.NoError(t, err)
	for _, s := range stored {
		if len(s.Raw) == 0 {
			continue
		}
		var raw map[string]any
		require.NoError(t, json.Unmarshal(s.Raw, &raw))
		// Older builds stored only the raw Android row fields without extra
		// merged metadata.
		delete(raw, "body_parts")
		delete(raw, "field_sources")
		if baseline == baselineJanuary {
			// January archives omitted the starred column from early schemas.
			delete(raw, "starred")
		}
		rawBytes, err := json.Marshal(raw, json.Deterministic(true))
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, s.ID, rawBytes, "whatsapp_json"))

		if baseline == baselineV029 {
			// v0.29.0 did not save attachment rows for missing media files.
			_, err = st.DB().ExecContext(
				ctx,
				st.Rebind(`DELETE FROM attachments WHERE message_id = ? AND COALESCE(storage_path, '') = '' AND COALESCE(content_hash, '') = ''`),
				s.ID,
			)
			require.NoError(t, err)
			require.NoError(t, st.RepairMessageAttachmentStatsContext(ctx, s.ID))
		}
	}
}

func matrixMessageByKey(t *testing.T, st *store.Store, sourceID int64, keyID string) (id int64, convKey, body string) {
	t.Helper()
	err := st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`
			SELECT m.id, c.source_conversation_id, COALESCE(b.body_text, '')
			FROM messages m
			JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_id = ? AND m.source_message_id = ?
		`),
		sourceID, keyID,
	).Scan(&id, &convKey, &body)
	require.NoError(t, err, "lookup message %q", keyID)
	return id, convKey, body
}

func matrixMessageExists(t *testing.T, st *store.Store, sourceID int64, keyID string) bool {
	t.Helper()
	var count int
	err := st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?`),
		sourceID, keyID,
	).Scan(&count)
	require.NoError(t, err)
	return count > 0
}

func TestWhatsAppOwnershipMatrix(t *testing.T) {
	ctx := t.Context()

	type matrixRun struct {
		name  string
		order func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline)
	}

	const (
		aliceConv = "15555550101@s.whatsapp.net"
		bobConv   = "15555550202@s.whatsapp.net"
		lidConv   = "999999999@lid"
	)

	runs := []matrixRun{
		{
			name: "hidden chat preserves shared message ownership and replies without importing hidden contents",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				bothVisibleDB := createMatrixAndroidDB(t, `
					INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
					INSERT INTO message VALUES
						(1, 10, 0, 'shared-m1', 1, 1700000001000, 0, 'Alice original text', 0, 0),
						(2, 10, 1, 'reply-m1', NULL, 1700000002000, 0, 'Reply in Alice chat', 0, 0),
						(3, 20, 0, 'shared-m1', 2, 1700000001000, 0, 'Bob duplicate copy', 0, 0),
						(4, 20, 0, 'bob-only', 2, 1700000003000, 0, 'Bob unique message', 0, 0);
					INSERT INTO message_quoted VALUES (2, 'shared-m1');
				`)
				aliceHiddenDB := createMatrixAndroidDB(t, `
					UPDATE chat SET hidden = 1 WHERE _id = 10;
					INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
					INSERT INTO message VALUES
						(1, 10, 0, 'shared-m1', 1, 1700000001000, 0, 'Alice original text', 0, 0),
						(2, 10, 1, 'reply-m1', NULL, 1700000002000, 0, 'Reply in Alice chat', 0, 0),
						(5, 10, 0, 'hidden-only', 1, 1700000004000, 0, 'Must not import from hidden chat', 0, 0),
						(3, 20, 0, 'shared-m1', 2, 1700000001000, 0, 'Bob duplicate copy', 0, 0),
						(4, 20, 0, 'bob-only', 2, 1700000003000, 0, 'Bob unique message', 0, 0);
					INSERT INTO message_quoted VALUES (2, 'shared-m1');
				`)

				t.Run("visible then hidden", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)

					first, err := imp.Import(ctx, bothVisibleDB, opts)
					require.NoError(t, err)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					// Hiding Alice's chat must keep shared-m1 and its reply in Alice's
					// conversation and must NOT import hidden-only.
					_, err = imp.Import(ctx, aliceHiddenDB, opts)
					require.NoError(t, err)

					_, conv, body := matrixMessageByKey(t, st, first.SourceID, "shared-m1")
					assert.Equal(t, aliceConv, conv)
					assert.Equal(t, "Alice original text", body)
					assert.Equal(t, map[string]string{"reply-m1": "shared-m1"}, archivedReplies(t, st))
					assert.False(t, matrixMessageExists(t, st, first.SourceID, "hidden-only"))

					// Replay remains stable.
					_, err = imp.Import(ctx, aliceHiddenDB, opts)
					require.NoError(t, err)
					_, conv, body = matrixMessageByKey(t, st, first.SourceID, "shared-m1")
					assert.Equal(t, aliceConv, conv)
					assert.Equal(t, "Alice original text", body)
					assert.False(t, matrixMessageExists(t, st, first.SourceID, "hidden-only"))
				})

				t.Run("hidden then unhidden", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)

					first, err := imp.Import(ctx, aliceHiddenDB, opts)
					require.NoError(t, err)
					assert.False(t, matrixMessageExists(t, st, first.SourceID, "hidden-only"))
					assert.False(t, matrixMessageExists(t, st, first.SourceID, "reply-m1"))
					_, conv, body := matrixMessageByKey(t, st, first.SourceID, "shared-m1")
					assert.Equal(t, bobConv, conv)
					assert.Equal(t, "Bob duplicate copy", body)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					// Once Alice's chat is visible again, shared-m1 stays owned by Bob
					// (no oscillation) while Alice's unique messages import into Alice.
					_, err = imp.Import(ctx, bothVisibleDB, opts)
					require.NoError(t, err)
					_, conv, body = matrixMessageByKey(t, st, first.SourceID, "shared-m1")
					assert.Equal(t, bobConv, conv)
					assert.Equal(t, "Bob duplicate copy", body)
					_, replyConv, _ := matrixMessageByKey(t, st, first.SourceID, "reply-m1")
					assert.Equal(t, aliceConv, replyConv)
				})
			},
		},
		{
			name: "mapped phone and lid copies fold shared text and alias caption in both orders",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				phoneOnlyDB := createMatrixAndroidDB(t, `
					INSERT INTO message VALUES
						(1, 10, 0, 'shared-txt-cap', 1, 1700000001000, 1, 'Base text', 0, 0);
					INSERT INTO message_media VALUES
						(1, 'image/jpeg', 1024, 'Media/WhatsApp Images/first.jpg', 800, 600, NULL, NULL);
				`)
				makeBothDB := func(lidSortTS int64) string {
					return createMatrixAndroidDB(t, fmt.Sprintf(`
						CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
						INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
						INSERT INTO jid_map VALUES (2, 1);
						INSERT INTO chat VALUES (20, 2, 0, NULL, 0, %d);
						INSERT INTO message VALUES
							(1, 10, 0, 'shared-txt-cap', 1, 1700000001000, 1, 'Base text', 0, 0),
							(2, 20, 0, 'shared-txt-cap', 2, 1700000001000, 1, 'Base text', 0, 0);
						INSERT INTO message_media VALUES
							(1, 'image/jpeg', 1024, 'Media/WhatsApp Images/first.jpg', 800, 600, NULL, NULL),
							(2, 'image/jpeg', 1024, 'Media/WhatsApp Images/second.jpg', 800, 600, NULL, 'Extra caption');
					`, lidSortTS))
				}

				t.Run("phone-only then phone-and-alias (lid newer)", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)
					engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

					first, err := imp.Import(ctx, phoneOnlyDB, opts)
					require.NoError(t, err)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					bothDB := makeBothDB(1700000099000)
					_, err = imp.Import(ctx, bothDB, opts)
					require.NoError(t, err)

					_, conv, body := matrixMessageByKey(t, st, first.SourceID, "shared-txt-cap")
					assert.Equal(t, aliceConv, conv)
					assert.Equal(t, "Base text\n\nExtra caption", body)
					for _, term := range []string{"Base", "Extra"} {
						hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
						require.NoError(t, err)
						assert.Len(t, hits, 1, "expected FTS hit for %q", term)
					}
				})

				t.Run("phone-and-alias then phone-and-alias replay", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)
					bothDB := makeBothDB(1699999999000)

					first, err := imp.Import(ctx, bothDB, opts)
					require.NoError(t, err)
					assert.Equal(t, int64(1), first.MessagesAdded)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					_, err = imp.Import(ctx, bothDB, opts)
					require.NoError(t, err)

					_, conv, body := matrixMessageByKey(t, st, first.SourceID, "shared-txt-cap")
					assert.Equal(t, aliceConv, conv)
					assert.Equal(t, "Base text\n\nExtra caption", body)
				})
			},
		},
		{
			name: "empty unmapped lid messages upgrade to phone conversation when jid_map appears",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				unmappedEmptyDB := createMatrixAndroidDB(t, `
					INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000050000);
					INSERT INTO message VALUES
						(1, 10, 0, 'seed-phone', 1, 1700000000000, 0, 'Seed direct message', 0, 0),
						(2, 20, 0, 'empty-lid-alias-cap', 2, 1700000001000, 1, NULL, 0, 0),
						(3, 20, 0, 'empty-lid-phone-cap', 2, 1700000002000, 1, NULL, 0, 0);
				`)
				mappedBothDB := createMatrixAndroidDB(t, `
					CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
					INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
					INSERT INTO jid_map VALUES (2, 1);
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000050000);
					INSERT INTO message VALUES
						(1, 10, 0, 'seed-phone', 1, 1700000000000, 0, 'Seed direct message', 0, 0),
						(10, 10, 0, 'empty-lid-alias-cap', 1, 1700000001000, 1, NULL, 0, 0),
						(20, 20, 0, 'empty-lid-alias-cap', 2, 1700000001000, 1, NULL, 0, 0),
						(11, 10, 0, 'empty-lid-phone-cap', 1, 1700000002000, 1, NULL, 0, 0),
						(21, 20, 0, 'empty-lid-phone-cap', 2, 1700000002000, 1, NULL, 0, 0);
					INSERT INTO message_media VALUES
						(20, 'image/jpeg', 1024, 'Media/WhatsApp Images/alias.jpg', 800, 600, NULL, 'Alias restored caption'),
						(11, 'image/jpeg', 1024, 'Media/WhatsApp Images/phone.jpg', 800, 600, NULL, 'Phone restored caption');
				`)

				assertUpgraded := func(t *testing.T, st *store.Store, sourceID int64) {
					t.Helper()
					_, convA, bodyA := matrixMessageByKey(t, st, sourceID, "empty-lid-alias-cap")
					assert.Equal(t, aliceConv, convA)
					assert.Equal(t, "Alias restored caption", bodyA)

					_, convP, bodyP := matrixMessageByKey(t, st, sourceID, "empty-lid-phone-cap")
					assert.Equal(t, aliceConv, convP)
					assert.Equal(t, "Phone restored caption", bodyP)
				}

				t.Run("empty-lid then mapped-both", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)

					first, err := imp.Import(ctx, unmappedEmptyDB, opts)
					require.NoError(t, err)
					_, initialConv, initialBody := matrixMessageByKey(t, st, first.SourceID, "empty-lid-alias-cap")
					assert.Equal(t, lidConv, initialConv)
					assert.Empty(t, initialBody)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					_, err = imp.Import(ctx, mappedBothDB, opts)
					require.NoError(t, err)
					assertUpgraded(t, st, first.SourceID)
				})

				t.Run("mapped-both then empty-lid then mapped-both", func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)

					first, err := imp.Import(ctx, mappedBothDB, opts)
					require.NoError(t, err)
					shapeArchiveBaseline(t, st, first.SourceID, baseline)

					_, err = imp.Import(ctx, unmappedEmptyDB, opts)
					require.NoError(t, err)

					_, err = imp.Import(ctx, mappedBothDB, opts)
					require.NoError(t, err)
					assertUpgraded(t, st, first.SourceID)
				})
			},
		},
		{
			name: "alias star reactions and media fold without letting alias text overwrite primary",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				mediaDir := t.TempDir()
				imgRel := filepath.Join("Media", "WhatsApp Images", "IMG-FOLD.jpg")
				require.NoError(t, os.MkdirAll(filepath.Join(mediaDir, filepath.Dir(imgRel)), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(mediaDir, imgRel), []byte("folded-image-bytes"), 0o600))

				dbPath := createMatrixAndroidDB(t, `
					CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
					INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
					INSERT INTO jid_map VALUES (2, 1);
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
					INSERT INTO message VALUES
						(1, 10, 0, 'fold-all', 1, 1700000001000, 1, 'Primary text', 0, 0),
						(2, 20, 0, 'fold-all', 2, 1700000001000, 1, 'Alias fallback text', 0, 1);
					INSERT INTO message_media VALUES
						(2, 'image/jpeg', 18, 'Media/WhatsApp Images/IMG-FOLD.jpg', 400, 300, NULL, NULL);
					INSERT INTO message_add_on VALUES (50, 2, 20, 0, 2, 1700000005000, 56);
					INSERT INTO message_add_on_reaction VALUES (50, '👍', 1700000005000);
				`)

				mediaOpts := opts
				mediaOpts.MediaDir = mediaDir
				mediaOpts.AttachmentsDir = t.TempDir()

				first, err := imp.Import(ctx, dbPath, mediaOpts)
				require.NoError(t, err)
				assert.Equal(t, int64(1), first.MessagesAdded)
				assert.Equal(t, int64(1), first.MediaCopied)
				assert.Equal(t, int64(1), first.ReactionsAdded)

				msgID, conv, body := matrixMessageByKey(t, st, first.SourceID, "fold-all")
				assert.Equal(t, aliceConv, conv)
				assert.Equal(t, "Primary text", body)

				labels, err := st.MessageLabelIDsContext(ctx, msgID)
				require.NoError(t, err)
				assert.Len(t, labels, 1, "STARRED label folded from alias")

				atts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
				require.NoError(t, err)
				require.Len(t, atts, 1)
				assert.NotEmpty(t, atts[0].StoragePath)

				shapeArchiveBaseline(t, st, first.SourceID, baseline)
				second, err := imp.Import(ctx, dbPath, mediaOpts)
				require.NoError(t, err)
				assert.Zero(t, second.Errors)
				_, conv2, body2 := matrixMessageByKey(t, st, first.SourceID, "fold-all")
				assert.Equal(t, aliceConv, conv2)
				assert.Equal(t, "Primary text", body2)
			},
		},
		{
			name: "distinct visible chats sharing a message preserve owner conversation and body",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				sharedDB := createMatrixAndroidDB(t, `
					INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
					INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
					INSERT INTO message VALUES
						(1, 10, 0, 'cross-shared', 1, 1700000001000, 0, 'Alice owned body', 0, 0),
						(2, 20, 0, 'cross-shared', 2, 1700000001000, 0, 'Bob secondary body', 0, 1);
				`)

				first, err := imp.Import(ctx, sharedDB, opts)
				require.NoError(t, err)
				assert.Zero(t, first.Errors)
				assert.Equal(t, int64(1), first.MessagesAdded)
				assert.Equal(t, int64(1), first.MessagesSkipped)

				msgID, conv, body := matrixMessageByKey(t, st, first.SourceID, "cross-shared")
				assert.Equal(t, aliceConv, conv)
				assert.Equal(t, "Alice owned body", body)

				labels, err := st.MessageLabelIDsContext(ctx, msgID)
				require.NoError(t, err)
				assert.Len(t, labels, 1, "additive STARRED from secondary copy preserved")

				shapeArchiveBaseline(t, st, first.SourceID, baseline)
				second, err := imp.Import(ctx, sharedDB, opts)
				require.NoError(t, err)
				assert.Zero(t, second.Errors)
				_, conv2, body2 := matrixMessageByKey(t, st, first.SourceID, "cross-shared")
				assert.Equal(t, aliceConv, conv2)
				assert.Equal(t, "Alice owned body", body2)
			},
		},
		{
			name: "apple baseline direct and cross-chat replies remain intact",
			order: func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseline archiveBaseline) {
				t.Helper()
				applePath := createAppleChatFixture(t)
				execAppleFixture(t, applePath, appleReplySchema+`
					INSERT INTO ZWAMEDIAITEM (Z_PK, ZMETADATA) VALUES (1, X'2A0A6469726563742D6F7574');
					INSERT INTO ZWAMESSAGE
						(Z_PK, ZCHATSESSION, ZGROUPMEMBER, ZSTANZAID, ZISFROMME, ZMESSAGEDATE, ZTEXT, ZMESSAGETYPE, ZFROMJID, ZMEDIAITEM)
					VALUES
						(50, 2, 10, 'cross-chat-quote', 0, 700000500, 'quoting direct message from group', 0, '120363000000000000@g.us', 1);
				`)
				first, err := imp.Import(ctx, applePath, appleTestOptions())
				require.NoError(t, err)
				assert.Equal(t, map[string]string{"cross-chat-quote": "direct-out"}, archivedReplies(t, st))

				shapeArchiveBaseline(t, st, first.SourceID, baseline)
				again, err := imp.Import(ctx, applePath, appleTestOptions())
				require.NoError(t, err)
				assert.Equal(t, first.Errors, again.Errors)
				assert.Equal(t, map[string]string{"cross-chat-quote": "direct-out"}, archivedReplies(t, st))
			},
		},
	}

	for _, baseline := range allArchiveBaselines {
		t.Run("baseline="+string(baseline), func(t *testing.T) {
			for _, tc := range runs {
				t.Run(tc.name, func(t *testing.T) {
					st := testutil.NewTestStore(t)
					imp := NewImporter(st, nil)
					opts := DefaultOptions()
					opts.Phone = "+15555550100"
					tc.order(t, st, imp, opts, baseline)
				})
			}
		})
	}
}
