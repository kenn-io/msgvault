package store_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/email"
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

func TestPersonSweepBriefVerifiedEmail(t *testing.T) {
	ctx := t.Context()
	f := newBriefWorkerEndToEndFixture(t, "verified-email")
	st, person := f.journal.store, f.journal.bobPersonID
	_, err := st.SetPersonBriefEnrollmentContext(ctx, person, true, "test-owner", true)
	require.NoError(t, err)
	mailbox := func(name string) personSweepJournalFixture {
		t.Helper()
		mail := f.journal
		source, err := st.GetOrCreateSource("gmail", name)
		require.NoError(t, err)
		mail.sourceID = source.ID
		mail.conversationID, err = st.EnsureConversationWithType(source.ID, name, "", "Synthetic thread")
		require.NoError(t, err)
		return mail
	}
	pinned, unpinned := mailbox("pinned"), mailbox("unpinned")
	const pass = "mx.example.test; dmarc=pass header.from=example.test"
	insert := func(mail personSweepJournalFixture, name, results string, sender int64) int64 {
		t.Helper()
		id := mail.insertMessage(t, name, "email", sender, f.now)
		addSweepBody(t, mail, id, name)
		message := email.NewMessage().From("Bob <bob@example.test>").Body(name).CRLF()
		if results != "" {
			message.Header("Authentication-Results", results)
		}
		require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, id, message.Bytes(), "mime"))
		return id
	}
	verified := insert(pinned, "I start the new role in September", pass, pinned.bobID)
	failed := insert(pinned, "failed", "mx.example.test; dmarc=fail header.from=example.test", pinned.bobID)
	missing := insert(pinned, "missing", "", pinned.bobID)
	noReceiver := insert(pinned, "no receiver", "dmarc=pass header.from=example.test", pinned.bobID)
	otherReceiver := insert(pinned, "wrong receiver", "other.example.test; dmarc=pass header.from=example.test", pinned.bobID)
	insert(unpinned, "unpinned", pass, pinned.bobID)
	outbound := insert(pinned, "reply", pass, pinned.aliceID)
	require.NoError(t, st.ReplaceMessageRecipients(outbound, "to", []int64{pinned.bobID}, []string{"Bob"}))

	candidates, err := st.ListPersonSweepHistoricalCandidates(ctx, peoplesweep.HistoricalCandidateRequest{
		PersonID: person, Limit: 10, AuthoredByPerson: true, BriefEmailSourceIDs: []int64{pinned.sourceID},
	})
	require.NoError(t, err)
	assert.Equal(t, []int64{otherReceiver, noReceiver, missing, failed, verified}, candidates)
	f.worker.SenderAuthPins = map[int64][]string{pinned.sourceID: {"mx.example.test"}}
	sequence := 0
	f.worker.NewID = func() string { sequence++; return fmt.Sprintf("email-%d", sequence) }
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person,
		Limit: 1, Brief: peoplesweep.BriefModeForce,
	}
	off, err := f.worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, off.People, 1)
	assert.Zero(t, off.People[0].BriefVersion)
	assert.Empty(t, f.runner.briefPackets)

	f.worker.Config.Brief.VerifiedEmail = true
	result, err := f.worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, result.People, 1)
	require.Equal(t, 1, result.People[0].BriefVersion)
	require.Len(t, f.runner.briefPackets, 1)
	assert.Len(t, briefPacketSeedIDs(t, f.runner.briefPackets[0]), 1)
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
	delete(f.worker.SenderAuthPins, pinned.sourceID)
	_, err = f.worker.Run(ctx, request)
	require.NoError(t, err)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	assert.ErrorIs(t, err, store.ErrPersonBriefNotFound)
	history, err := st.GetPersonBriefContext(ctx, person, current.Version)
	require.NoError(t, err)
	assert.Equal(t, store.PersonBriefStatusSuperseded, history.Status)
	assert.Equal(t, 1, f.runner.briefRequests)

	// Trust restored, but the archived header changes while the next brief
	// is being generated. Apply must reject even a non-event citation.
	f.worker.SenderAuthPins[pinned.sourceID] = []string{"mx.example.test"}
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
