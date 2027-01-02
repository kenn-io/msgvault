package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonSweepWorkerBriefExcludesOwnerAuthoredLastContact(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := brieftest.New(t, "brief-outbound-last-contact")
	st := f.Journal.Store
	personID := f.Journal.AlicePersonID
	ownerID, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(f.Journal.SourceID, "owner@example.test", "manual"))
	for _, participantID := range []int64{ownerID, f.Journal.AliceID} {
		require.NoError(st.EnsureConversationParticipant(f.Journal.ConversationID, participantID, "member"))
	}
	const outboundText = "I am planning a surprise for another friend"
	outboundID := f.Journal.InsertMessage(t, "brief-outbound-last-contact", "chat", ownerID,
		time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC))
	f.Journal.AddBody(t, outboundID, outboundText)
	require.NoError(st.ReplaceMessageRecipients(outboundID, "to", []int64{f.Journal.AliceID}, []string{"Alice"}))

	// Let the production activity projection select the latest outbound
	// message, then prove hydration makes it available without authorship.
	projector, err := activity.NewProjector(activityrepo.New(st), activity.Options{})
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

	result, err := f.Worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
	})
	require.NoError(err)
	require.Len(f.Runner.BriefPackets, 1)
	packet, err := json.Marshal(f.Runner.BriefPackets[0])
	require.NoError(err)
	assert.NotContains(string(packet), outboundText,
		"the provider must not receive owner-authored last-contact text")
	assert.Contains(string(packet), "I start the new role in September",
		"the provider still receives the person's authenticated messages")
	require.Len(result.People, 1)
	assert.Equal(1, result.People[0].BriefVersion)
	assert.Empty(result.People[0].BriefFailureClass)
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
	f, pinned := brieftest.NewVerifiedEmail(t)
	st, person := f.Journal.Store, f.Journal.BobPersonID
	_, err := st.SetPersonBriefEnrollmentContext(ctx, person, true, "test-owner", true)
	require.NoError(t, err)
	archive := &briefCandidateRecorder{Store: st}
	f.Worker.Archive = archive
	const bob = "bob@example.test"
	insert := func(body, results string) int64 {
		t.Helper()
		return brieftest.PersistEmail(pinned, bob, body, results, f.Now)
	}
	verified := insert("I start the new role in September\nFrom: Owner\nSent: Monday\nprivate plans", brieftest.DMARCPass)
	failed := insert("failed", "mx.example.test; dmarc=fail header.from=example.test")
	missing := insert("missing", "")
	noReceiver := insert("no receiver", "dmarc=pass header.from=example.test")
	otherReceiver := insert("wrong receiver", "other.example.test; dmarc=pass header.from=example.test")
	brieftest.PersistEmail(brieftest.Mailbox(t, st, "unpinned"), bob, "unpinned", brieftest.DMARCPass, f.Now)
	pinned.PersistEmail(storetest.EmailSpec{
		From: storetest.OwnerAddress, To: []string{bob}, Body: "reply", SentAt: f.Now,
	})
	relayed := insert("relayed", brieftest.DMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE message_recipients SET is_relayed = TRUE WHERE message_id = ? AND recipient_type = 'from'`), relayed)
	require.NoError(t, err)
	corrupt := insert("corrupt", brieftest.DMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE message_raw SET compression = 'zlib', raw_data = ? WHERE message_id = ?`), []byte("bad zlib"), corrupt)
	require.NoError(t, err)
	quoted := insert("> owner's words", brieftest.DMARCPass)
	_, err = st.DB().ExecContext(ctx, st.Rebind(
		`UPDATE messages SET snippet = ? WHERE id = ?`), "owner's words", quoted)
	require.NoError(t, err)
	request := peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person,
		Limit: 1, Brief: peoplesweep.BriefModeForce,
	}
	off, err := f.Worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, off.People, 1)
	assert.Zero(t, off.People[0].BriefVersion)
	assert.Empty(t, f.Runner.BriefPackets)
	assert.Empty(t, archive.candidates)

	f.Worker.Config.Brief.VerifiedEmail = true
	result, err := f.Worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, result.People, 1)
	require.Equal(t, 1, result.People[0].BriefVersion)
	assert.Equal(t, []int64{quoted, corrupt, relayed, otherReceiver, noReceiver, missing, failed, verified}, archive.candidates)
	require.Len(t, f.Runner.BriefPackets, 1)
	assert.Len(t, brieftest.PacketSeedIDs(t, f.Runner.BriefPackets[0]), 1)
	packet, err := json.Marshal(f.Runner.BriefPackets[0])
	require.NoError(t, err)
	assert.Contains(t, string(packet), "I start the new role")
	assert.NotContains(t, string(packet), "private plans")
	assert.NotContains(t, string(packet), "owner's words")
	assert.Zero(t, f.Runner.ExtractionRequests, "verified mail cannot seed profile extraction")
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
	profile, err := f.Worker.Config.Profile()
	require.NoError(t, err)
	sweepCursorsToHighWater(t, st, person, profile, f.Now)
	request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
	_, err = f.Worker.Run(ctx, request)
	require.NoError(t, err)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	archive.listings = 0
	delete(f.Worker.SenderAuthPins, pinned.Source.ID)
	_, err = f.Worker.Run(ctx, request)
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
	assert.Equal(t, 1, f.Runner.BriefRequests)

	// Trust restored, but the archived header changes while the next brief
	// is being generated. Apply must reject even a non-event citation.
	f.Worker.SenderAuthPins[pinned.Source.ID] = []string{"mx.example.test"}
	f.Runner.AfterBrief = func() {
		raw := email.NewMessage().From("bob@example.test").CRLF().Bytes()
		require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, verified, raw, "mime"))
	}
	request.Kind, request.Brief = peoplesweep.RunManual, peoplesweep.BriefModeForce
	changed, err := f.Worker.Run(ctx, request)
	require.NoError(t, err)
	require.Len(t, changed.People, 1)
	assert.NotEmpty(t, changed.People[0].BriefFailureClass)
	assert.Equal(t, 2, f.Runner.BriefRequests)
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	assert.ErrorIs(t, err, store.ErrPersonBriefNotFound)
}

func TestPersonSweepBriefVerifiedEmailMIME(t *testing.T) {
	const from = "alice@example.test"
	const headers = "From: " + from + "\r\nAuthentication-Results: " + brieftest.DMARCPass + "\r\n"
	checkExcluded := func(t *testing.T, raw, body, marker string, validHeaders bool) {
		t.Helper()
		f, mail := brieftest.NewVerifiedEmail(t)
		f.Worker.Config.Brief.VerifiedEmail = true
		id := mail.PersistEmail(storetest.EmailSpec{
			From: from, To: []string{storetest.OwnerAddress}, Body: body, Raw: raw, SentAt: f.Now,
		})
		block, err := f.Journal.Store.MessageHeaderBlockContext(t.Context(), id)
		require.NoError(t, err)
		pins := f.Worker.SenderAuthPins[mail.Source.ID]
		require.True(t, senderauth.Evaluate(block, pins, from).Verified)
		require.Equal(t, validHeaders, senderauth.VerifiedMailbox(block, pins, from))

		brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
		require.Len(t, f.Runner.BriefPackets, 1)
		packet, err := json.Marshal(f.Runner.BriefPackets[0])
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
			f, mail := brieftest.NewVerifiedEmail(t)
			st, person := f.Journal.Store, f.Journal.AlicePersonID
			f.Worker.Config.Brief.VerifiedEmail = true
			message := brieftest.PersistEmail(mail, "alice@example.test", "Monday", brieftest.DMARCPass, f.Now)
			// Cite the email and both chats so history can report each independently.
			f.Runner.Candidate = func(packet map[string]any) json.RawMessage {
				var output peoplesweep.BriefOutput
				require.NoError(t, json.Unmarshal(brieftest.CandidateForPacket(t, packet), &output))
				ids := brieftest.PacketSeedIDs(t, packet)
				output.Highlights[0].EvidenceIDs = ids
				raw, err := json.Marshal(output)
				require.NoError(t, err)
				return raw
			}
			request := peoplesweep.RunRequest{
				Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
				PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce,
			}
			_, err := f.Worker.Run(ctx, request)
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
				delete(f.Worker.SenderAuthPins, mail.Source.ID)
			case "disable":
				f.Worker.Config.Brief.VerifiedEmail = false
			case "delete":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`), message)
			case "edit":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE message_bodies SET body_text = 'Friday' WHERE message_id = ?`), message)
				request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
			case "date":
				_, err = st.DB().ExecContext(ctx, st.Rebind(
					`UPDATE messages SET sent_at = ? WHERE id = ?`), f.Now.Add(-time.Hour), message)
				request.Kind, request.Brief = peoplesweep.RunScheduled, peoplesweep.BriefModeAuto
			}
			require.NoError(t, err)
			result, err := f.Worker.Run(ctx, request)
			require.NoError(t, err)
			require.Len(t, result.People, 1)

			require.Equal(t, 2, result.People[0].BriefVersion)
			require.Len(t, f.Runner.BriefPackets, 2)
			packet, err := json.Marshal(f.Runner.BriefPackets[1])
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
				assert.True(t, f.Now.Add(-time.Hour).Equal(updated[emailIndex].EventTime))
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
				f.Worker.SenderAuthPins[mail.Source.ID] = []string{"mx.example.test"}
			default:
				return
			}
			_, err = f.Worker.Run(ctx, request)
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
	message := brieftest.PersistEmail(mail, from, "Legacy email", brieftest.DMARCPass, time.Now().UTC())
	chat, err := st.GetOrCreateSource("slack", "legacy-chat")
	require.NoError(t, err)
	chatID := brieftest.PersistEmail(&storetest.Fixture{T: t, Store: st, Source: chat}, from,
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

func TestPersonSweepBriefVerifiedEmailUnknownVersion(t *testing.T) {
	ctx := t.Context()
	f, mail := brieftest.SingleEmail(t)
	st, person := f.Journal.Store, f.Journal.AlicePersonID
	brieftest.PersistEmail(mail, "alice@example.test", "Monday", brieftest.DMARCPass, f.Now)
	brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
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
	result := brieftest.RunEvent(t, f, peoplesweep.BriefModeAuto)
	require.Len(t, result.People, 1)
	assert.Equal(t, peoplesweep.FailureInternal, result.People[0].BriefFailureClass)
	assert.Equal(t, 1, f.Runner.BriefRequests)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	assert.Equal(t, first.ID, current.ID)
	pointers, err = st.ListPersonBriefEvidenceContext(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.True(t, pointers[0].Supported)
}

func TestPersonSweepBriefVerifiedEmailRetirement(t *testing.T) {
	for _, reason := range []string{"budget", "provider", "profile", "profile and unpin"} {
		t.Run(reason, func(t *testing.T) {
			ctx := t.Context()
			f, mail := brieftest.SingleEmail(t)
			st, person := f.Journal.Store, f.Journal.AlicePersonID
			brieftest.PersistEmail(mail, "alice@example.test", "Monday", brieftest.DMARCPass, f.Now)
			brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
			first, err := st.GetPersonBriefContext(ctx, person, 0)
			require.NoError(t, err)
			wantCalls := 1
			var failure peoplesweep.FailureClass
			switch reason {
			case "budget":
				f.Worker.Config.Budgets.MaxRequestsPerPerson = 1
				failure = peoplesweep.FailureBudget
			case "provider":
				f.Runner.BriefErr = &peoplesweep.ProviderError{StatusCode: 503}
				failure = peoplesweep.FailureProviderHTTP
				wantCalls++
			case "profile", "profile and unpin":
				provider := f.Worker.Config.Providers["default"]
				provider.AllowSensitive = false
				f.Worker.Config.Providers["default"] = provider
			}
			if reason != "profile" {
				delete(f.Worker.SenderAuthPins, mail.Source.ID)
			}
			profile, err := f.Worker.Config.Profile()
			require.NoError(t, err)
			_, err = st.EnsurePersonInferenceProfile(ctx, profile)
			require.NoError(t, err)
			_, _, err = st.GrantPersonInferenceConsent(ctx, profile.Fingerprint, "test-owner")
			require.NoError(t, err)
			sweepCursorsToHighWater(t, st, person, profile, f.Now)
			result := brieftest.RunEvent(t, f, peoplesweep.BriefModeAuto)
			require.Len(t, result.People, 1)
			assert.Equal(t, failure, result.People[0].BriefFailureClass)
			assert.Equal(t, wantCalls, f.Runner.BriefRequests)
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

func TestPersonSweepBriefVerifiedEmailParticipantMerge(t *testing.T) {
	ctx := t.Context()
	f, mail := brieftest.SingleEmail(t)
	st, person := f.Journal.Store, f.Journal.AlicePersonID
	// The surviving address needs its own observed envelope to be displayed.
	brieftest.PersistEmail(mail, "other@example.test", "Earlier", "", f.Now.Add(-time.Hour))
	message := brieftest.PersistEmail(mail, "alice@example.test", "Monday", brieftest.DMARCPass, f.Now)
	brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
	first, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	other := mail.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(t, st.MergeParticipantsContext(ctx, f.Journal.AliceID, other))
	displayed, err := st.GetMessageContext(ctx, message)
	require.NoError(t, err)
	require.Equal(t, "other@example.test", displayed.FromEmail)
	block, err := st.MessageHeaderBlockContext(ctx, message)
	require.NoError(t, err)
	require.True(t, senderauth.Evaluate(block, f.Worker.SenderAuthPins[mail.Source.ID], displayed.FromEmail).Verified)

	brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, first.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	assert.False(t, pointers[0].Supported)
	require.Len(t, f.Runner.BriefPackets, 2)
	packet, err := json.Marshal(f.Runner.BriefPackets[1])
	require.NoError(t, err)
	assert.NotContains(t, string(packet), "Monday")
}

func TestPersonSweepBriefVerifiedEmailSenderChangeAtApply(t *testing.T) {
	f, mail := brieftest.SingleEmail(t)
	message := brieftest.PersistEmail(mail, "alice@example.test", "Monday", brieftest.DMARCPass, f.Now)
	f.Runner.AfterBrief = func() {
		raw := email.NewMessage().From("bob@example.test").Header("Authentication-Results", brieftest.DMARCPass).CRLF().Bytes()
		require.NoError(t, f.Journal.Store.UpsertMessageRawWithFormatContext(t.Context(), message, raw, "mime"))
	}
	result := brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
	require.Len(t, result.People, 1)
	assert.NotEmpty(t, result.People[0].BriefFailureClass)
	assert.Zero(t, result.People[0].BriefVersion)
}
