package store_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonSweepWorkerBriefExcludesOwnerAuthoredLastContact(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newBriefWorkerEndToEndFixture(t, "brief-outbound-last-contact")
	st := f.journal.store
	personID := f.journal.alicePersonID
	ownerID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(f.journal.sourceID, "owner@example.test", "manual"))
	for _, participantID := range []int64{ownerID, f.journal.aliceID} {
		require.NoError(st.EnsureConversationParticipant(f.journal.conversationID, participantID, "member"))
	}
	const outboundText = "I am planning a surprise for another friend"
	outboundID := f.journal.insertMessage(t, "brief-outbound-last-contact", "chat", ownerID,
		time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC))
	addSweepBody(t, f.journal, outboundID, outboundText)
	require.NoError(st.ReplaceMessageRecipients(outboundID, "to", []int64{f.journal.aliceID}, []string{"Alice"}))

	// Let the production activity projection select the latest outbound
	// message, then prove hydration makes it available without authorship.
	projector, err := activity.NewProjector(st, activity.Options{})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	lastContact, present, err := st.PersonSweepLastContact(t.Context(), personID)
	require.NoError(err)
	require.True(present)
	require.Equal(outboundID, lastContact.MessageID)
	hydrated, err := st.HydratePersonSweepMessages(t.Context(), personID, []int64{outboundID}, 0)
	require.NoError(err)
	require.Len(hydrated, 1)
	require.Nil(hydrated[0].SubjectPersonID)
	require.Contains(hydrated[0].Excerpt, outboundText)

	result, err := f.worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	require.NoError(err)
	require.Len(f.runner.briefPackets, 1)
	packet, err := json.Marshal(f.runner.briefPackets[0])
	require.NoError(err)
	assert.NotContains(string(packet), outboundText,
		"the provider must not receive owner-authored last-contact text")
	assert.Contains(string(packet), "I start the new role in September",
		"the provider still receives the person's authenticated messages")
	require.Len(result.People, 1)
	assert.Equal(1, result.People[0].BriefVersion)
	assert.Empty(result.People[0].BriefFailureClass)
}

const briefDMARCPass = "mx.example.test; dmarc=pass header.from=example.test"

func briefMailbox(t *testing.T, st *store.Store, name string) *storetest.Fixture {
	t.Helper()
	source, err := st.GetOrCreateSource("gmail", name)
	require.NoError(t, err)
	return &storetest.Fixture{T: t, Store: st, Source: source}
}

func persistBriefEmail(mail *storetest.Fixture, from, body, results string, at time.Time) int64 {
	mail.T.Helper()
	message := email.NewMessage().From(from).To(storetest.OwnerAddress).Body(body).CRLF()
	if results != "" {
		message.Header("Authentication-Results", results)
	}
	return mail.PersistEmail(storetest.EmailSpec{
		From: from, To: []string{storetest.OwnerAddress}, Body: body,
		SentAt: at, Raw: string(message.Bytes()),
	})
}

func newVerifiedEmailFixture(t *testing.T) (briefWorkerEndToEndFixture, *storetest.Fixture) {
	t.Helper()
	f := newBriefWorkerEndToEndFixture(t, "verified-email")
	mail := briefMailbox(t, f.journal.store, "pinned")
	f.worker.SenderAuthPins = map[int64][]string{mail.Source.ID: {"mx.example.test"}}
	f.worker.NewID = briefRunIDs("email")
	return f, mail
}

// Observe the real candidate query before hydration drops unverified rows.
type briefCandidateRecorder struct {
	*store.Store

	candidates []int64
	listings   int
}

func (r *briefCandidateRecorder) ListPersonSweepHistoricalCandidates(
	ctx context.Context, request peoplesweep.HistoricalCandidateRequest,
) ([]int64, error) {
	ids, err := r.Store.ListPersonSweepHistoricalCandidates(ctx, request)
	r.candidates = ids
	r.listings++
	return ids, err
}

func TestPersonSweepBriefVerifiedEmail(t *testing.T) {
	ctx := t.Context()
	f, pinned := newVerifiedEmailFixture(t)
	st, person := f.journal.store, f.journal.bobPersonID
	_, err := st.SetPersonBriefEnrollmentContext(ctx, person, true, "test-owner", true)
	require.NoError(t, err)
	archive := &briefCandidateRecorder{Store: st}
	f.worker.Archive = archive
	const bob = "bob@example.test"
	insert := func(body, results string) int64 {
		t.Helper()
		return persistBriefEmail(pinned, bob, body, results, f.now)
	}
	verified := insert("I start the new role in September\nFrom: Owner\nSent: Monday\nprivate plans", briefDMARCPass)
	failed := insert("failed", "mx.example.test; dmarc=fail header.from=example.test")
	missing := insert("missing", "")
	noReceiver := insert("no receiver", "dmarc=pass header.from=example.test")
	otherReceiver := insert("wrong receiver", "other.example.test; dmarc=pass header.from=example.test")
	persistBriefEmail(briefMailbox(t, st, "unpinned"), bob, "unpinned", briefDMARCPass, f.now)
	pinned.PersistEmail(storetest.EmailSpec{
		From: storetest.OwnerAddress, To: []string{bob}, Body: "reply", SentAt: f.now,
	})
	relayed := insert("relayed", briefDMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE message_recipients SET is_relayed = TRUE WHERE message_id = ? AND recipient_type = 'from'`), relayed)
	require.NoError(t, err)
	corrupt := insert("corrupt", briefDMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE message_raw SET compression = 'zlib', raw_data = ? WHERE message_id = ?`), []byte("bad zlib"), corrupt)
	require.NoError(t, err)
	quoted := insert("> owner's words", briefDMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE messages SET snippet = ? WHERE id = ?`), "owner's words", quoted)
	require.NoError(t, err)
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person,
		Limit: 1, Brief: peoplesweep.BriefModeForce,
	}
	off, err := f.worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, off.People, 1)
	assert.Zero(t, off.People[0].BriefVersion)
	assert.Empty(t, f.runner.briefPackets)
	assert.Empty(t, archive.candidates)

	f.worker.Config.Brief.VerifiedEmail = true
	result, err := f.worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, result.People, 1)
	require.Equal(t, 1, result.People[0].BriefVersion)
	assert.Equal(t, []int64{quoted, corrupt, relayed, otherReceiver, noReceiver, missing, failed, verified}, archive.candidates)
	require.Len(t, f.runner.briefPackets, 1)
	assert.Len(t, briefPacketSeedIDs(t, f.runner.briefPackets[0]), 1)
	packet, err := json.Marshal(f.runner.briefPackets[0])
	require.NoError(t, err)
	assert.Contains(t, string(packet), "I start the new role")
	assert.NotContains(t, string(packet), "private plans")
	assert.NotContains(t, string(packet), "owner's words")
	assert.Zero(t, f.runner.extractionRequests, "verified mail cannot seed profile extraction")
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, current.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.True(t, pointers[0].Supported)
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(pointers[0].SourceRef)
	require.NoError(t, err)
	assert.Equal(t, verified, ref.MessageID)
	profileItems, err := st.SearchPersonSweepMessages(ctx, peoplesweep.ContextRequest{
		PersonID: person, CandidateMessageIDs: []int64{verified},
	})
	require.NoError(t, err)
	require.Len(t, profileItems, 1)
	assert.Nil(t, profileItems[0].SubjectPersonID)

	// No new mail, no retained events, and no extraction gap. The receiver
	// pin alone determines whether this ordinary citation still has support.
	profile, err := f.worker.Config.Profile()
	require.NoError(t, err)
	sweepCursorsToHighWater(t, st, person, profile, f.now)
	request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
	_, err = f.worker.Run(ctx, request)
	require.NoError(t, err)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	archive.listings = 0
	delete(f.worker.SenderAuthPins, pinned.Source.ID)
	_, err = f.worker.Run(ctx, request)
	require.NoError(t, err)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	require.ErrorIs(t, err, store.ErrPersonBriefNotFound)
	assert.Equal(t, 1, archive.listings, "only the claimed replacement needs a window")
	history, err := st.GetPersonBriefContext(ctx, person, current.Version)
	require.NoError(t, err)
	assert.Equal(t, store.PersonBriefStatusSuperseded, history.Status)
	pointers, err = st.ListPersonBriefEvidenceContext(ctx, history.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.False(t, pointers[0].Supported)
	assert.Equal(t, 1, f.runner.briefRequests)

	// Trust restored, but the archived header changes while the next brief
	// is being generated. Apply must reject even a non-event citation.
	f.worker.SenderAuthPins[pinned.Source.ID] = []string{"mx.example.test"}
	f.runner.afterBrief = func() {
		raw := email.NewMessage().From("bob@example.test").CRLF().Bytes()
		require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, verified, raw, "mime"))
	}
	request.Kind, request.Brief = peoplesweep.RunManual, peoplesweep.BriefModeForce
	changed, err := f.worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, changed.People, 1)
	assert.NotEmpty(t, changed.People[0].BriefFailureClass)
	assert.Equal(t, 2, f.runner.briefRequests)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	assert.ErrorIs(t, err, store.ErrPersonBriefNotFound)
}

func TestPersonSweepBriefVerifiedEmailMIME(t *testing.T) {
	const from = "alice@example.test"
	const headers = "From: " + from + "\r\nAuthentication-Results: " + briefDMARCPass + "\r\n"
	checkExcluded := func(t *testing.T, raw, body, marker string, validHeaders bool) {
		t.Helper()
		f, mail := newVerifiedEmailFixture(t)
		f.worker.Config.Brief.VerifiedEmail = true
		id := mail.PersistEmail(storetest.EmailSpec{
			From: from, To: []string{storetest.OwnerAddress}, Body: body, Raw: raw, SentAt: f.now,
		})
		block, err := f.journal.store.MessageHeaderBlockContext(t.Context(), id)
		require.NoError(t, err)
		pins := f.worker.SenderAuthPins[mail.Source.ID]
		require.True(t, senderauth.Evaluate(block, pins, from).Verified)
		require.Equal(t, validHeaders, senderauth.VerifiedMailbox(block, pins, from))

		runStoreEvent(t, f, peoplesweep.BriefModeForce)
		require.Len(t, f.runner.briefPackets, 1)
		packet, err := json.Marshal(f.runner.briefPackets[0])
		require.NoError(t, err)
		assert.NotContains(t, string(packet), marker)
	}
	t.Run("malformed headers", func(t *testing.T) {
		const body = "Ordinary message text"
		checkExcluded(t, headers+"Broken header\r\n\r\n"+body, body, body, false)
	})
	t.Run("recovered body", func(t *testing.T) {
		const raw = headers + "Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
			"--outer\r\nContent-Type: multipart mixed; boundary=inner\r\n\r\nbody\r\n--outer--\r\n"
		parsed, err := mime.ParseWithRecovery([]byte(raw), "")
		require.Error(t, err)
		require.True(t, parsed.Incomplete)
		require.Contains(t, parsed.BodyText, "MIME parsing failed")
		checkExcluded(t, raw, parsed.BodyText, "MIME parsing failed", true)
	})
}

func TestPersonSweepBriefVerifiedEmailRevalidation(t *testing.T) {
	for _, change := range []string{"unpin", "disable", "delete", "edit", "date"} {
		t.Run(change, func(t *testing.T) {
			ctx := t.Context()
			f, mail := newVerifiedEmailFixture(t)
			st, person := f.journal.store, f.journal.alicePersonID
			f.worker.Config.Brief.VerifiedEmail = true
			message := persistBriefEmail(mail, "alice@example.test", "Monday", briefDMARCPass, f.now)
			// Cite the email and both chats so history can report each independently.
			f.runner.candidate = func(packet map[string]any) json.RawMessage {
				var output peoplesweep.BriefOutput
				require.NoError(t, json.Unmarshal(briefCandidateForPacket(t, packet), &output))
				ids := briefPacketSeedIDs(t, packet)
				output.Highlights[0].EvidenceIDs = ids
				raw, err := json.Marshal(output)
				require.NoError(t, err)
				return raw
			}
			request := peoplesweep.RunRequest{
				Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
				PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce,
			}
			_, err := f.worker.Run(ctx, request)
			require.NoError(t, err)
			first, err := st.GetPersonBriefContext(ctx, person, 0)
			require.NoError(t, err)
			pointers, err := st.ListPersonBriefEvidenceContext(ctx, first.ID)
			require.NoError(t, err)
			require.Len(t, pointers, 3)
			emailIndex := -1
			for i, pointer := range pointers {
				ref, err := peoplesweep.DecodePersonSweepEvidenceRef(pointer.SourceRef)
				require.NoError(t, err)
				if ref.MessageID == message {
					emailIndex = i
				}
			}
			require.GreaterOrEqual(t, emailIndex, 0)
			switch change {
			case "unpin":
				delete(f.worker.SenderAuthPins, mail.Source.ID)
			case "disable":
				f.worker.Config.Brief.VerifiedEmail = false
			case "delete":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`), message)
			case "edit":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE message_bodies SET body_text = 'Friday' WHERE message_id = ?`), message)
				request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
			case "date":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE messages SET sent_at = ? WHERE id = ?`), f.now.Add(-time.Hour), message)
				request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
			}
			require.NoError(t, err)
			result, err := f.worker.Run(ctx, request)
			require.NoError(t, err)
			require.Len(t, result.People, 1)

			require.Equal(t, 2, result.People[0].BriefVersion)
			require.Len(t, f.runner.briefPackets, 2)
			packet, err := json.Marshal(f.runner.briefPackets[1])
			require.NoError(t, err)
			assert.Contains(t, string(packet), "I start the new role in September")
			if change == "edit" {
				assert.Contains(t, string(packet), "Friday")
			}
			if change == "date" {
				current, err := st.GetPersonBriefContext(ctx, person, 0)
				require.NoError(t, err)
				updated, err := st.ListPersonBriefEvidenceContext(ctx, current.ID)
				require.NoError(t, err)
				require.Len(t, updated, 3)
				assert.True(t, updated[emailIndex].Supported)
				assert.True(t, f.now.Add(-time.Hour).Equal(updated[emailIndex].EventTime))
			} else {
				assert.NotContains(t, string(packet), "Monday")
			}
			pointers, err = st.ListPersonBriefEvidenceContext(ctx, first.ID)
			require.NoError(t, err)
			require.Len(t, pointers, 3)
			for i, pointer := range pointers {
				assert.Equal(t, i != emailIndex, pointer.Supported)
			}

			switch change {
			case "delete":
				// Reimport alone must restore the original pointer, even when
				// this run generates no new brief.
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE messages SET deleted_from_source_at = NULL WHERE id = ?`), message)
				require.NoError(t, err)
				request.Brief = peoplesweep.BriefModeSkip
			case "unpin":
				f.worker.SenderAuthPins[mail.Source.ID] = []string{"mx.example.test"}
			default:
				return
			}
			_, err = f.worker.Run(ctx, request)
			require.NoError(t, err)
			pointers, err = st.ListPersonBriefEvidenceContext(ctx, first.ID)
			require.NoError(t, err)
			require.Len(t, pointers, 3)
			assert.True(t, pointers[emailIndex].Supported)
		})
	}
}

func TestPersonSweepBriefVerifiedEmailLegacyNullType(t *testing.T) {
	ctx := t.Context()
	st, sourceID, _ := newLegacyNullableMessageTypeStore(t)
	source, err := st.GetSourceByIDContext(ctx, sourceID)
	require.NoError(t, err)
	mail := &storetest.Fixture{T: t, Store: st, Source: source}
	const from = "alice@example.test"
	participant := mail.EnsureParticipant(from, "Alice", "example.test")
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	message := persistBriefEmail(mail, from, "Legacy email", briefDMARCPass, time.Now().UTC())
	chat, err := st.GetOrCreateSource("slack", "legacy-chat")
	require.NoError(t, err)
	chatID := persistBriefEmail(&storetest.Fixture{T: t, Store: st, Source: chat}, from,
		"Legacy chat", "", time.Now().UTC().Add(time.Hour))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET message_type = NULL WHERE id = ?`), chatID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET message_type = NULL WHERE id = ?`), message)
	require.NoError(t, err)
	profileItems, err := st.SearchPersonSweepMessages(ctx, peoplesweep.ContextRequest{
		PersonID: person.ID, CandidateMessageIDs: []int64{message},
		SourceClasses: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
	})
	require.NoError(t, err)
	assert.Empty(t, profileItems)
	catalog, err := st.BuildPersonFactCatalogContext(ctx, true)
	require.NoError(t, err)
	window, err := peoplesweep.BuildBriefWindow(ctx, st, peoplesweep.BriefWindowRequest{
		PersonID: person.ID, Catalog: catalog, MaxItems: 1, MaxBytes: 65536,
		Profile:   peoplesweep.ProviderProfile{AllowSensitive: true, AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText}},
		EmailPins: map[int64][]string{sourceID: {"mx.example.test"}, chat.ID: {"mx.example.test"}},
	})
	require.NoError(t, err)
	require.Len(t, window.Items, 1)
	assert.Equal(t, message, window.Items[0].Ref.MessageID)
}

// Limit the packet to one item so the scripted runner cites the newest email.
func singleEmailBriefFixture(t *testing.T) (briefWorkerEndToEndFixture, *storetest.Fixture) {
	t.Helper()
	f, mail := newVerifiedEmailFixture(t)
	f.worker.Config.Brief.VerifiedEmail = true
	f.worker.Config.Brief.MaxItems, f.worker.Config.Brief.OverlapItems = 1, 1
	return f, mail
}

func TestPersonSweepBriefVerifiedEmailUnknownVersion(t *testing.T) {
	ctx := t.Context()
	f, mail := singleEmailBriefFixture(t)
	st, person := f.journal.store, f.journal.alicePersonID
	persistBriefEmail(mail, "alice@example.test", "Monday", briefDMARCPass, f.now)
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	first, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	evidence, err := st.ListPersonFactEvidenceContext(ctx, person, personfacts.EvidenceFilter{
		EvidenceID: pointers[0].EvidenceID, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, evidence, 1)
	input := evidence[0].Input
	input.SourceVersion = "verified-email/v9:" + input.ContentSHA256
	key, err := personfacts.EvidenceKey(input)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE person_fact_evidence SET source_version = ?, evidence_key = ? WHERE id = ?`),
		input.SourceVersion, key, pointers[0].EvidenceID)
	require.NoError(t, err)
	result := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	require.Len(t, result.People, 1)
	assert.Equal(t, peoplesweep.FailureInternal, result.People[0].BriefFailureClass)
	assert.Equal(t, 1, f.runner.briefRequests)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	assert.Equal(t, first.ID, current.ID)
	pointers, err = st.ListPersonBriefEvidenceContext(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.True(t, pointers[0].Supported)
}

func TestPersonSweepBriefVerifiedEmailHistory(t *testing.T) {
	ctx := t.Context()
	f, first := singleEmailBriefFixture(t)
	st, person := f.journal.store, f.journal.alicePersonID
	id := persistBriefEmail(first, "alice@example.test", " Monday \n> private", briefDMARCPass, f.now)
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET subject = ? WHERE id = ?"), " Planning ", id)
	require.NoError(t, err)
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	original, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, original.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	evidence, err := st.ListPersonFactEvidenceContext(ctx, person, personfacts.EvidenceFilter{
		EvidenceID: pointers[0].EvidenceID, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, evidence, 1)
	input := evidence[0].Input
	assert.Equal(t, "Planning\n\nMonday", input.Excerpt)
	assert.Equal(t, "verified-email/v1:5d991c47b55985a8410d4af6335fba7dcf0b83bbd0e3eae67a5246f07dc4fef7", input.SourceVersion)
	ref := fmt.Sprintf(`{"source_lane":"conversation_text","source_id":%d,"message_id":%d,"attachment_id":0,"source_message_id":"email-1","occurrence_key":"","chunk_key":"","span_start":0,"span_end":16}`, first.Source.ID, id)
	assert.Equal(t, "person-sweep/v1:"+base64.RawURLEncoding.EncodeToString([]byte(ref)), input.SourceRef)

	second := briefMailbox(t, st, "second")
	f.worker.SenderAuthPins[second.Source.ID] = []string{"mx.example.test"}
	persistBriefEmail(second, "alice@example.test", "Tuesday", briefDMARCPass, f.now.Add(time.Minute))
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	require.Equal(t, 2, current.Version)
	delete(f.worker.SenderAuthPins, first.Source.ID)
	runStoreEvent(t, f, peoplesweep.BriefModeAuto)
	versions := briefEmailVersions(t, f)
	require.Len(t, versions, 2)
	for _, brief := range versions {
		require.Len(t, brief.Evidence, 1)
		assert.Equal(t, brief.Version == current.Version, brief.Evidence[0].Supported, "version %d", brief.Version)
	}
	stillCurrent, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	assert.Equal(t, current.ID, stillCurrent.ID)
	assert.Equal(t, 2, f.runner.briefRequests, "historical withdrawal alone needs no inference")
}

func TestPersonSweepBriefVerifiedEmailRetirement(t *testing.T) {
	for _, reason := range []string{"budget", "provider", "profile", "profile and unpin"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			f, mail := singleEmailBriefFixture(t)
			st, person := f.journal.store, f.journal.alicePersonID
			persistBriefEmail(mail, "alice@example.test", "Monday", briefDMARCPass, f.now)
			runStoreEvent(t, f, peoplesweep.BriefModeForce)
			first, err := st.GetPersonBriefContext(ctx, person, 0)
			require.NoError(t, err)
			wantCalls := 1
			var failure peoplesweep.FailureClass
			switch reason {
			case "budget":
				f.worker.Config.Budgets.MaxRequestsPerPerson = 1
				failure = peoplesweep.FailureBudget
			case "provider":
				f.runner.briefErr = &peoplesweep.ProviderError{StatusCode: 503}
				failure = peoplesweep.FailureProviderHTTP
				wantCalls++
			case "profile", "profile and unpin":
				provider := f.worker.Config.Providers["default"]
				provider.AllowSensitive = false
				f.worker.Config.Providers["default"] = provider
			}
			if reason != "profile" {
				delete(f.worker.SenderAuthPins, mail.Source.ID)
			}
			profile, err := f.worker.Config.Profile()
			require.NoError(t, err)
			_, err = st.EnsurePersonInferenceProfile(ctx, profile)
			require.NoError(t, err)
			_, _, err = st.GrantPersonInferenceConsent(ctx, profile.Fingerprint, "test-owner")
			require.NoError(t, err)
			sweepCursorsToHighWater(t, st, person, profile, f.now)
			result := runStoreEvent(t, f, peoplesweep.BriefModeAuto)
			require.Len(t, result.People, 1)
			assert.Equal(t, failure, result.People[0].BriefFailureClass)
			assert.Equal(t, wantCalls, f.runner.briefRequests)
			_, err = st.GetPersonBriefContext(ctx, person, 0)
			require.ErrorIs(t, err, store.ErrPersonBriefNotFound)
			history, err := st.GetPersonBriefContext(ctx, person, first.Version)
			require.NoError(t, err)
			assert.Equal(t, store.PersonBriefStatusSuperseded, history.Status)
			pointers, err := st.ListPersonBriefEvidenceContext(ctx, first.ID)
			require.NoError(t, err)
			require.Len(t, pointers, 1)
			assert.Equal(t, reason == "profile", pointers[0].Supported)
		})
	}
}

func briefEmailVersions(t *testing.T, f briefWorkerEndToEndFixture) []api.PersonBrief {
	t.Helper()
	cfg := &config.Config{}
	cfg.People.Sweep = f.worker.Config
	for id, pins := range f.worker.SenderAuthPins {
		cfg.SenderAuth.Sources = append(cfg.SenderAuth.Sources, config.SenderAuthSource{
			SourceID: id, TrustedAuthservIDs: pins,
		})
	}
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: f.journal.store, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	path := fmt.Sprintf("/api/v1/people/%d/brief/versions", f.journal.alicePersonID)
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var history api.PersonBriefVersionsResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &history))
	return history.Versions
}

func TestPersonSweepBriefVerifiedEmailWeeklyHistory(t *testing.T) {
	f, first := singleEmailBriefFixture(t)
	second := briefMailbox(t, f.journal.store, "second")
	f.worker.SenderAuthPins[second.Source.ID] = []string{"mx.example.test"}
	now := f.now
	f.worker.Clock = func() time.Time { return now }
	for i := range 9 {
		mail := first
		if i >= 7 {
			mail = second
		}
		persistBriefEmail(mail, "alice@example.test", fmt.Sprintf("Update %d", i), briefDMARCPass, now)
		runStoreEvent(t, f, peoplesweep.BriefModeForce)
		now = now.AddDate(0, 0, 7)
	}
	delete(f.worker.SenderAuthPins, first.Source.ID)
	for range 2 {
		runStoreEvent(t, f, peoplesweep.BriefModeAuto)
		now = now.AddDate(0, 0, 7)
	}
	versions := briefEmailVersions(t, f)
	require.Len(t, versions, 9)
	for _, version := range versions {
		require.Len(t, version.Evidence, 1)
		assert.Equal(t, version.Version > 7, version.Evidence[0].Supported, "version %d", version.Version)
	}
	f.worker.SenderAuthPins[first.Source.ID] = []string{"replacement.example.test"}
	assert.False(t, briefEmailVersions(t, f)[8].Evidence[0].Supported)
	f.worker.SenderAuthPins[first.Source.ID] = []string{"MX.EXAMPLE.TEST"}
	assert.True(t, briefEmailVersions(t, f)[8].Evidence[0].Supported)
	f.worker.Config.Brief.VerifiedEmail = false
	assert.False(t, briefEmailVersions(t, f)[8].Evidence[0].Supported)
	assert.Equal(t, 9, f.runner.briefRequests)
}

func TestPersonSweepBriefVerifiedEmailParticipantMerge(t *testing.T) {
	ctx := t.Context()
	f, mail := singleEmailBriefFixture(t)
	st, person := f.journal.store, f.journal.alicePersonID
	// The surviving address needs its own observed envelope to be displayed.
	persistBriefEmail(mail, "other@example.test", "Earlier", "", f.now.Add(-time.Hour))
	message := persistBriefEmail(mail, "alice@example.test", "Monday", briefDMARCPass, f.now)
	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	first, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	other := mail.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(t, st.MergeParticipantsContext(ctx, f.journal.aliceID, other))
	displayed, err := st.GetMessageContext(ctx, message)
	require.NoError(t, err)
	require.Equal(t, "other@example.test", displayed.FromEmail)
	block, err := st.MessageHeaderBlockContext(ctx, message)
	require.NoError(t, err)
	require.True(t, senderauth.Evaluate(block, f.worker.SenderAuthPins[mail.Source.ID], displayed.FromEmail).Verified)

	runStoreEvent(t, f, peoplesweep.BriefModeForce)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.False(t, pointers[0].Supported)
	require.Len(t, f.runner.briefPackets, 2)
	packet, err := json.Marshal(f.runner.briefPackets[1])
	require.NoError(t, err)
	assert.NotContains(t, string(packet), "Monday")
}

func TestPersonSweepBriefVerifiedEmailSenderChangeAtApply(t *testing.T) {
	f, mail := singleEmailBriefFixture(t)
	message := persistBriefEmail(mail, "alice@example.test", "Monday", briefDMARCPass, f.now)
	f.runner.afterBrief = func() {
		raw := email.NewMessage().From("bob@example.test").Header("Authentication-Results", briefDMARCPass).CRLF().Bytes()
		require.NoError(t, f.journal.store.UpsertMessageRawWithFormatContext(t.Context(), message, raw, "mime"))
	}
	result := runStoreEvent(t, f, peoplesweep.BriefModeForce)
	require.Len(t, result.People, 1)
	assert.NotEmpty(t, result.People[0].BriefFailureClass)
	assert.Zero(t, result.People[0].BriefVersion)
}
