package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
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
	sequence := 0
	f.worker.NewID = func() string { sequence++; return fmt.Sprintf("email-%d", sequence) }
	return f, mail
}

// Observe the real candidate query before hydration drops unverified rows.
type briefCandidateRecorder struct {
	*store.Store
	candidates []int64
}

func (r *briefCandidateRecorder) ListPersonSweepHistoricalCandidates(
	ctx context.Context, request peoplesweep.HistoricalCandidateRequest,
) ([]int64, error) {
	ids, err := r.Store.ListPersonSweepHistoricalCandidates(ctx, request)
	r.candidates = ids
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
	delete(f.worker.SenderAuthPins, pinned.Source.ID)
	_, err = f.worker.Run(ctx, request)
	require.NoError(t, err)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	assert.ErrorIs(t, err, store.ErrPersonBriefNotFound)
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

func TestPersonSweepBriefVerifiedEmailRevalidation(t *testing.T) {
	for _, change := range []string{"unpin", "disable", "delete", "edit", "unknown version"} {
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
			case "unknown version":
				evidence, readErr := st.ListPersonFactEvidenceContext(ctx, person, personfacts.EvidenceFilter{
					EvidenceID: pointers[emailIndex].EvidenceID, Limit: 1,
				})
				require.NoError(t, readErr)
				require.Len(t, evidence, 1)
				input := evidence[0].Input
				input.SourceVersion = "verified-email/v9:" + input.ContentSHA256
				key, keyErr := personfacts.EvidenceKey(input)
				require.NoError(t, keyErr)
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE person_fact_evidence SET source_version = ?, evidence_key = ? WHERE id = ?`),
					input.SourceVersion, key, pointers[emailIndex].EvidenceID)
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
			if change != "unknown version" {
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
		EmailPins: map[int64][]string{sourceID: {"mx.example.test"}},
	})
	require.NoError(t, err)
	require.Len(t, window.Items, 1)
	assert.Equal(t, message, window.Items[0].Ref.MessageID)
}
