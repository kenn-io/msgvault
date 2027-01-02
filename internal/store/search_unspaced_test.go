package store_test

import (
	"database/sql"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSearchUnspacedScripts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := storetest.New(t)

	addMsg := func(sourceMsgID, subject, body string) int64 {
		t.Helper()
		id := f.NewMessage().
			WithSourceMessageID(sourceMsgID).
			WithSubject(subject).
			Create(t, f.Store)
		require.NoError(f.Store.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(f.Store.UpsertFTS(id, subject, body, "", "", ""))
		return id
	}

	jpMeeting := addMsg("jp-meeting", "予定の確認", "明日の会議は東京駅で行います")
	jpRamen := addMsg("jp-ramen", "昼食", "ラーメン屋でコーヒーを飲みました")
	jpSeparated := addMsg("jp-separated", "メモ", "東口から京橋まで歩きました")
	zhBudget := addMsg("zh-budget", "季度汇报", "今年的项目预算报告已经完成")
	koStation := addMsg("ko-station", "약속", "내일서울역에서만나요")
	thBangkok := addMsg("th-bangkok", "นัดหมาย", "การประชุมที่กรุงเทพวันพรุ่งนี้")
	thPrefixLookalike := addMsg("th-prefix", "ทดสอบ", "กรุงเทพุ")
	thOtherTail := addMsg("th-other", "ทดสอบ", "กรุงเทร")
	loVientiane := addMsg("lo-vientiane", "ນັດໝາຍ", "ການປະຊຸມຢູ່ວຽງຈັນ")
	kmPhnomPenh := addMsg("km-phnompenh", "ប្រជុំ", "ការប្រជុំនៅភ្នំពេញ")
	myMyanmar := addMsg("my-myanmar", "သတင်း", "မြန်မာဘာသာစကား")
	mixed := addMsg("mixed-cjk", "2026年東京駅", "東京exampleと2026年東京駅の記録")

	searchIDs := func(raw string) []int64 {
		t.Helper()
		ids, count, err := f.Store.SearchMessageIDsQueryContext(ctx, search.Parse(raw), 50)
		require.NoError(err, raw)
		assert.Equal(int64(len(ids)), count, raw)
		return ids
	}

	// Substring words embedded inside unspaced sentences must match on both SQLite and PostgreSQL.
	assert.ElementsMatch([]int64{jpMeeting, mixed}, searchIDs("東京"))
	assert.ElementsMatch([]int64{jpMeeting, mixed}, searchIDs("東京駅"))
	assert.ElementsMatch([]int64{jpMeeting}, searchIDs("会議"))
	assert.ElementsMatch([]int64{jpMeeting, mixed}, searchIDs("駅"))
	assert.ElementsMatch([]int64{jpRamen}, searchIDs("ラーメン"))
	assert.ElementsMatch([]int64{jpRamen}, searchIDs("コーヒー"))
	assert.ElementsMatch([]int64{zhBudget}, searchIDs("预算"))
	assert.ElementsMatch([]int64{zhBudget}, searchIDs("项目预算"))
	assert.ElementsMatch([]int64{koStation}, searchIDs("서울역"))
	assert.Contains(searchIDs("กรุงเทพ"), thBangkok)
	assert.NotContains(searchIDs("กรุงเทพ"), thOtherTail)
	assert.ElementsMatch([]int64{thBangkok}, searchIDs("ประชุม"))
	if f.Store.IsPostgreSQL() {
		// PostgreSQL preserves combining marks; exact unspaced matching must not
		// prefix-match พ against พุ.
		assert.ElementsMatch([]int64{thBangkok}, searchIDs("กรุงเทพ"))
		assert.ElementsMatch([]int64{thPrefixLookalike}, searchIDs("กรุงเทพุ"))
	}
	assert.ElementsMatch([]int64{loVientiane}, searchIDs("ວຽງຈັນ"))
	assert.ElementsMatch([]int64{kmPhnomPenh}, searchIDs("ភ្នំពេញ"))
	assert.ElementsMatch([]int64{myMyanmar}, searchIDs("မြန်မာ"))
	assert.ElementsMatch([]int64{mixed}, searchIDs("2026年東京"))
	assert.ElementsMatch([]int64{mixed}, searchIDs("東京exam"))

	// Adjacency and character order must be respected.
	assert.Empty(searchIDs("京東"), "reversed characters must not match")
	assert.NotContains(searchIDs("東京"), jpSeparated, "non-adjacent characters must not match")

	// Exclusions work with unspaced terms.
	assert.ElementsMatch([]int64{jpRamen}, searchIDs("ラーメン -東京"))
	assert.ElementsMatch([]int64{jpMeeting}, searchIDs("東京 -2026"))

	// SQLite search metadata snippets strip internal separators cleanly.
	meta, err := f.Store.GetSearchMetadata(ctx, []int64{jpMeeting, thBangkok, kmPhnomPenh}, search.Parse("東京"), true)
	require.NoError(err)
	if !f.Store.IsPostgreSQL() {
		assert.Contains(meta[jpMeeting].MatchSnippet, "東京駅")
		assert.NotContains(meta[jpMeeting].MatchSnippet, sqldialect.SQLiteFTSSeparator)
	}

	// Diagnostics must treat segmented rows as matched rather than mismatched.
	diag, err := f.Store.DiagnoseFTSContext(ctx, store.FTSDiagnosticOptions{Limit: 50})
	require.NoError(err)
	for _, entry := range diag.Entries {
		assert.Equal("matched", entry.State, "message %d issues: %v", entry.MessageID, entry.Issues)
	}

	// Saturated PostgreSQL documents (>16,383 positions) must still match exact unspaced phrases.
	if f.Store.IsPostgreSQL() {
		satID := addMsg("pg-sat-cjk", "ordinary", strings.Repeat("filler ", 17000)+"明日の東京駅会議 กรุงเทพ")
		assert.Contains(searchIDs("東京駅"), satID)
		assert.Contains(searchIDs("กรุงเทพ"), satID)
		assert.NotContains(searchIDs("京東"), satID)
		assert.NotContains(searchIDs("กรุงเทพุ"), satID)
	}
}

func TestSQLiteFTSUnspacedArchiveUpgrade(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite FTS5 upgrade test")
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	f := storetest.New(t)
	addLegacyMsg := func(sourceMsgID, subject, body string) int64 {
		t.Helper()
		id := f.NewMessage().
			WithSourceMessageID(sourceMsgID).
			WithSubject(subject).
			Create(t, f.Store)
		require.NoError(f.Store.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		return id
	}

	jpID := addLegacyMsg("legacy-jp", "予定", "明日の会議は東京駅で行います")
	zhID := addLegacyMsg("legacy-zh", "汇报", "今年的项目预算报告")
	thID := addLegacyMsg("legacy-th", "นัด", "การประชุมที่กรุงเทพ")
	kmID := addLegacyMsg("legacy-km", "ប្រជុំ", "ការប្រជុំនៅភ្នំពេញ")
	enID := addLegacyMsg("legacy-en", "Quarterly report", "Plain English body stays untouched")

	// Simulate a pre-v93 SQLite archive with raw unsegmented messages_fts rows
	// and no fts_indexing_version marker.
	db := f.Store.DB()
	for _, row := range []struct {
		id            int64
		subject, body string
	}{
		{jpID, "予定", "明日の会議は東京駅で行います"},
		{zhID, "汇报", "今年的项目预算报告"},
		{thID, "นัด", "การประชุมที่กรุงเทพ"},
		{kmID, "ប្រជុំ", "ការប្រជុំនៅភ្នំពេញ"},
		{enID, "Quarterly report", "Plain English body stays untouched"},
	} {
		_, err := db.ExecContext(ctx,
			`INSERT OR REPLACE INTO messages_fts(rowid, message_id, subject, body, from_addr, to_addr, cc_addr) VALUES (?, ?, ?, ?, '', '', '')`,
			row.id, row.id, row.subject, row.body)
		require.NoError(err)
	}
	_, err := db.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = 'fts_indexing_version'`)
	require.NoError(err)
	_, err = db.ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(err)

	// Pre-upgrade unsegmented rows cannot find embedded CJK words.
	beforeIDs, _, err := f.Store.SearchMessageIDsQueryContext(ctx, search.Parse("東京"), 10)
	require.NoError(err)
	assert.Empty(beforeIDs)

	finish, err := f.Store.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish)
	require.NoError(finish(ctx))

	for term, wantID := range map[string]int64{
		"東京":        jpID,
		"预算":        zhID,
		"กรุงเทพ":   thID,
		"ភ្នំពេញ":   kmID,
		"Quarterly": enID,
	} {
		ids, _, err := f.Store.SearchMessageIDsQueryContext(ctx, search.Parse(term), 10)
		require.NoError(err, term)
		assert.Equal([]int64{wantID}, ids, term)
	}

	// Steady-state restart after upgrade must require no deferred work.
	var storedVersion sql.NullString
	require.NoError(db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = 'fts_indexing_version'`).Scan(&storedVersion))
	assert.Equal(strconv.Itoa(store.CurrentFTSIndexingVersion), storedVersion.String)

	finishAgain, err := f.Store.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	assert.Nil(finishAgain)
}
