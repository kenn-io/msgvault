package store_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
	"go.kenn.io/msgvault/internal/verification"
)

func TestVoiceTranscriptReplacementWithReusedAttachmentID(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	st := f.Store
	first := mediafixture.AddBeeperAudio(t, st, f.Source.ID, f.ConvID, "voice", strings.Repeat("a", 64))
	mapping := first.Mapping("destination", "first", "")
	mediafixture.RetainAudio(t, st, mapping, "first-occurrence")
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), true))
	mappings, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	require.Len(mappings, 1)
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "dinner Thursday"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM attachments WHERE id=?`), first.AttachmentID)
	require.NoError(err)
	second := mediafixture.AddBeeperAudio(t, st, f.Source.ID, f.ConvID, "voice", strings.Repeat("c", 64))
	if !st.IsPostgreSQL() {
		require.Equal(first.AttachmentID, second.AttachmentID)
	}
	replacement := second.Mapping("destination", "second", "")
	require.NoError(docbank.New(st).ReconcileBeeperMediaMapping(t.Context(), replacement))
	operation, err := docbank.New(st).PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(replacement))
	require.NoError(err)
	applied, err := docbank.New(st).FinishBeeperMediaOperation(t.Context(), operation, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "new-source", SourceVersionID: "new-version",
		ContentVersionID: "new-content", DocbankOccurrenceID: "second-occurrence", CoverageState: "unprocessed",
	})
	require.NoError(err)
	require.True(applied)
	mappings, err = st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	require.Len(mappings, 1)
	assert.Equal("new-version", mappings[0].SourceVersionID)
	assert.Equal("new-content", mappings[0].ContentVersionID)
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "breakfast Friday"))
	_, err = st.RebuildFTSContext(t.Context(), nil)
	require.NoError(err)
	for _, term := range []string{"dinner", "breakfast"} {
		ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{term}}, 10)
		require.NoError(err)
		assert.Equal([]int64{first.MessageID}, ids)
	}
}

func TestVoiceTranscriptEligibilitySearchRebuildDisableAndDelete(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	f := mediafixture.NewBeeperMedia(t)
	st := f.Store
	audio := mediafixture.AddBeeperAudio(t, st, f.Source.ID, f.ConvID, "voice", strings.Repeat("a", 64))
	audio.Raw = []byte(strings.Replace(string(audio.Raw), `"attachments":`, `"senderName":"Ann","attachments":`, 1))
	require.NoError(st.UpsertMessageRawWithFormat(audio.MessageID, audio.Raw, "beeper_json"))
	mapping := audio.Mapping("destination", "revision", "processing")
	mapping.TranscriptSHA256 = ""
	mediafixture.RetainAudio(t, st, mapping, "occurrence")
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), true))
	pending, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	assert.Len(pending, 1)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE beeper_media_occurrences SET transcript_sha256=? WHERE attachment_id=?`), strings.Repeat("b", 64), audio.AttachmentID)
	require.NoError(err)
	supplied, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	assert.Empty(supplied)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE beeper_media_occurrences SET transcript_sha256='' WHERE attachment_id=?`), audio.AttachmentID)
	require.NoError(err)
	require.NoError(st.UpsertMessageBodyContext(t.Context(), audio.MessageID, sql.NullString{String: "caption", Valid: true}, sql.NullString{}))
	mappings, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	require.Len(mappings, 1)
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "dinner Thursday"))
	senderIDs, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"Ann"}}, 10)
	require.NoError(err)
	assert.Equal([]int64{audio.MessageID}, senderIDs)
	mappingsAfter, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	assert.Empty(mappingsAfter)
	find := func() []int64 {
		ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"dinner", "Thursday"}}, 10)
		require.NoError(err)
		return ids
	}
	assert.Equal([]int64{audio.MessageID}, find())
	phrase := func() []int64 {
		ids, _, err := st.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"dinner Thursday"}}, 10)
		require.NoError(err)
		return ids
	}
	bodySearcher, ok := query.NewEngine(st.DB(), st.IsPostgreSQL()).(query.MessageBodySearcher)
	require.True(ok)
	bodyHits, err := bodySearcher.SearchMessageBodies(t.Context(), &search.Query{TextTerms: []string{"dinner"}}, 10, 0)
	require.NoError(err)
	assert.Empty(bodyHits.Messages)
	longBody := strings.Repeat("padding ", 69000)
	require.NoError(st.UpsertMessageBodyContext(t.Context(), audio.MessageID, sql.NullString{String: longBody, Valid: true}, sql.NullString{}))
	require.NoError(st.IndexStoredMessageContext(t.Context(), audio.MessageID))
	assert.Equal([]int64{audio.MessageID}, find())
	assert.Equal([]int64{audio.MessageID}, phrase())
	_, err = st.RebuildFTSContext(t.Context(), nil)
	require.NoError(err)
	assert.Equal([]int64{audio.MessageID}, find())
	assert.Equal([]int64{audio.MessageID}, phrase())
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), false))
	assert.Empty(find())
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "dinner Thursday"))
	assert.Empty(find())
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), true))
	mappings, err = st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	require.Len(mappings, 1)
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], ""))
	emptyMappings, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	assert.Empty(emptyMappings)
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "dinner Thursday"))
	assert.Equal([]int64{audio.MessageID}, find())
	// Saved speech belongs to the message and survives attachment removal.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM attachments WHERE id=?`), audio.AttachmentID)
	require.NoError(err)
	require.NoError(st.IndexStoredMessageContext(t.Context(), audio.MessageID))
	assert.Equal([]int64{audio.MessageID}, find())
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM messages WHERE id=?`), audio.MessageID)
	require.NoError(err)
	assert.Empty(find())
}

func TestVoiceTranscriptJoinsVerificationClassification(t *testing.T) {
	require := require.New(t)
	f := mediafixture.NewBeeperMedia(t)
	st := f.Store
	audio := mediafixture.AddBeeperAudio(t, st, f.Source.ID, f.ConvID, "voice", strings.Repeat("a", 64))
	mediafixture.RetainAudio(t, st, audio.Mapping("destination", "revision", ""), "occurrence")
	require.NoError(st.SetVoiceTranscriptSearch(t.Context(), true))
	mappings, err := st.VoiceTranscriptMappings(t.Context(), "destination", 0, 8)
	require.NoError(err)
	require.Len(mappings, 1)
	messages := []store.APIMessage{{ID: audio.MessageID}}
	require.NoError(st.PopulateMessageBodiesContext(t.Context(), messages))
	require.False(verification.Is(verification.Content{Text: messages[0].BodyText}))
	require.NoError(st.SaveVoiceTranscript(t.Context(), mappings[0], "your verification code is 482193"))
	messages = []store.APIMessage{{ID: audio.MessageID}}
	require.NoError(st.PopulateMessageBodiesContext(t.Context(), messages))
	require.True(verification.Is(verification.Content{Text: messages[0].BodyText}))
}
