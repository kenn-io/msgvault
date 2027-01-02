package conversationtest

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestParticipantChatProvenanceUsesSenderAndRecipientIndexes(t *testing.T) {
	assertions := assert.New(t)
	s := testutil.NewSQLiteTestStore(t)
	query := `SELECT p.id FROM participants p WHERE ` +
		store.FullParticipantNameWhere("p.id", "'Synthetic Name'")
	plan := explainSQLitePlan(t, s.DB(), query)
	assertions.Contains(plan, "SEARCH policy_message USING INDEX idx_messages_sender")
	assertions.Contains(plan, "SEARCH policy_recipient USING INDEX idx_message_recipients_participant")
	assertions.Contains(plan, "SEARCH policy_observation USING INDEX idx_participant_observations_participant")
	assertions.NotContains(plan, "SEARCH policy_observation USING INDEX idx_participant_observations_source")
}

// TestParticipantExportQueriesMatchPerRowPredicates verifies that the rewritten
// native history predicate and the bulk SQLite export queries agree on every
// participant column and identifier across NULLs, deleted/hidden messages,
// source scoping, provider aliases, deleted chat sources, and curated contact
// points.
func TestParticipantExportQueriesMatchPerRowPredicates(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()

	st := testutil.NewTestStore(t)

	waSrc, err := st.GetOrCreateSource("whatsapp", "wa-owner")
	requirements.NoError(err)
	imsgSrc, err := st.GetOrCreateSource("apple_messages", "imsg-owner")
	requirements.NoError(err)
	smsSrc, err := st.GetOrCreateSource("synctech-sms", "sms-owner")
	requirements.NoError(err)
	sigSrc, err := st.GetOrCreateSource("signal_export", "sig-owner")
	requirements.NoError(err)
	gmailSrc, err := st.GetOrCreateSource("gmail", "owner@example.test")
	requirements.NoError(err)
	slackSrc, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	requirements.NoError(err)
	deletedChatSrc, err := st.GetOrCreateSource("discord", "guild-removed")
	requirements.NoError(err)

	waRoom, err := st.EnsureConversation(ctx, waSrc.ID, "wa-room", "WA")
	requirements.NoError(err)
	imsgRoom, err := st.EnsureConversation(ctx, imsgSrc.ID, "imsg-room", "iMsg")
	requirements.NoError(err)
	smsRoom, err := st.EnsureConversation(ctx, smsSrc.ID, "sms-room", "SMS")
	requirements.NoError(err)
	sigRoom, err := st.EnsureConversation(ctx, sigSrc.ID, "sig-room", "Signal")
	requirements.NoError(err)
	gmailRoom, err := st.EnsureConversation(ctx, gmailSrc.ID, "mail-room", "Mail")
	requirements.NoError(err)
	coldSlackRoom, err := st.EnsureConversation(ctx, slackSrc.ID, "slack-cold", "Cold")
	requirements.NoError(err)
	fullSlackRoom, err := st.EnsureConversation(ctx, slackSrc.ID, "slack-full", "Full")
	requirements.NoError(err)
	removedDiscordRoom, err := st.EnsureConversation(ctx, deletedChatSrc.ID, "disc-cold", "Cold Discord")
	requirements.NoError(err)

	requirements.NoError(st.SetConversationPolicyOverride(ctx, slackSrc.ID, "slack-cold", conversationpolicy.Cold))
	requirements.NoError(st.SetConversationPolicyOverride(ctx, slackSrc.ID, "slack-full", conversationpolicy.Full))
	requirements.NoError(st.SetConversationPolicyOverride(ctx, deletedChatSrc.ID, "disc-cold", conversationpolicy.Cold))

	insertParticipant := func(email, domain, name, phone sql.NullString) int64 {
		var id int64
		requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
			INSERT INTO participants(email_address, domain, display_name, phone_number)
			VALUES(?, ?, ?, ?) RETURNING id
		`), email, domain, name, phone).Scan(&id))
		return id
	}
	nullStr := func(v string) sql.NullString { return sql.NullString{String: v, Valid: true} }
	noStr := sql.NullString{}

	insertIdent := func(pid int64, typ, val string) {
		_, err := st.DB().ExecContext(ctx, st.Rebind(`
			INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value, is_primary)
			VALUES(?, ?, ?, ?, FALSE)
		`), pid, typ, val, val)
		requirements.NoError(err)
	}
	insertMsg := func(sourceID, roomID int64, sourceMsgID, msgType string, sender sql.NullInt64, deletedAt, deletedFromSource sql.NullString, recipients ...int64) {
		var id int64
		requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
			INSERT INTO messages(source_id, source_message_id, conversation_id, sender_id, message_type, deleted_at, deleted_from_source_at)
			VALUES(?, ?, ?, ?, ?, ?, ?) RETURNING id
		`), sourceID, sourceMsgID, roomID, sender, msgType, deletedAt, deletedFromSource).Scan(&id))
		for _, r := range recipients {
			_, err := st.DB().ExecContext(ctx, st.Rebind(`
				INSERT INTO message_recipients(message_id, participant_id, recipient_type)
				VALUES(?, ?, 'to')
			`), id, r)
			requirements.NoError(err)
		}
	}
	addChatMember := func(roomID, pid int64) {
		_, err := st.DB().ExecContext(ctx, st.Rebind(`
			INSERT INTO conversation_participants(conversation_id, participant_id) VALUES(?, ?)
		`), roomID, pid)
		requirements.NoError(err)
	}

	// 1. Pure non-chat participant with NULL email but non-NULL domain.
	nonChatDomainOnly := insertParticipant(noStr, nullStr("orphan.test"), nullStr("Non Chat"), nullStr("+15550000001"))
	insertIdent(nonChatDomainOnly, "whatsapp", "+15550000001")

	// 2. Chat-provenance participant with NULL email and non-NULL domain (both must be withheld).
	chatDomainOnly := insertParticipant(noStr, nullStr("cold.test"), nullStr("Cold Domain"), noStr)
	addChatMember(coldSlackRoom, chatDomainOnly)
	insertIdent(chatDomainOnly, "slack", "U-DOMAIN")

	// 3. Dual Cold Slack + WhatsApp SENDER ONLY (no message_recipients row).
	dualSenderOnly := insertParticipant(nullStr("sender@example.test"), nullStr("example.test"), nullStr("Sender Only"), nullStr("+15550000003"))
	addChatMember(coldSlackRoom, dualSenderOnly)
	insertIdent(dualSenderOnly, "whatsapp", "+15550000003")
	insertIdent(dualSenderOnly, "phone", "+15550000003")
	insertIdent(dualSenderOnly, "slack", "U-SENDER")
	insertMsg(waSrc.ID, waRoom, "wa-sender-1", "whatsapp", sql.NullInt64{Int64: dualSenderOnly, Valid: true}, noStr, noStr)

	// 4. Dual Cold Slack + WhatsApp RECIPIENT ONLY (sender_id IS NULL on the message).
	dualRecipientNullSender := insertParticipant(noStr, noStr, nullStr("Recipient Null Sender"), nullStr("+15550000004"))
	addChatMember(coldSlackRoom, dualRecipientNullSender)
	insertIdent(dualRecipientNullSender, "whatsapp", "+15550000004")
	insertIdent(dualRecipientNullSender, "phone", "+15550000004")
	insertMsg(waSrc.ID, waRoom, "wa-recip-null-sender", "whatsapp", sql.NullInt64{}, noStr, noStr, dualRecipientNullSender)

	// 5. Dual Cold Slack + DELETED/HIDDEN WhatsApp message (still counts as native history).
	dualDeletedWA := insertParticipant(noStr, noStr, noStr, nullStr("+15550000005"))
	addChatMember(coldSlackRoom, dualDeletedWA)
	insertIdent(dualDeletedWA, "whatsapp", "+15550000005")
	insertIdent(dualDeletedWA, "phone", "+15550000005")
	insertMsg(waSrc.ID, waRoom, "wa-deleted", "whatsapp", sql.NullInt64{Int64: dualDeletedWA, Valid: true}, nullStr("2025-01-02 00:00:00"), nullStr("2025-01-02 00:00:00"))

	// 6. Dual Cold Slack + cross-provider mismatch: has WhatsApp identifier, but only
	//    apple_messages history (must NOT satisfy whatsapp identifier, MUST satisfy imessage).
	dualCrossSource := insertParticipant(noStr, noStr, nullStr("Cross Source"), nullStr("+15550000006"))
	addChatMember(coldSlackRoom, dualCrossSource)
	insertIdent(dualCrossSource, "whatsapp", "+15550000006")
	insertIdent(dualCrossSource, "imessage", "+15550000006")
	insertIdent(dualCrossSource, "phone", "+15550000006")
	insertMsg(imsgSrc.ID, imsgRoom, "imsg-1", "imessage", sql.NullInt64{}, noStr, noStr, dualCrossSource)

	// 7. Dual Cold Slack + provider aliases (synctech-sms -> sms, signal_export -> signal_aci).
	dualAliases := insertParticipant(noStr, noStr, noStr, nullStr("+15550000007"))
	addChatMember(coldSlackRoom, dualAliases)
	insertIdent(dualAliases, "sms", "+15550000007")
	insertIdent(dualAliases, "signal_aci", "aci-0007")
	insertIdent(dualAliases, "whatsapp", "+15550000007") // no WhatsApp history -> withheld
	insertMsg(smsSrc.ID, smsRoom, "sms-1", "sms", sql.NullInt64{Int64: dualAliases, Valid: true}, noStr, noStr)
	insertMsg(sigSrc.ID, sigRoom, "sig-1", "signal", sql.NullInt64{}, noStr, noStr, dualAliases)

	// 8. Dual Cold Slack + curated person contact point supporting email.
	dualCurated := insertParticipant(nullStr("curated@example.test"), nullStr("example.test"), nullStr("Curated"), noStr)
	addChatMember(coldSlackRoom, dualCurated)
	insertIdent(dualCurated, "email", "curated@example.test")
	var personID int64
	requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO persons(display_name, vcard_uid) VALUES('Curated Person', 'uid-curated') RETURNING id
	`)).Scan(&personID))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_participants(person_id, participant_id) VALUES(?, ?)`), personID, dualCurated)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO person_contact_points(person_id, address_kind, original_value, normalized_value, source)
		VALUES(?, 'email', 'curated@example.test', 'curated@example.test', 'user')
	`), personID)
	requirements.NoError(err)

	// 9. Chat provenance via message_recipients ONLY (no conversation_participants, no chat identifier).
	chatRecipientOnly := insertParticipant(nullStr("chatrecip@example.test"), nullStr("example.test"), nullStr("Chat Recip"), noStr)
	insertIdent(chatRecipientOnly, "email", "chatrecip@example.test")
	insertMsg(slackSrc.ID, coldSlackRoom, "slack-cold-1", "slack", sql.NullInt64{}, noStr, noStr, chatRecipientOnly)

	// 10. Full Slack room observation support (must be exported).
	fullSlackMember := insertParticipant(nullStr("full@example.test"), nullStr("example.test"), nullStr("Full Member"), noStr)
	addChatMember(fullSlackRoom, fullSlackMember)
	insertIdent(fullSlackMember, "email", "full@example.test")
	var obsID int64
	requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO participant_contact_observations(participant_id, source_id, address_kind, original_value, normalized_value, source)
		VALUES(?, ?, 'email', 'full@example.test', 'full@example.test', ?) RETURNING id
	`), fullSlackMember, slackSrc.ID, store.ProvenanceArchiveObservation).Scan(&obsID))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO participant_contact_observation_conversations(observation_id, conversation_id) VALUES(?, ?)
	`), obsID, fullSlackRoom)
	requirements.NoError(err)

	// 11. Deleted chat source keeps chat provenance via remaining discord_user_id identifier.
	deletedChatMember := insertParticipant(nullStr("gone@example.test"), nullStr("example.test"), nullStr("Gone"), noStr)
	insertIdent(deletedChatMember, "discord_user_id", "9001")
	insertIdent(deletedChatMember, "email", "gone@example.test")
	insertMsg(deletedChatSrc.ID, removedDiscordRoom, "disc-1", "discord", sql.NullInt64{Int64: deletedChatMember, Valid: true}, noStr, noStr)
	requirements.NoError(testutil.RemoveSource(st, deletedChatSrc.ID))

	// 12. Pure Gmail participant with full values.
	gmailOnly := insertParticipant(nullStr("gmail@example.test"), nullStr("example.test"), nullStr("Gmail User"), noStr)
	insertIdent(gmailOnly, "email", "gmail@example.test")
	insertMsg(gmailSrc.ID, gmailRoom, "mail-1", "email", sql.NullInt64{Int64: gmailOnly, Valid: true}, noStr, noStr)

	// Verify exact expected identifier eligibility on both SQLite and PostgreSQL.
	identWhere := store.FullParticipantIdentifierWhereSQLite("pi")
	if st.IsPostgreSQL() {
		identWhere = store.FullParticipantIdentifierWherePostgres("pi")
	}
	checkIdent := func(pid int64, typ, val string) bool {
		var ok bool
		requirements.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
			SELECT EXISTS(SELECT 1 FROM participant_identifiers pi
				WHERE pi.participant_id = ? AND pi.identifier_type = ? AND pi.identifier_value = ? AND `+identWhere+`)
		`), pid, typ, val).Scan(&ok))
		return ok
	}
	assertions.True(checkIdent(nonChatDomainOnly, "whatsapp", "+15550000001"))
	assertions.False(checkIdent(chatDomainOnly, "slack", "U-DOMAIN"))
	assertions.True(checkIdent(dualSenderOnly, "whatsapp", "+15550000003"), "sender-only WhatsApp message supports whatsapp identifier")
	assertions.True(checkIdent(dualSenderOnly, "phone", "+15550000003"), "sender-only WhatsApp message supports phone identifier")
	assertions.False(checkIdent(dualSenderOnly, "slack", "U-SENDER"), "cold Slack identifier stays withheld")
	assertions.True(checkIdent(dualRecipientNullSender, "whatsapp", "+15550000004"), "recipient-only WhatsApp message with NULL sender_id supports whatsapp identifier")
	assertions.True(checkIdent(dualRecipientNullSender, "phone", "+15550000004"), "recipient-only WhatsApp message supports phone identifier")
	assertions.True(checkIdent(dualDeletedWA, "whatsapp", "+15550000005"), "deleted WhatsApp message still counts as native history")
	assertions.True(checkIdent(dualDeletedWA, "phone", "+15550000005"))
	assertions.False(checkIdent(dualCrossSource, "whatsapp", "+15550000006"), "apple_messages history must not support whatsapp identifier")
	assertions.True(checkIdent(dualCrossSource, "imessage", "+15550000006"), "apple_messages history supports imessage identifier")
	assertions.True(checkIdent(dualCrossSource, "phone", "+15550000006"), "apple_messages history supports phone via imessage identifier")
	assertions.True(checkIdent(dualAliases, "sms", "+15550000007"), "synctech-sms source supports sms identifier")
	assertions.True(checkIdent(dualAliases, "signal_aci", "aci-0007"), "signal_export source supports signal_aci identifier")
	assertions.False(checkIdent(dualAliases, "whatsapp", "+15550000007"), "sms/signal history must not support whatsapp identifier")
	assertions.True(checkIdent(dualCurated, "email", "curated@example.test"), "curated person contact point supports email")
	assertions.False(checkIdent(chatRecipientOnly, "email", "chatrecip@example.test"), "recipient-only cold chat message grants chat provenance")
	assertions.True(checkIdent(fullSlackMember, "email", "full@example.test"), "Full room observation supports email")
	assertions.False(checkIdent(deletedChatMember, "email", "gone@example.test"), "deleted chat source keeps chat provenance via discord_user_id")
	assertions.True(checkIdent(gmailOnly, "email", "gmail@example.test"))

	if st.IsPostgreSQL() {
		return
	}

	// Verify exact row-for-row parity between SQLite bulk export queries and the
	// direct per-row predicates, for both plain and hex-encoded output modes.
	type participantRow struct {
		id     int64
		email  sql.NullString
		domain sql.NullString
		name   sql.NullString
		phone  sql.NullString
	}
	readParticipants := func(query string, decodeHex bool) []participantRow {
		rows, err := st.DB().QueryContext(ctx, query)
		requirements.NoError(err)
		defer func() { requirements.NoError(rows.Close()) }()
		decode := func(v sql.NullString) sql.NullString {
			if !decodeHex || !v.Valid {
				return v
			}
			raw, err := hex.DecodeString(v.String)
			requirements.NoError(err)
			return sql.NullString{String: string(raw), Valid: true}
		}
		var out []participantRow
		for rows.Next() {
			var r participantRow
			requirements.NoError(rows.Scan(&r.id, &r.email, &r.domain, &r.name, &r.phone))
			r.email = decode(r.email)
			r.domain = decode(r.domain)
			r.name = decode(r.name)
			r.phone = decode(r.phone)
			out = append(out, r)
		}
		requirements.NoError(rows.Err())
		return out
	}

	directParticipantsSQL := fmt.Sprintf(`SELECT p.id,
		CASE WHEN %s THEN p.email_address END,
		CASE WHEN %s THEN p.domain END,
		CASE WHEN %s THEN p.display_name END,
		CASE WHEN %s THEN p.phone_number END
		FROM participants p ORDER BY p.id`,
		store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
		store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
		store.FullParticipantNameWhere("p.id", "p.display_name"),
		store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number"),
	)
	directParticipantsHexSQL := fmt.Sprintf(`SELECT p.id,
		HEX(CAST(CASE WHEN %s THEN p.email_address END AS BLOB)),
		HEX(CAST(CASE WHEN %s THEN p.domain END AS BLOB)),
		HEX(CAST(CASE WHEN %s THEN p.display_name END AS BLOB)),
		HEX(CAST(CASE WHEN %s THEN p.phone_number END AS BLOB))
		FROM participants p ORDER BY p.id`,
		store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
		store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
		store.FullParticipantNameWhere("p.id", "p.display_name"),
		store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number"),
	)
	wantParticipants := readParticipants(directParticipantsSQL, false)
	wantParticipantsHex := readParticipants(directParticipantsHexSQL, true)
	gotParticipantsPlain := readParticipants(store.ParticipantExportQuerySQLite(false)+` ORDER BY 1`, false)
	gotParticipantsHex := readParticipants(store.ParticipantExportQuerySQLite(true)+` ORDER BY 1`, true)
	assertions.Equal(wantParticipants, gotParticipantsPlain, "plain SQLite participant export must match per-row predicates")
	assertions.Equal(wantParticipantsHex, gotParticipantsHex, "hex-encoded SQLite participant export must match per-row predicates")

	type identRow struct {
		pid       int64
		typ       string
		val       string
		display   sql.NullString
		isPrimary bool
	}
	readIdents := func(query string, decodeHex bool) []identRow {
		rows, err := st.DB().QueryContext(ctx, query)
		requirements.NoError(err)
		defer func() { requirements.NoError(rows.Close()) }()
		decodeStr := func(v string) string {
			if !decodeHex {
				return v
			}
			raw, err := hex.DecodeString(v)
			requirements.NoError(err)
			return string(raw)
		}
		var out []identRow
		for rows.Next() {
			var r identRow
			requirements.NoError(rows.Scan(&r.pid, &r.typ, &r.val, &r.display, &r.isPrimary))
			r.typ = decodeStr(r.typ)
			r.val = decodeStr(r.val)
			if decodeHex && r.display.Valid {
				r.display = sql.NullString{String: decodeStr(r.display.String), Valid: true}
			}
			out = append(out, r)
		}
		requirements.NoError(rows.Err())
		return out
	}

	directIdentsSQL := `SELECT pi.participant_id, pi.identifier_type, pi.identifier_value, pi.display_value, pi.is_primary
		FROM participant_identifiers pi WHERE ` + store.FullParticipantIdentifierWhereSQLite("pi") + ` ORDER BY pi.participant_id, pi.identifier_type, pi.identifier_value`
	wantIdents := readIdents(directIdentsSQL, false)
	gotIdentsPlain := readIdents(store.ParticipantIdentifierExportQuerySQLite(false)+` ORDER BY 1, 2, 3`, false)
	gotIdentsHex := readIdents(store.ParticipantIdentifierExportQuerySQLite(true)+` ORDER BY 1, 2, 3`, true)
	assertions.Equal(wantIdents, gotIdentsPlain, "plain SQLite participant_identifiers export must match per-row predicate")
	assertions.Equal(wantIdents, gotIdentsHex, "hex-encoded SQLite participant_identifiers export must match per-row predicate")
}

// TestParticipantExportQueryPlansUseIndexes checks EXPLAIN QUERY PLAN for both
// participant export queries and the per-row policy predicates across empty
// statistics, stale small-table statistics, and scaled archive statistics.
func TestParticipantExportQueryPlansUseIndexes(t *testing.T) {
	requirements := require.New(t)
	ctx := t.Context()

	st := testutil.NewSQLiteTestStore(t)
	conn, err := st.DB().Conn(ctx)
	requirements.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })

	states := []struct {
		name  string
		setup string
	}{
		{name: "without_statistics"},
		{
			name: "stale_small_statistics",
			setup: `
				INSERT INTO sources(id, source_type, identifier) VALUES
					(1, 'whatsapp', 'wa-1'),
					(2, 'gmail', 'user@example.test'),
					(3, 'slack', 'T1:U1');
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 40)
				INSERT INTO participants(id, email_address, phone_number, display_name, domain)
				SELECT n,
					CASE WHEN n <= 20 THEN 'u' || n || '@example.test' END,
					CASE WHEN n > 10 THEN '+1555000' || printf('%04d', n) END,
					'User ' || n,
					CASE WHEN n <= 20 THEN 'example.test' END
				FROM seq;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 40)
				INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value)
				SELECT n, 'whatsapp', '+1555000' || printf('%04d', n) FROM seq WHERE n > 10
				UNION ALL
				SELECT n, 'email', 'u' || n || '@example.test' FROM seq WHERE n <= 20
				UNION ALL
				SELECT n, 'slack', 'U' || n FROM seq WHERE n <= 15;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 30)
				INSERT INTO conversations(id, source_id, source_conversation_id, conversation_type)
				SELECT n,
					CASE WHEN n <= 15 THEN 1 WHEN n <= 25 THEN 2 ELSE 3 END,
					'c-' || n,
					CASE WHEN n <= 15 THEN 'direct_chat' WHEN n <= 25 THEN 'email_thread' ELSE 'channel' END
				FROM seq;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 40)
				INSERT INTO conversation_participants(conversation_id, participant_id)
				SELECT (n % 15) + 1, n FROM seq WHERE n > 10
				UNION ALL
				SELECT 26 + (n % 5), n FROM seq WHERE n <= 15;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 200)
				INSERT INTO messages(id, source_id, source_message_id, conversation_id, sender_id, message_type, sent_at)
				SELECT n,
					CASE WHEN n <= 120 THEN 1 WHEN n <= 190 THEN 2 ELSE 3 END,
					'm-' || n,
					CASE WHEN n <= 120 THEN ((n - 1) % 15) + 1 WHEN n <= 190 THEN 16 + ((n - 1) % 10) ELSE 26 + ((n - 1) % 5) END,
					CASE WHEN n <= 120 THEN 11 + ((n - 1) % 30) WHEN n <= 190 THEN ((n - 1) % 20) + 1 ELSE ((n - 1) % 15) + 1 END,
					CASE WHEN n <= 120 THEN 'whatsapp' WHEN n <= 190 THEN 'email' ELSE 'slack' END,
					'2025-01-01 00:00:00'
				FROM seq;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 200)
				INSERT INTO message_recipients(message_id, participant_id, recipient_type, display_name, email_address)
				SELECT n,
					CASE WHEN n <= 120 THEN 11 + (n % 30) WHEN n <= 190 THEN (n % 20) + 1 ELSE (n % 15) + 1 END,
					'to',
					'User ' || n,
					CASE WHEN n > 120 AND n <= 190 THEN 'u' || ((n % 20) + 1) || '@example.test' END
				FROM seq;
				WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 30)
				INSERT INTO participant_contact_observations(participant_id, source_id, address_kind, original_value, normalized_value, source)
				SELECT n,
					CASE WHEN n <= 15 THEN 3 ELSE 1 END,
					CASE WHEN n <= 15 THEN 'email' ELSE 'phone' END,
					CASE WHEN n <= 15 THEN 'u' || n || '@example.test' ELSE '+1555000' || printf('%04d', n) END,
					CASE WHEN n <= 15 THEN 'u' || n || '@example.test' ELSE '+1555000' || printf('%04d', n) END,
					'archive_observation'
				FROM seq;
				INSERT INTO participant_contact_observation_conversations(observation_id, conversation_id)
				SELECT id, CASE WHEN source_id = 3 THEN 26 ELSE 1 END FROM participant_contact_observations;
				INSERT INTO persons(id, display_name, vcard_uid) VALUES (1, 'User 1', 'uid-1'), (2, 'User 2', 'uid-2');
				INSERT INTO person_participants(person_id, participant_id) VALUES (1, 1), (2, 2);
				INSERT INTO person_contact_points(person_id, address_kind, original_value, normalized_value, source) VALUES
					(1, 'email', 'u1@example.test', 'u1@example.test', 'user'),
					(2, 'email', 'u2@example.test', 'u2@example.test', 'user');
				ANALYZE;
			`,
		},
		{
			name: "archive_statistics",
			setup: `
				UPDATE sqlite_stat1
				SET stat = (CAST(stat AS INTEGER) * 10000) ||
					CASE WHEN instr(stat, ' ') > 0 THEN substr(stat, instr(stat, ' ')) ELSE '' END
				WHERE tbl IN (
					'participants', 'participant_identifiers', 'conversations', 'conversation_participants',
					'messages', 'message_recipients', 'participant_contact_observations',
					'participant_contact_observation_conversations', 'persons', 'person_participants', 'person_contact_points'
				);
				ANALYZE sqlite_schema;
			`,
		},
	}

	for _, state := range states {
		if state.setup != "" {
			_, err := conn.ExecContext(ctx, state.setup)
			requirements.NoError(err, state.name)
		}
		t.Run(state.name, func(t *testing.T) {
			for _, qc := range []struct {
				name       string
				query      string
				bulkExport bool
			}{
				{name: "participant_identifiers_export", query: store.ParticipantIdentifierExportQuerySQLite(false), bulkExport: true},
				{name: "participants_export", query: store.ParticipantExportQuerySQLite(false), bulkExport: true},
				{name: "identifier_predicate", query: `SELECT pi.participant_id FROM participant_identifiers pi WHERE ` + store.FullParticipantIdentifierWhereSQLite("pi")},
				{name: "phone_predicate", query: `SELECT p.id FROM participants p WHERE ` + store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")},
			} {
				t.Run(qc.name, func(t *testing.T) {
					assertions := assert.New(t)
					plan := explainSQLitePlan(t, conn, qc.query)
					assertions.Contains(plan, "SEARCH native_message USING INDEX idx_messages_sender (sender_id=?)",
						"native sender arm must look up messages by sender_id:\n%s", plan)
					assertions.Contains(plan, "SEARCH native_recipient USING INDEX idx_message_recipients_participant (participant_id=?)",
						"native recipient arm must look up message_recipients by participant_id:\n%s", plan)
					assertions.NotContains(plan, "SEARCH native_message USING INDEX idx_messages_source",
						"native history must never scan messages by source_id:\n%s", plan)
					assertions.NotContains(plan, "SCAN native_message",
						"native history must never full-scan messages:\n%s", plan)
					assertions.NotContains(plan, "SCAN native_recipient",
						"native history must never full-scan message_recipients:\n%s", plan)
					assertions.Contains(plan, "SEARCH observation_room USING COVERING INDEX sqlite_autoindex_participant_contact_observation_conversations_1 (observation_id=?)",
						"FullObservationWhere must start from observation_room by observation_id:\n%s", plan)
					assertions.NotContains(plan, "SEARCH observation_conversation USING COVERING INDEX idx_conversations_source (source_id=?)",
						"FullObservationWhere must not scan every conversation in the source:\n%s", plan)
					assertions.NotContains(plan, "SCAN value_contact",
						"person contact support must start from person_participants:\n%s", plan)
					if qc.bulkExport {
						assertions.Contains(plan, "MATERIALIZE chat_participants", "bulk export must precompute chat_participants once:\n%s", plan)
						assertions.Contains(plan, "SEARCH cp USING AUTOMATIC COVERING INDEX (participant_id=?) LEFT-JOIN",
							"bulk export must probe chat_participants via automatic index:\n%s", plan)
					} else {
						assertions.Contains(plan, "SEARCH policy_observation USING INDEX idx_participant_observations_participant (participant_id=?)",
							"per-row provenance must look up observations by participant_id:\n%s", plan)
						assertions.NotContains(plan, "SEARCH policy_observation USING INDEX idx_participant_observations_source (source_id=?)",
							"per-row provenance must not scan observations by source_id:\n%s", plan)
					}
				})
			}
		})
	}
}

type queryContexter interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func explainSQLitePlan(t *testing.T, q queryContexter, query string) string {
	t.Helper()
	rows, err := q.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	return strings.Join(details, "\n")
}

// BenchmarkParticipantCacheExports measures the SQLite participant and
// participant-identifier export queries on synthetic mixed and chat-heavy
// archives.
func BenchmarkParticipantCacheExports(b *testing.B) {
	runFixture := func(b *testing.B, name string, seedSQL string) {
		b.Helper()
		b.Run(name, func(b *testing.B) {
			ctx := b.Context()
			st, err := store.OpenForTest(ctx, filepath.Join(b.TempDir(), "bench.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, st.Close()) })
			require.NoError(b, st.InitSchema())
			_, err = st.DB().ExecContext(ctx, seedSQL)
			require.NoError(b, err)

			identQuery := `SELECT pi.participant_id, pi.identifier_type, pi.identifier_value, pi.display_value, pi.is_primary
				FROM participant_identifiers pi WHERE ` + store.FullParticipantIdentifierWhereSQLite("pi")
			partQuery := fmt.Sprintf(`SELECT p.id,
				CASE WHEN %s THEN p.email_address END,
				CASE WHEN %s THEN p.domain END,
				CASE WHEN %s THEN p.display_name END,
				CASE WHEN %s THEN p.phone_number END
				FROM participants p`,
				store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
				store.FullParticipantValueWhere("p.id", "'email'", "p.email_address"),
				store.FullParticipantNameWhere("p.id", "p.display_name"),
				store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number"),
			)

			for _, bc := range []struct {
				name  string
				query string
			}{
				{name: "participant_identifiers_predicate", query: identQuery},
				{name: "participant_identifiers_export", query: store.ParticipantIdentifierExportQuerySQLite(false)},
				{name: "participants_predicate", query: partQuery},
				{name: "participants_export", query: store.ParticipantExportQuerySQLite(false)},
			} {
				b.Run(bc.name, func(b *testing.B) {
					runOnce := func() int {
						rows, err := st.DB().QueryContext(b.Context(), bc.query)
						require.NoError(b, err)
						defer func() { require.NoError(b, rows.Close()) }()
						var count int
						for rows.Next() {
							count++
						}
						require.NoError(b, rows.Err())
						return count
					}
					for b.Loop() {
						require.Positive(b, runOnce())
					}
				})
			}
		})
	}

	// 1. WhatsApp-heavy mixed archive (models issue #2953):
	//    60k WhatsApp (first 55k from core contacts 101..700, last 5k include
	//    dual WhatsApp+Slack contacts 1..80; contacts 81..100 have a WhatsApp
	//    identifier in a cold Slack overlap with no WhatsApp messages)
	//    + 35k Gmail + 5k Slack (cold rooms).
	runFixture(b, "whatsapp_heavy_mixed", `
		INSERT INTO sources(id, source_type, identifier) VALUES
			(1, 'whatsapp', 'wa-owner'),
			(2, 'gmail', 'owner@example.test'),
			(3, 'slack', 'T01:UOWNER');
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO participants(id, email_address, phone_number, display_name, domain)
		SELECT n,
			CASE WHEN n <= 100 OR n > 700 THEN 'user' || n || '@example.test' END,
			CASE WHEN n <= 700 THEN '+1555000' || printf('%04d', n) END,
			'User ' || n,
			CASE WHEN n <= 100 OR n > 700 THEN 'example.test' END
		FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value, is_primary)
		SELECT n, 'whatsapp', '+1555000' || printf('%04d', n), '+1555000' || printf('%04d', n), 1 FROM seq WHERE n <= 700
		UNION ALL
		SELECT n, 'phone', '+1555000' || printf('%04d', n), '+1555000' || printf('%04d', n), 0 FROM seq WHERE n <= 100
		UNION ALL
		SELECT n, 'email', 'user' || n || '@example.test', 'user' || n || '@example.test', 1 FROM seq WHERE n <= 100 OR n > 700
		UNION ALL
		SELECT n, 'slack', 'U' || printf('%04d', n), 'User ' || n, 0 FROM seq WHERE n <= 100;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100)
		INSERT INTO conversations(id, source_id, source_conversation_id, conversation_type)
		SELECT n,
			CASE WHEN n <= 60 THEN 1 WHEN n <= 90 THEN 2 ELSE 3 END,
			'conv-' || n,
			CASE WHEN n <= 60 THEN 'direct_chat' WHEN n <= 90 THEN 'email_thread' ELSE 'channel' END
		FROM seq;
		INSERT INTO conversation_policy(conversation_id, effective_tier)
		SELECT id, 'cold' FROM conversations WHERE source_id = 3;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100)
		INSERT INTO conversation_participants(conversation_id, participant_id)
		SELECT 91 + (n % 10), n FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
		INSERT INTO messages(id, source_id, source_message_id, conversation_id, sender_id, message_type, sent_at)
		SELECT n,
			CASE WHEN n <= 60000 THEN 1 WHEN n <= 95000 THEN 2 ELSE 3 END,
			'msg-' || n,
			CASE WHEN n <= 60000 THEN ((n - 1) % 60) + 1 WHEN n <= 95000 THEN 61 + ((n - 1) % 30) ELSE 91 + ((n - 1) % 10) END,
			CASE
				WHEN n <= 55000 THEN 101 + ((n - 1) % 600)
				WHEN n <= 60000 THEN ((n - 1) % 80) + 1
				WHEN n <= 95000 THEN 701 + ((n - 1) % 300)
				ELSE ((n - 1) % 100) + 1
			END,
			CASE WHEN n <= 60000 THEN 'whatsapp' WHEN n <= 95000 THEN 'email' ELSE 'slack' END,
			'2025-01-01 00:00:00'
		FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
		INSERT INTO message_recipients(message_id, participant_id, recipient_type, display_name, email_address)
		SELECT n,
			CASE
				WHEN n <= 55000 THEN 101 + (n % 600)
				WHEN n <= 60000 THEN (n % 80) + 1
				WHEN n <= 95000 THEN 701 + (n % 300)
				ELSE (n % 100) + 1
			END,
			'to',
			'User ' || n,
			CASE WHEN n > 60000 AND n <= 95000 THEN 'user' || (701 + (n % 300)) || '@example.test' END
		FROM seq;
		ANALYZE;
	`)

	// 2. Chat-heavy archive (models PR #2886):
	//    80k Slack across 5 Slack sources + 20k Gmail, 1,000 participants.
	runFixture(b, "chat_heavy", `
		INSERT INTO sources(id, source_type, identifier) VALUES
			(1, 'slack', 'T01:UOWNER'),
			(2, 'slack', 'T02:UOWNER'),
			(3, 'slack', 'T03:UOWNER'),
			(4, 'slack', 'T04:UOWNER'),
			(5, 'slack', 'T05:UOWNER'),
			(6, 'gmail', 'owner@example.test');
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO participants(id, email_address, display_name, domain)
		SELECT n, 'user' || n || '@example.test', 'User ' || n, 'example.test' FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 1000)
		INSERT INTO participant_identifiers(participant_id, identifier_type, identifier_value, display_value, is_primary)
		SELECT n, 'email', 'user' || n || '@example.test', 'user' || n || '@example.test', 1 FROM seq
		UNION ALL
		SELECT n, 'slack', 'U' || printf('%04d', n), 'User ' || n, 0 FROM seq WHERE n <= 800;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 60)
		INSERT INTO conversations(id, source_id, source_conversation_id, conversation_type)
		SELECT n,
			CASE WHEN n <= 50 THEN ((n - 1) % 5) + 1 ELSE 6 END,
			'conv-' || n,
			CASE WHEN n <= 50 THEN 'channel' ELSE 'email_thread' END
		FROM seq;
		INSERT INTO conversation_policy(conversation_id, effective_tier)
		SELECT id, CASE WHEN id % 2 = 0 THEN 'full' ELSE 'cold' END FROM conversations WHERE source_id <= 5;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 800)
		INSERT INTO conversation_participants(conversation_id, participant_id)
		SELECT ((n - 1) % 50) + 1, n FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
		INSERT INTO messages(id, source_id, source_message_id, conversation_id, sender_id, message_type, sent_at)
		SELECT n,
			CASE WHEN n <= 80000 THEN ((n - 1) % 5) + 1 ELSE 6 END,
			'msg-' || n,
			CASE WHEN n <= 80000 THEN ((n - 1) % 50) + 1 ELSE 51 + ((n - 1) % 10) END,
			CASE WHEN n <= 80000 THEN ((n - 1) % 800) + 1 ELSE 801 + ((n - 1) % 200) END,
			CASE WHEN n <= 80000 THEN 'slack' ELSE 'email' END,
			'2025-01-01 00:00:00'
		FROM seq;
		WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 100000)
		INSERT INTO message_recipients(message_id, participant_id, recipient_type, display_name, email_address)
		SELECT n,
			CASE WHEN n <= 80000 THEN (n % 800) + 1 ELSE 801 + (n % 200) END,
			'to',
			'User ' || n,
			CASE WHEN n > 80000 THEN 'user' || (801 + (n % 200)) || '@example.test' END
		FROM seq;
		ANALYZE;
	`)
}
