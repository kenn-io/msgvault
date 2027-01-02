package store_test

import (
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/kataevidence"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestKataDocbankSourceEditBeforeReconciliation(t *testing.T) {
	for _, transcript := range []string{"edited transcript", ""} {
		t.Run(transcript, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := mediafixture.NewBeeperMedia(t)
			audio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "voice1", strings.Repeat("a", 64))
			writeRaw := func(text string) {
				raw := []byte(fmt.Sprintf(`{"id":"voice1","attachments":[{"id":"mxc://audio/voice1","isVoiceNote":true,"transcription":{"transcription":%q}}]}`, text))
				require.NoError(f.Store.UpsertMessageRawWithFormat(audio.MessageID, raw, "beeper_json"))
			}
			writeRaw("original transcript")
			revision := func(ctx context.Context, id int64) (string, error) {
				return mediasubmit.MediaRevision(ctx, f.Store, id)
			}
			original, err := revision(t.Context(), audio.AttachmentID)
			require.NoError(err)
			mapping := audio.Mapping("destination", original, "processing")
			mediafixture.RetainAudio(t, f.Store, mapping, "occurrence")
			_, err = f.Store.DB().ExecContext(t.Context(), "UPDATE beeper_media_deliveries SET supplied_input_id='input'")
			require.NoError(err)
			binding, err := f.Store.KataDocbankBinding(t.Context(), "destination", audio.AttachmentID)
			require.NoError(err)
			writeRaw(transcript)
			reader := kataevidence.NewDocbankReader(f.Store, nil, func(context.Context) (string, error) { return "destination", nil }, revision)
			result, err := reader.LoadKataEvidenceSource(t.Context(), kataevidence.Selector{Kind: "docbank_rendition", MessageID: audio.MessageID, AttachmentID: audio.AttachmentID, MaxChars: new(10)})
			require.ErrorIs(err, kataevidence.ErrChanged)
			assert.Empty(result.Text)
			ref := binding.Reference
			ref.DocbankRendition = &kataevidence.DocbankReference{VaultUID: binding.VaultUID, ContentVersionID: binding.ContentVersionID, ContentSHA256: binding.ContentSHA256, EndRune: 10}
			result, err = reader.ReadKataEvidenceSource(t.Context(), ref)
			require.ErrorIs(err, kataevidence.ErrChanged)
			assert.Empty(result.Text)
		})
	}
}

func TestKataCitationSourceMatchesLegacyDocumentCitation(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	overriding := ""
	if f.Store.IsPostgreSQL() {
		overriding = " OVERRIDING SYSTEM VALUE"
	}
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO messages (id,source_id,conversation_id,source_message_id,message_type)`+overriding+` VALUES (4101,?,?,'historical-document','email')`), f.Source.ID, f.ConvID)
	requirements.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), `INSERT INTO attachments (id,message_id,filename,storage_path)`+overriding+` VALUES (4201,4101,'budget.pdf','')`)
	requirements.NoError(err)
	uid, err := f.Store.ArchiveUIDContext(t.Context())
	requirements.NoError(err)
	// A saved issue cites the file key produced before the document index was retired.
	citation := kataevidence.Reference{Version: 1, Kind: "document_chunk", ArchiveUID: uid, MessageID: 4101, SourceType: f.Source.SourceType, SourceIdentifier: f.Source.Identifier, SourceMessageID: "historical-document", AttachmentID: 4201, OccurrenceKey: "dococc_99373c3722401a27c9e5a6ce6a90774c733c01f1684fcbbb8b759bc989e320f4"}
	other := f.CreateMessage("other-message")
	for _, tc := range []struct {
		name    string
		partKey any
		key     string
	}{
		{"stable", "mime:2", "dococc_fca76aec6b7772dcd390d7dc77234efaf2a0c365aad316719a75350baf8c215e"},
		{"null", nil, "dococc_99373c3722401a27c9e5a6ce6a90774c733c01f1684fcbbb8b759bc989e320f4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET source_part_key=? WHERE id=4201`), tc.partKey)
			require.NoError(err)
			citation := citation
			citation.OccurrenceKey = tc.key
			savedKeys := kataevidence.SourceKeys(citation)
			refs, err := f.Store.KataCitationSource(t.Context(), 4101, 4201)
			require.NoError(err)
			var lookupKeys []string
			for _, ref := range refs {
				keys := kataevidence.SourceKeys(ref)
				lookupKeys = append(lookupKeys, keys[len(keys)-1])
			}
			assert.Contains(lookupKeys, savedKeys[len(savedKeys)-1])
		})
	}
	_, err = f.Store.KataCitationSource(t.Context(), other, 4201)
	requirements.ErrorIs(err, kataevidence.ErrUnavailable)
	_, err = f.Store.ReadKataEvidenceSource(t.Context(), citation)
	requirements.ErrorIs(err, kataevidence.ErrUnavailable)
}

func TestKataEvidenceMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	id := f.CreateMessage("evidence-message")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("INSERT INTO message_bodies (message_id,body_text) VALUES (?,?)"), id, "Please send the revised budget by Friday.")
	require.NoError(err)

	svc := kataevidence.New(f.Store)
	start, end := 7, 30
	selector := kataevidence.Selector{Kind: "message", MessageID: id, StartRune: &start, EndRune: &end}
	prepared, err := svc.Prepare(t.Context(), []kataevidence.Selector{selector})
	require.NoError(err)
	assert.Equal("send the revised budget", prepared[0].Excerpt)
	got, err := svc.ResolveAround(t.Context(), prepared[0].Reference, 0)
	require.NoError(err)
	assert.Equal(kataevidence.Available, got.State)
	assert.Equal(prepared[0].Excerpt, got.Evidence.Excerpt)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE message_bodies SET body_text=? WHERE message_id=?"), "Please send the final budget by Friday.", id)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET subject=? WHERE id=?"), "Budget", id)
	require.NoError(err)
	got, err = svc.ResolveAround(t.Context(), prepared[0].Reference, 0)
	require.NoError(err)
	assert.Equal(kataevidence.Changed, got.State)
	assert.Equal("Budget", got.Evidence.Display.ContainingTitle, "a changed message is still named")
	assert.Empty(got.Evidence.Excerpt)

	// Without a stored body or raw MIME there is nothing to cite.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("DELETE FROM message_bodies WHERE message_id=?"), id)
	require.NoError(err)
	_, err = svc.Prepare(t.Context(), []kataevidence.Selector{selector})
	require.ErrorIs(err, kataevidence.ErrUnavailable)

	// A message kept only as raw MIME quotes the text the reader shows.
	rawOnly := f.CreateMessage("raw-message")
	require.NoError(f.Store.UpsertMessageRaw(rawOnly, []byte("From: a@example.com\r\nSubject: Budget\r\nContent-Type: text/plain\r\n\r\nPlease send the revised budget by Friday.\r\n")))
	selector.MessageID = rawOnly
	prepared, err = svc.Prepare(t.Context(), []kataevidence.Selector{selector})
	require.NoError(err)
	assert.Equal("send the revised budget", prepared[0].Excerpt)
	got, err = svc.ResolveAround(t.Context(), prepared[0].Reference, 0)
	require.NoError(err)
	assert.Equal(kataevidence.Available, got.State)
	assert.Equal(prepared[0].Excerpt, got.Evidence.Excerpt)
}

func TestKataDocbankBindingDeliverySelection(t *testing.T) {
	for _, name := range []string{"retained", "replaced revision", "generated", "unknown supplied input", "pending", "revoked", "different destination", "deleted at source", "content refresh", "reused attachment"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := mediafixture.NewBeeperMedia(t)
			audio := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "voice1", strings.Repeat("a", 64))
			mapping := audio.Mapping("destination", "revision", "processing")
			if name == "generated" {
				mapping.ProcessingProfile = "audio-transcript"
			}
			destination := mapping.DestinationKey
			if name == "pending" || name == "revoked" {
				require.NoError(docbank.New(f.Store).ReconcileBeeperMediaMapping(t.Context(), mapping))
				prepared, err := docbank.New(f.Store).PrepareBeeperMediaOperation(t.Context(), mediafixture.RetainOperation(mapping))
				require.NoError(err)
				if name == "revoked" {
					applied, err := docbank.New(f.Store).FinishBeeperMediaOperation(t.Context(), prepared, mediadelivery.Result{ErrorCode: "revoked", Revoked: true})
					require.NoError(err)
					require.True(applied)
				}
			} else {
				mediafixture.RetainAudio(t, f.Store, mapping, "occurrence")
			}
			uid, err := f.Store.ArchiveUIDContext(t.Context())
			require.NoError(err)
			ref := kataevidence.Reference{Version: kataevidence.Version, Kind: "docbank_rendition", ArchiveUID: uid,
				MessageID: audio.MessageID, AttachmentID: audio.AttachmentID, SourceType: "beeper", SourceIdentifier: "signal",
				SourceMessageID: "voice1", OccurrenceKey: mapping.OccurrenceRef}
			switch name {
			case "replaced revision":
				mapping.Revision = "new-revision"
				mapping.OccurrenceJSON = `{"ref":"msgvault:voice1","revision":"new-revision"}`
				mediafixture.RetainAudio(t, f.Store, mapping, "new-occurrence")
			case "different destination":
				destination = "other-destination"
			case "deleted at source":
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?"), audio.MessageID)
				require.NoError(err)
			case "content refresh":
				changed := mediafixture.AddBeeperAudio(t, f.Store, f.Source.ID, f.ConvID, "voice1", strings.Repeat("b", 64))
				require.Equal(audio.AttachmentID, changed.AttachmentID)
			case "reused attachment":
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE attachments SET content_hash=?, source_attachment_id=?, source_part_key=? WHERE id=?"),
					strings.Repeat("c", 64), "beeper:mxc://audio/other", "beeper:mxc://audio/other", audio.AttachmentID)
				require.NoError(err)
			}
			inputID := ""
			if name != "unknown supplied input" && name != "generated" {
				inputID = "input"
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE beeper_media_deliveries SET supplied_input_id='input' WHERE destination_key=? AND processing_key=?"), mapping.DestinationKey, mapping.ProcessingKey)
				require.NoError(err)
			}
			binding, err := f.Store.KataDocbankBinding(t.Context(), destination, audio.AttachmentID)
			if name != "retained" && name != "replaced revision" && name != "generated" {
				require.ErrorIs(err, kataevidence.ErrUnavailable)
			} else {
				require.NoError(err)
				var secretHex string
				require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key = 'kata_evidence_secret'`).Scan(&secretHex))
				secret, err := hex.DecodeString(secretHex)
				require.NoError(err)
				redactedRef := ref
				redactedRef.SourceIdentifier = kataevidence.RedactSourceIdentifier(secret, "signal")
				redactedRef.SourceMessageID = kataevidence.RedactSourceMessageID(secret, "voice1")
				assert.Equal(kataevidence.DocbankBinding{
					Reference:          redactedRef,
					LegacySourceDigest: kataevidence.LegacySourceDigest("signal", "voice1"),
					Revision:           mapping.Revision, SourceID: "source-aaaa", SourceVersionID: "version", SuppliedInputID: inputID,
					VaultUID: "vault", ContentVersionID: "content", ContentSHA256: audio.Hash, Profile: mapping.ProcessingProfile,
					Display: kataevidence.Display{Filename: "voice.wav"},
				}, binding)
			}
			switch name {
			case "content refresh", "revoked":
				sources, err := f.Store.KataCitationSource(t.Context(), audio.MessageID, audio.AttachmentID)
				require.NoError(err)
				var keys []string
				for _, source := range sources {
					if source.Kind == "docbank_rendition" {
						sourceKeys := kataevidence.SourceKeys(source)
						keys = append(keys, sourceKeys[len(sourceKeys)-1])
					}
				}
				legacyKeys := kataevidence.SourceKeys(ref)
				assert.Contains(keys, legacyKeys[len(legacyKeys)-1])
			case "reused attachment":
				sources, err := f.Store.KataCitationSource(t.Context(), audio.MessageID, audio.AttachmentID)
				require.NoError(err)
				for _, source := range sources {
					assert.NotEqual("docbank_rendition", source.Kind)
				}
			}
		})
	}
}

func TestKataEvidenceRedactsSourceIdentifiers(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sourceType      string
		identifier      string
		sourceMessageID string
		forbidden       []string
	}{
		{
			name:            "whatsapp phone number",
			sourceType:      "whatsapp",
			identifier:      "+447700900123",
			sourceMessageID: "wamid.HBgNNDQ3NzAwOTAwMTIz",
			forbidden:       []string{"+447700900123", "447700900123", "wamid.HBgNNDQ3NzAwOTAwMTIz"},
		},
		{
			name:            "email address",
			sourceType:      "gmail",
			identifier:      "owner.private@example.com",
			sourceMessageID: "gmail-msg-987654",
			forbidden:       []string{"owner.private@example.com", "gmail-msg-987654"},
		},
		{
			name:            "telegram sender account ID",
			sourceType:      "telegram",
			identifier:      "tg-owner-10001",
			sourceMessageID: "tg:chat-55555:from-777888999:msg-42",
			forbidden:       []string{"tg-owner-10001", "777888999", "chat-55555"},
		},
		{
			name:            "messenger chat folder name",
			sourceType:      "messenger",
			identifier:      "fb-owner-export",
			sourceMessageID: "inbox/jordan_lee_987654/message_1.json#4",
			forbidden:       []string{"fb-owner-export", "jordan_lee_987654"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			src, err := f.Store.GetOrCreateSource(tc.sourceType, tc.identifier)
			require.NoError(err)
			convID, err := f.Store.EnsureConversation(t.Context(), src.ID, "thread-1", "Chat")
			require.NoError(err)
			msgID, err := f.Store.UpsertMessage(&store.Message{
				SourceID:        src.ID,
				ConversationID:  convID,
				SourceMessageID: tc.sourceMessageID,
				MessageType:     tc.sourceType,
			})
			require.NoError(err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("INSERT INTO message_bodies (message_id,body_text) VALUES (?,?)"), msgID, "Please send the revised budget by Friday.")
			require.NoError(err)

			svc := kataevidence.New(f.Store)
			selector := kataevidence.Selector{Kind: "message", MessageID: msgID, Quote: "send the revised budget"}
			prepared, err := svc.Prepare(t.Context(), []kataevidence.Selector{selector})
			require.NoError(err)
			ref := prepared[0].Reference
			assert.True(kataevidence.IsRedactedIdentity(ref.SourceIdentifier))
			assert.True(kataevidence.IsRedactedIdentity(ref.SourceMessageID))

			encoded, err := json.Marshal(prepared[0])
			require.NoError(err)
			for _, raw := range tc.forbidden {
				assert.NotContains(string(encoded), raw, "prepared evidence must not leak %q", raw)
			}

			// Re-preparing yields identical redacted identifiers and digests.
			again, err := svc.Prepare(t.Context(), []kataevidence.Selector{selector})
			require.NoError(err)
			assert.Equal(prepared[0].ID, again[0].ID)
			assert.Equal(prepared[0].Passage, again[0].Passage)
			assert.Equal(ref.SourceIdentifier, again[0].Reference.SourceIdentifier)
			assert.Equal(ref.SourceMessageID, again[0].Reference.SourceMessageID)

			// Resolving the redacted reference succeeds, and row reuse with a
			// different source_message_id is rejected.
			resolved, err := svc.ResolveAround(t.Context(), ref, 0)
			require.NoError(err)
			assert.Equal(kataevidence.Available, resolved.State)

			// Pre-redaction plain-text references stay readable and findable.
			legacy := ref
			legacy.SourceIdentifier = tc.identifier
			legacy.SourceMessageID = tc.sourceMessageID
			resolvedLegacy, err := svc.ResolveAround(t.Context(), legacy, 0)
			require.NoError(err)
			assert.Equal(kataevidence.Available, resolvedLegacy.State)

			sources, err := f.Store.KataCitationSource(t.Context(), msgID, 0)
			require.NoError(err)
			var keys []string
			for _, source := range sources {
				keys = append(keys, kataevidence.SourceKeys(source)[0])
			}
			assert.Contains(keys, kataevidence.SourceKeys(ref)[0])
			assert.Contains(keys, kataevidence.SourceKeys(legacy)[0])

			// Mixed redacted/plain references are rejected.
			mixed := ref
			mixed.SourceMessageID = tc.sourceMessageID
			resolvedMixed, err := svc.ResolveAround(t.Context(), mixed, 0)
			require.NoError(err)
			assert.Equal(kataevidence.Unavailable, resolvedMixed.State)

			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET source_message_id=? WHERE id=?"), tc.sourceMessageID+"-reused", msgID)
			require.NoError(err)
			reused, err := svc.ResolveAround(t.Context(), ref, 0)
			require.NoError(err)
			assert.Equal(kataevidence.Unavailable, reused.State)
		})
	}

	// Two archives with the exact same WhatsApp number produce different hashes
	// because each archive generates its own secret in archive_metadata.
	assertions := assert.New(t)
	requirements := require.New(t)
	f1 := storetest.New(t)
	f2 := storetest.New(t)
	preparePhone := func(f *storetest.Fixture) kataevidence.Reference {
		src, err := f.Store.GetOrCreateSource("whatsapp", "+447700900123")
		requirements.NoError(err)
		convID, err := f.Store.EnsureConversation(t.Context(), src.ID, "thread-1", "Chat")
		requirements.NoError(err)
		msgID, err := f.Store.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: convID, SourceMessageID: "msg-1", MessageType: "whatsapp"})
		requirements.NoError(err)
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("INSERT INTO message_bodies (message_id,body_text) VALUES (?,?)"), msgID, "Budget due Friday")
		requirements.NoError(err)
		prepared, err := kataevidence.New(f.Store).Prepare(t.Context(), []kataevidence.Selector{{Kind: "message", MessageID: msgID, Quote: "Budget"}})
		requirements.NoError(err)
		return prepared[0].Reference
	}
	ref1 := preparePhone(f1)
	ref2 := preparePhone(f2)
	assertions.NotEqual(ref1.SourceIdentifier, ref2.SourceIdentifier)
	assertions.NotEqual(ref1.SourceMessageID, ref2.SourceMessageID)

	// A corrupt secret in archive_metadata fails closed instead of falling back to plain text.
	_, err := f1.Store.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value = 'not-hex' WHERE key = 'kata_evidence_secret'`)
	requirements.NoError(err)
	_, err = kataevidence.New(f1.Store).Prepare(t.Context(), []kataevidence.Selector{{Kind: "message", MessageID: ref1.MessageID, Quote: "Budget"}})
	requirements.ErrorIs(err, kataevidence.ErrArchiveUnavailable)
}
