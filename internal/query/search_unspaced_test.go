package query_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestQueryEngine_SearchAndBodyContext_UnspacedScripts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := storetest.New(t)

	jpID := createSearchScopeMessage(t, f, "jp-body", "予定", "予定", "明日の会議は東京駅で行います", 0, 0)
	zhID := createSearchScopeMessage(t, f, "zh-body", "汇报", "汇报", "今年的项目预算报告已经完成", 0, 0)
	thID := createSearchScopeMessage(t, f, "th-body", "นัด", "นัด", "การประชุมที่กรุงเทพวันพรุ่งนี้", 0, 0)
	loID := createSearchScopeMessage(t, f, "lo-body", "ນັດ", "ນັດ", "ການປະຊຸມຢູ່ວຽງຈັນ", 0, 0)
	kmID := createSearchScopeMessage(t, f, "km-body", "ប្រជុំ", "ប្រជុំ", "ការប្រជុំនៅភ្នំពេញ", 0, 0)
	myID := createSearchScopeMessage(t, f, "my-body", "သတင်း", "သတင်း", "မြန်မာဘာသာစကား", 0, 0)
	// Multi-chunk body (>5 KB of Japanese text) verifies chunk offset mapping
	// restores verbatim original text without internal separators or spurious spaces.
	longJPBody := strings.Repeat("今日は晴れです。", 300) + "最終確認は大阪駅でお願いします。"
	longJPID := createSearchScopeMessage(t, f, "jp-long", "長文", "長文", longJPBody, 0, 0)

	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err)

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	bodySearcher, ok := engine.(query.MessageBodySearcher)
	require.True(ok)

	cases := []struct {
		term        string
		wantID      int64
		wantExcerpt string
	}{
		{"東京", jpID, "東京駅"},
		{"预算", zhID, "项目预算报告"},
		{"กรุงเทพ", thID, "ที่กรุงเทพวันพรุ่งนี้"},
		{"ວຽງຈັນ", loID, "ຢູ່ວຽງຈັນ"},
		{"ភ្នំពេញ", kmID, "នៅភ្នំពេញ"},
		{"မြန်မာ", myID, "မြန်မာဘာသာ"},
		{"大阪駅", longJPID, "最終確認は大阪駅でお願いします"},
	}

	for _, tc := range cases {
		t.Run(tc.term, func(t *testing.T) {
			hits, err := engine.Search(ctx, search.Parse(tc.term), 20, 0)
			require.NoError(err)
			require.Len(hits, 1)
			assert.Equal(tc.wantID, hits[0].ID)

			bodyRes, err := bodySearcher.SearchMessageBodies(ctx, search.Parse(tc.term), 20, 0)
			require.NoError(err)
			require.Len(bodyRes.Messages, 1)
			assert.Equal(tc.wantID, bodyRes.Messages[0].ID)
			require.NotEmpty(bodyRes.Messages[0].BodyContextSnippets)
			joined := strings.Join(bodyRes.Messages[0].BodyContextSnippets, " ")
			assert.Contains(joined, tc.wantExcerpt, "snippet must preserve verbatim original text")
			assert.NotContains(joined, sqldialect.SQLiteFTSSeparator, "snippet must never expose internal FTS separator")
		})
	}

	// Reversed or excluded unspaced terms behave accurately through query.Engine too.
	reversed, err := engine.Search(ctx, search.Parse("京東"), 20, 0)
	require.NoError(err)
	assert.Empty(reversed)

	excluded, err := engine.Search(ctx, search.Parse("会議 -東京"), 20, 0)
	require.NoError(err)
	assert.Empty(excluded)
}
