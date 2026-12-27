package cachetest

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2" // Register the DuckDB driver for Parquet queries.
	_ "github.com/mattn/go-sqlite3"    // Register the SQLite driver for fixture archives.
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func OpenAnalyticsStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c := Config(t.TempDir())
	return c, testutil.NewSQLiteTestStoreAt(t, c.DatabaseDSN())
}

func Config(dataDir string) *config.Config {
	return &config.Config{
		HomeDir: dataDir,
		Data: config.DataConfig{
			DataDir: dataDir,
		},
		Server: config.ServerConfig{
			BindAddr: "127.0.0.1",
			APIPort:  8080,
		},
		Analytics: config.AnalyticsConfig{
			Engine:         config.AnalyticsEngineAuto,
			AutoBuildCache: true,
		},
	}
}

// SingleMessageStore seeds an archive for tests that publish a cache and then change it.
func SingleMessageStore(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	requirements := require.New(t)
	c, s := OpenAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	requirements.NoError(err)
	return c, s
}

func PolicyFixture(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c, s := OpenAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
 INSERT INTO sources(id,source_type,identifier) VALUES(1,'beeper','policy@example.com');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'full-room','group_chat'),(2,1,'cold-room','group_chat');
 INSERT INTO participants(id,email_address,display_name) VALUES(1,'full@example.com','Full Sender'),(2,'cold@example.com','Cold Sender');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id,subject,snippet,has_attachments,attachment_count,size_estimate) VALUES(1,1,'m1',1,'beeper','2024-01-01 00:00:00',1,'needle full','retained full',1,1,10),(2,1,'m2',2,'beeper','2024-01-02 00:00:00',2,'needle cold','retained cold',1,1,20);
 INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(1,1,'from'),(2,2,'from');
 INSERT INTO attachments(id,message_id,filename,mime_type,size,storage_path) VALUES(1,1,'full.txt','text/plain',3,'full.txt'),(2,2,'cold.txt','text/plain',7,'cold.txt');
 `)
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Full))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "cold-room", conversationpolicy.Cold))
	return c, s
}

// SetPairedCacheSnapshotMode is for tests that run the same assertions
// with the platform default and the forced CSV fallback.
func SetPairedCacheSnapshotMode(t *testing.T, forceCSV bool) {
	t.Helper()
	if !forceCSV {
		t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "")
		return
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" || !duckdbutil.DownloadedExtensionsSupported() {
		t.Skip("the platform case already uses the CSV snapshot")
	}
	t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
}

// SetupSQLite creates a test SQLite database with realistic email data.
func SetupSQLite(t *testing.T) string {
	t.Helper()

	tmpDir := t.TempDir()

	dbPath := filepath.Join(tmpDir, "test.db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open sqlite")
	defer func() { _ = db.Close() }()

	// Create schema
	schema := `
		CREATE TABLE source_merge_archive_only_messages (message_id INTEGER PRIMARY KEY);
		CREATE TABLE imap_message_memberships (message_id INTEGER, source_id INTEGER, flags TEXT);
		CREATE TABLE imap_drafts (current_message_id INTEGER, pending_original_message_id INTEGER);
		CREATE TABLE gmail_drafts (current_message_id INTEGER, pending_original_message_id INTEGER);
		CREATE TABLE sources (
			id INTEGER PRIMARY KEY,
			source_type TEXT NOT NULL DEFAULT 'gmail',
			identifier TEXT NOT NULL UNIQUE,
			display_name TEXT
		);

		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_message_id TEXT NOT NULL,
			rfc822_message_id TEXT,
			conversation_id INTEGER,
			subject TEXT,
			snippet TEXT,
			sent_at TIMESTAMP,
			received_at TIMESTAMP,
			size_estimate INTEGER,
			has_attachments BOOLEAN DEFAULT FALSE,
			hidden_text_present BOOLEAN NOT NULL DEFAULT FALSE,
			attachment_count INTEGER DEFAULT 0,
			deleted_from_source_at TIMESTAMP,
			list_id TEXT,
			sender_id INTEGER,
			message_type TEXT NOT NULL DEFAULT 'email',
			is_from_me BOOLEAN DEFAULT FALSE,
			is_sent BOOLEAN DEFAULT TRUE,
			metadata TEXT,
			deleted_at DATETIME,
			UNIQUE(source_id, source_message_id)
		);

		CREATE TABLE participants (
			id INTEGER PRIMARY KEY,
			email_address TEXT NOT NULL UNIQUE,
			domain TEXT,
			display_name TEXT,
			phone_number TEXT
		);

		CREATE TABLE participant_identifiers (
			id INTEGER PRIMARY KEY,
			participant_id INTEGER NOT NULL REFERENCES participants(id),
			identifier_type TEXT NOT NULL,
			identifier_value TEXT NOT NULL,
			display_value TEXT,
			is_primary BOOLEAN DEFAULT FALSE,
			service_id INTEGER,
			scope_kind TEXT,
			scope_value TEXT,
			UNIQUE(identifier_type, identifier_value)
		);

		CREATE TABLE message_recipients (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id),
			participant_id INTEGER NOT NULL REFERENCES participants(id),
			recipient_type TEXT NOT NULL,
			display_name TEXT,
			email_address TEXT, is_relayed BOOLEAN NOT NULL DEFAULT FALSE
		);

		CREATE TABLE labels (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_label_id TEXT,
			name TEXT NOT NULL,
			label_type TEXT,
			system_role TEXT
		);

		CREATE TABLE message_labels (
			message_id INTEGER NOT NULL REFERENCES messages(id),
			label_id INTEGER NOT NULL REFERENCES labels(id),
			PRIMARY KEY (message_id, label_id)
		);

		CREATE INDEX idx_message_labels_label ON message_labels(label_id);

		CREATE TABLE attachments (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id),
			filename TEXT,
			mime_type TEXT,
			size INTEGER,
			content_hash TEXT
		);

		CREATE TABLE conversations (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_conversation_id TEXT,
			title TEXT,
			conversation_type TEXT NOT NULL DEFAULT 'email'
		);

		CREATE TABLE conversation_participants (
			conversation_id INTEGER NOT NULL REFERENCES conversations(id),
			participant_id INTEGER NOT NULL REFERENCES participants(id),
			PRIMARY KEY (conversation_id, participant_id)
		);

		CREATE TABLE conversation_policy (conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE, effective_tier TEXT NOT NULL DEFAULT 'full' CHECK(effective_tier IN ('full','cold','stub','skip')), override_tier TEXT CHECK(override_tier IN ('full','cold','stub','skip')), last_activity_at DATETIME);
		CREATE TABLE communication_services (id INTEGER PRIMARY KEY, slug TEXT NOT NULL UNIQUE);
		CREATE TABLE participant_contact_observations (
			id INTEGER PRIMARY KEY, participant_id INTEGER NOT NULL, source_id INTEGER,
			address_kind TEXT NOT NULL, service_id INTEGER, scope_kind TEXT, scope_value TEXT,
			provider_user_id TEXT, original_value TEXT, normalized_value TEXT NOT NULL,
			source TEXT NOT NULL, source_ref TEXT,
			active_until DATETIME, superseded_at DATETIME
		);
		CREATE TABLE participant_contact_observation_conversations (observation_id INTEGER NOT NULL, conversation_id INTEGER NOT NULL, PRIMARY KEY(observation_id, conversation_id));
		CREATE TABLE archive_metadata (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);

		CREATE TABLE account_identities (
			source_id INTEGER NOT NULL REFERENCES sources(id),
			address TEXT NOT NULL,
			source_signal TEXT NOT NULL DEFAULT '',
			confirmed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (source_id, address)
		);

		CREATE TABLE participant_links (
			participant_a INTEGER NOT NULL REFERENCES participants(id),
			participant_b INTEGER NOT NULL REFERENCES participants(id),
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (participant_a, participant_b),
			CHECK (participant_a < participant_b)
		);

		CREATE TABLE persons (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			vcard_uid TEXT NOT NULL UNIQUE,
			display_name TEXT,
			revision INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE person_participants (
			person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
			participant_id INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
			PRIMARY KEY (person_id, participant_id),
			UNIQUE(participant_id)
		);
		CREATE TABLE person_contact_points (
			person_id INTEGER NOT NULL, address_kind TEXT NOT NULL, normalized_value TEXT NOT NULL,
			source TEXT NOT NULL, active_until DATETIME, superseded_at DATETIME
		);
	`

	if _, err := db.ExecContext(t.Context(), schema); err != nil {
		_ = os.RemoveAll(tmpDir)
		require.NoError(t, err, "create schema")
	}

	// Insert test data
	testData := `
		-- Source
		INSERT INTO sources (id, identifier, display_name) VALUES (1, 'test@gmail.com', 'Test Account');

		-- Participants
		INSERT INTO participants (id, email_address, domain, display_name) VALUES
			(1, 'alice@example.com', 'example.com', 'Alice Smith'),
			(2, 'bob@company.org', 'company.org', 'Bob Jones'),
			(3, 'carol@example.com', 'example.com', 'Carol White'),
			(4, 'dan@other.net', 'other.net', 'Dan Brown');

		INSERT INTO participant_identifiers
			(participant_id, identifier_type, identifier_value, display_value, is_primary) VALUES
			(1, 'email', 'alice@example.com', 'Alice Smith <alice@example.com>', 1),
			(2, 'email', 'bob@company.org', 'bob@company.org', 1);

		-- Labels
		INSERT INTO labels (id, source_id, name) VALUES
			(1, 1, 'INBOX'),
			(2, 1, 'Work'),
			(3, 1, 'IMPORTANT');

		-- Messages (5 messages across 3 months)
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments) VALUES
			(1, 1, 'msg1', 101, 'Hello World', 'Preview 1', '2024-01-15 10:00:00', 1000, 0),
			(2, 1, 'msg2', 101, 'Re: Hello', 'Preview 2', '2024-01-16 11:00:00', 2000, 1),
			(3, 1, 'msg3', 102, 'Follow up', 'Preview 3', '2024-02-01 09:00:00', 1500, 0),
			(4, 1, 'msg4', 103, 'Question', 'Preview 4', '2024-02-15 14:00:00', 3000, 1),
			(5, 1, 'msg5', 104, 'Final', 'Preview 5', '2024-03-01 16:00:00', 500, 0);

		-- Message recipients
		-- msg1: from alice (with envelope snapshot), to bob+carol
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address) VALUES
			(1, 1, 'from', 'Alice Smith', 'alice-envelope@example.com'),
			(1, 2, 'to', 'Bob Jones', NULL),
			(1, 3, 'to', 'Carol White', NULL);
		-- msg2: from alice, to bob, cc dan
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES
			(2, 1, 'from', 'Alice Smith'),
			(2, 2, 'to', 'Bob Jones'),
			(2, 4, 'cc', 'Dan Brown');
		-- msg3: from alice, to bob
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES
			(3, 1, 'from', 'Alice Smith'),
			(3, 2, 'to', 'Bob Jones');
		-- msg4: from bob, to alice
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES
			(4, 2, 'from', 'Bob Jones'),
			(4, 1, 'to', 'Alice Smith');
		-- msg5: from bob, to alice
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES
			(5, 2, 'from', 'Bob Jones'),
			(5, 1, 'to', 'Alice Smith');

		-- Message labels
		INSERT INTO message_labels (message_id, label_id) VALUES
			(1, 1), (1, 2),  -- msg1: INBOX, Work
			(2, 1), (2, 3),  -- msg2: INBOX, IMPORTANT
			(3, 1),          -- msg3: INBOX
			(4, 1), (4, 2),  -- msg4: INBOX, Work
			(5, 1);          -- msg5: INBOX

		-- Attachments
		INSERT INTO attachments (message_id, filename, mime_type, size) VALUES
			(2, 'document.pdf', 'application/pdf', 10000),
			(2, 'image.png', 'image/png', 5000),
			(4, 'report.xlsx', 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet', 20000);

		-- Conversations
		INSERT INTO conversations (id, source_id, source_conversation_id, title) VALUES
			(101, 1, 'thread101', 'Hello World Thread'),
			(102, 1, 'thread102', 'Follow up Thread'),
			(103, 1, 'thread103', 'Question Thread'),
			(104, 1, 'thread104', 'Final Thread');

		INSERT INTO conversation_participants (conversation_id, participant_id) VALUES
			(101, 1), (101, 2), (101, 3), (102, 1), (102, 2),
			(103, 1), (103, 2), (104, 1), (104, 2);
	`

	_, err = db.ExecContext(t.Context(), testData)
	require.NoError(t, err, "insert test data")

	return tmpDir
}

// CountCachedMessages returns how many message rows with the given ID (or all
// rows when id == 0) exist across the cache's hive-partitioned Parquet files.
func CountCachedMessages(t *testing.T, analyticsDir string, id int64) int {
	t.Helper()
	duck, err := sql.Open("duckdb", "")
	require.NoError(t, err, "open duckdb")
	defer func() { _ = duck.Close() }()
	pattern := strings.ReplaceAll(filepath.Join(analyticsDir, "messages", "**", "*.parquet"), "'", "''")
	where := ""
	if id != 0 {
		where = fmt.Sprintf(" WHERE id = %d", id)
	}
	var rows int
	require.NoError(t, duck.QueryRowContext(t.Context(), fmt.Sprintf(
		"SELECT COUNT(*) FROM read_parquet('%s', hive_partitioning=true)%s", pattern, where,
	)).Scan(&rows), "count message rows")
	return rows
}

// SetupSQLiteEmpty creates a test SQLite database with schema and metadata
// (sources, labels, participants) but zero messages. This simulates a freshly
// initialized account that has been synced but has no exportable messages.
func SetupSQLiteEmpty(t *testing.T) string {
	t.Helper()

	tmpDir := t.TempDir()

	dbPath := filepath.Join(tmpDir, "test.db")
	db, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open sqlite")
	defer func() { _ = db.Close() }()

	schema := `
		CREATE TABLE source_merge_archive_only_messages (message_id INTEGER PRIMARY KEY);
		CREATE TABLE imap_message_memberships (message_id INTEGER, source_id INTEGER, flags TEXT);
		CREATE TABLE imap_drafts (current_message_id INTEGER, pending_original_message_id INTEGER);
		CREATE TABLE gmail_drafts (current_message_id INTEGER, pending_original_message_id INTEGER);
		CREATE TABLE sources (
			id INTEGER PRIMARY KEY,
			source_type TEXT NOT NULL DEFAULT 'gmail',
			identifier TEXT NOT NULL UNIQUE,
			display_name TEXT
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_message_id TEXT NOT NULL,
			rfc822_message_id TEXT,
			conversation_id INTEGER,
			subject TEXT,
			snippet TEXT,
			sent_at TIMESTAMP,
			received_at TIMESTAMP,
			size_estimate INTEGER,
			has_attachments BOOLEAN DEFAULT FALSE,
			hidden_text_present BOOLEAN NOT NULL DEFAULT FALSE,
			attachment_count INTEGER DEFAULT 0,
			deleted_from_source_at TIMESTAMP,
			list_id TEXT,
			sender_id INTEGER,
			message_type TEXT NOT NULL DEFAULT 'email',
			is_from_me BOOLEAN DEFAULT FALSE,
			is_sent BOOLEAN DEFAULT TRUE,
			metadata TEXT,
			deleted_at DATETIME,
			UNIQUE(source_id, source_message_id)
		);
		CREATE TABLE participants (
			id INTEGER PRIMARY KEY,
			email_address TEXT NOT NULL UNIQUE,
			domain TEXT,
			display_name TEXT,
			phone_number TEXT
		);
		CREATE TABLE participant_identifiers (
			id INTEGER PRIMARY KEY, participant_id INTEGER, identifier_type TEXT, identifier_value TEXT,
			display_value TEXT, is_primary BOOLEAN, service_id INTEGER, scope_kind TEXT, scope_value TEXT
		);
		CREATE TABLE message_recipients (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id),
			participant_id INTEGER NOT NULL REFERENCES participants(id),
			recipient_type TEXT NOT NULL,
			display_name TEXT,
			email_address TEXT, is_relayed BOOLEAN NOT NULL DEFAULT FALSE
		);
		CREATE TABLE labels (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_label_id TEXT,
			name TEXT NOT NULL,
			label_type TEXT,
			system_role TEXT
		);
		CREATE TABLE message_labels (
			message_id INTEGER NOT NULL REFERENCES messages(id),
			label_id INTEGER NOT NULL REFERENCES labels(id),
			PRIMARY KEY (message_id, label_id)
		);
		CREATE INDEX idx_message_labels_label ON message_labels(label_id);
		CREATE TABLE attachments (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id),
			filename TEXT,
			mime_type TEXT,
			size INTEGER,
			content_hash TEXT
		);
		CREATE TABLE conversations (
			id INTEGER PRIMARY KEY,
			source_id INTEGER NOT NULL REFERENCES sources(id),
			source_conversation_id TEXT,
			title TEXT,
			conversation_type TEXT NOT NULL DEFAULT 'email'
		);
		CREATE TABLE conversation_participants (
			conversation_id INTEGER NOT NULL REFERENCES conversations(id),
			participant_id INTEGER NOT NULL REFERENCES participants(id),
			PRIMARY KEY (conversation_id, participant_id)
		);

		CREATE TABLE conversation_policy (conversation_id INTEGER PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE, effective_tier TEXT NOT NULL DEFAULT 'full' CHECK(effective_tier IN ('full','cold','stub','skip')), override_tier TEXT CHECK(override_tier IN ('full','cold','stub','skip')), last_activity_at DATETIME);
		CREATE TABLE communication_services (id INTEGER PRIMARY KEY, slug TEXT NOT NULL UNIQUE);
		CREATE TABLE participant_contact_observations (id INTEGER PRIMARY KEY, participant_id INTEGER NOT NULL, source_id INTEGER, address_kind TEXT NOT NULL, service_id INTEGER, scope_kind TEXT, scope_value TEXT, provider_user_id TEXT, original_value TEXT, normalized_value TEXT NOT NULL, source TEXT NOT NULL, source_ref TEXT, active_until DATETIME, superseded_at DATETIME);
		CREATE TABLE participant_contact_observation_conversations (observation_id INTEGER NOT NULL, conversation_id INTEGER NOT NULL, PRIMARY KEY(observation_id, conversation_id));
		CREATE TABLE archive_metadata (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		);

		CREATE TABLE account_identities (
			source_id INTEGER NOT NULL REFERENCES sources(id),
			address TEXT NOT NULL,
			source_signal TEXT NOT NULL DEFAULT '',
			confirmed_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (source_id, address)
		);

		CREATE TABLE participant_links (
			participant_a INTEGER NOT NULL REFERENCES participants(id),
			participant_b INTEGER NOT NULL REFERENCES participants(id),
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (participant_a, participant_b),
			CHECK (participant_a < participant_b)
		);

		CREATE TABLE persons (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			vcard_uid TEXT NOT NULL UNIQUE,
			display_name TEXT,
			revision INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);

		CREATE TABLE person_participants (
			person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
			participant_id INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
			PRIMARY KEY (person_id, participant_id),
			UNIQUE(participant_id)
		);
		CREATE TABLE person_contact_points (
			person_id INTEGER NOT NULL, address_kind TEXT NOT NULL, normalized_value TEXT NOT NULL,
			source TEXT NOT NULL, active_until DATETIME, superseded_at DATETIME
		);
	`
	_, err = db.ExecContext(t.Context(), schema)
	require.NoError(t, err, "create schema")

	// Insert metadata but NO messages
	metadata := `
		INSERT INTO sources (id, identifier, display_name) VALUES (1, 'test@gmail.com', 'Test Account');
		INSERT INTO participants (id, email_address, domain, display_name) VALUES (1, 'alice@example.com', 'example.com', 'Alice');
		INSERT INTO labels (id, source_id, name) VALUES (1, 1, 'INBOX');
	`
	_, err = db.ExecContext(t.Context(), metadata)
	require.NoError(t, err, "insert metadata")

	return tmpDir
}

// WriteSyncState writes a _last_sync.json file to the analytics directory.
func WriteSyncState(t *testing.T, analyticsDir string, lastMessageID int64) {
	t.Helper()
	WriteSyncStateAt(t, analyticsDir, lastMessageID, time.Now())
}

// WriteSyncStateAt writes a _last_sync.json file with an explicit timestamp.
func WriteSyncStateAt(t *testing.T, analyticsDir string, lastMessageID int64, syncAt time.Time) {
	t.Helper()
	state := cachepub.CacheSyncState{
		LastMessageID: lastMessageID,
		LastSyncAt:    syncAt,
		SchemaVersion: cachepub.CacheSchemaVersion,
		// These fingerprints hash zero rows in these fixtures, so they are
		// the empty-input sha256 digest.
		ConversationParticipantsFingerprint: "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		ConversationTypesFingerprint:        "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		UnsentFingerprint:                   "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
	}
	WriteTestCacheState(t, analyticsDir, state)
}

func WriteTestCacheState(t *testing.T, analyticsDir string, state cachepub.CacheSyncState) {
	t.Helper()
	require.NoError(t, os.MkdirAll(analyticsDir, 0755), "MkdirAll analytics")
	data, err := json.Marshal(state)
	require.NoError(t, err, "marshal sync state")
	require.NoError(t, os.WriteFile(filepath.Join(analyticsDir, "_last_sync.json"), data, 0o600), "write sync state")
}

// CreateFakeParquet creates fake parquet files for all required directories
// to simulate a complete existing cache.
func CreateFakeParquet(t *testing.T, analyticsDir string) {
	t.Helper()
	requirementsForTest := require.New(t)

	// Messages use hive-partitioned layout
	msgDir := filepath.Join(analyticsDir, "messages", "year=2024")
	requirementsForTest.NoError(os.MkdirAll(msgDir, 0755), "MkdirAll messages")
	requirementsForTest.NoError(os.WriteFile(filepath.Join(msgDir, "data.parquet"), []byte("fake"), 0o600), "write messages parquet")
	// Other required tables use flat layout.
	for _, dir := range cachepub.RequiredParquetDirs {
		if dir == "messages" {
			continue
		}
		d := filepath.Join(analyticsDir, dir)
		requirementsForTest.NoError(os.MkdirAll(d, 0755), "MkdirAll %s", dir)
		requirementsForTest.NoError(os.WriteFile(filepath.Join(d, "data.parquet"), []byte("fake"), 0o600), "write %s parquet", dir)
	}
	state, err := cachepub.ReadCacheSyncState(analyticsDir)
	if err == nil {
		fingerprint, fingerprintErr := cachepub.CacheDatasetFingerprint(analyticsDir)
		requirementsForTest.NoError(fingerprintErr)
		state.PublishedAt = time.Now().UTC()
		state.DatasetFingerprint = fingerprint
		data, marshalErr := json.Marshal(state)
		requirementsForTest.NoError(marshalErr)
		requirementsForTest.NoError(os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))
	}
}

func MustInspectCacheReadiness(t *testing.T, analyticsDir string) cachepub.CacheReadiness {
	t.Helper()
	readiness, err := cachepub.InspectCacheReadiness(analyticsDir)
	require.NoError(t, err)
	return readiness
}

func SnapshotCacheBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	files := os.DirFS(root)
	require.NoError(t, fs.WalkDir(files, ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := fs.ReadFile(files, path)
		if err != nil {
			return fmt.Errorf("read cache snapshot %s: %w", path, err)
		}
		out[path] = string(data)
		return nil
	}))
	return out
}

func SnapshotMessagesDatasetBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	return SnapshotCacheBytes(t, filepath.Join(root, "messages"))
}

func ExplainQueryPlan(t *testing.T, s *store.Store, sql string, args ...any) string {
	t.Helper()
	rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+sql, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		b.WriteString(detail)
		b.WriteString("\n")
	}
	require.NoError(t, rows.Err())
	return b.String()
}

func SummaryIDs(rows []query.MessageSummary) []int64 {
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	slices.Sort(ids)
	return ids
}

const CalendarBoundaryEventID = "utf8-boundary-event"

func ReadCalendarBoundarySnippet(t *testing.T, analyticsDir string) string {
	t.Helper()
	require := require.New(t)

	duckDB, err := sql.Open("duckdb", "")
	require.NoError(err, "open DuckDB")
	defer func() {
		assert.NoError(t, duckDB.Close(), "close DuckDB")
	}()

	pattern := filepath.Join(analyticsDir, "messages", "**", "*.parquet")
	var count int
	require.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT COUNT(*)
		FROM read_parquet(?, hive_partitioning=true)
		WHERE source_message_id = ? AND message_type = ?`,
		pattern,
		CalendarBoundaryEventID,
		gcal.MessageTypeCalendarEvent,
	).Scan(&count), "count boundary event in Parquet")
	require.Equal(1, count, "boundary event must have exactly one Parquet row")

	var got sql.NullString
	require.NoError(duckDB.QueryRowContext(t.Context(), `
		SELECT snippet
		FROM read_parquet(?, hive_partitioning=true)
		WHERE source_message_id = ? AND message_type = ?`,
		pattern,
		CalendarBoundaryEventID,
		gcal.MessageTypeCalendarEvent,
	).Scan(&got), "read boundary snippet from Parquet")
	require.True(got.Valid, "Parquet snippet must be non-NULL")
	return got.String
}

type UnsentFixture struct {
	Store                                                            *store.Store
	DBPath, Analytics                                                string
	SourceID, ConversationID, OwnerID, AliceID, DraftID, SentLabelID int64
	SentAt                                                           time.Time
}

func NewUnsentSource(t *testing.T) UnsentFixture {
	t.Helper()
	testutil.SkipIfPostgres(t, "analytics cache is SQLite-only")
	require := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "archive.db")
	analytics := filepath.Join(t.TempDir(), "analytics")
	st, err := store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchema())
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "owner@example.test", "manual"))
	labels, err := st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{
		"DRAFT": {Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts},
		"SENT":  {Name: "Sent", Type: "system", SystemRole: store.LabelSystemRoleSent},
	})
	require.NoError(err)
	owner, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(err)
	conv, err := st.EnsureConversationWithType(src.ID, "thread", "email_thread", "Hello")
	require.NoError(err)
	july1 := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	july20 := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	received, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: conv, SourceMessageID: "received", MessageType: "email",
		SenderID: sql.NullInt64{Int64: alice, Valid: true}, SentAt: sql.NullTime{Time: july1, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(received, "to", []int64{owner}, []string{"Owner"}))

	draft, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: conv, SourceMessageID: "draft", MessageType: "email",
		SenderID: sql.NullInt64{Int64: owner, Valid: true}, SentAt: sql.NullTime{Time: july20, Valid: true}, IsFromMe: true,
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(draft, "to", []int64{alice}, []string{"Alice"}))
	require.NoError(st.ReplaceMessageLabels(draft, []int64{labels["DRAFT"]}))
	f := UnsentFixture{Store: st, DBPath: dbPath, Analytics: analytics,
		SourceID: src.ID, ConversationID: conv, OwnerID: owner, AliceID: alice,
		DraftID: draft, SentLabelID: labels["SENT"], SentAt: july20}
	return f
}
