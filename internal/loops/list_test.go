package loops_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"strconv"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

const (
	me   = storetest.OwnerAddress
	alex = "alex@example.test"

	listTestEvidenceBudget = 25
)

var now = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)

func ago(d time.Duration) time.Time { return now.Add(-d) }

const day = 24 * time.Hour

func list(t *testing.T, f *storetest.Fixture, opts loops.Options) loops.Result {
	t.Helper()
	require := require.New(t)
	result, err := loops.List(t.Context(), f.Store, opts, now)
	require.NoError(err)
	return result
}

func TestListReplyOwedAndAwaiting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: me, To: []string{alex}, Subject: "Hello", Body: "Hi", SentAt: ago(10 * day)})
	owed := f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: alex, To: []string{me}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: ago(3 * day)})
	waiting := f.PersistEmail(storetest.EmailSpec{Thread: "waiting", From: me, To: []string{"sam@example.test"}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: ago(5 * day)})

	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 2)
	assert.Equal(waiting, result.Loops[0].Anchor.ID, "oldest first")
	assert.Equal(loops.AwaitingReply, result.Loops[0].Kind)
	assert.Equal(owed, result.Loops[1].Anchor.ID)
	assert.Equal(loops.ReplyOwed, result.Loops[1].Kind)
	assert.Equal(store.ChannelEmail, result.Loops[1].Channel)
}

// endingContext ends with a chosen error when end is called, so a test can
// stop a request between conversations without racing a timer.
type endingContext struct {
	context.Context

	done chan struct{}
	err  error
}

func (c *endingContext) Done() <-chan struct{} { return c.done }

func (c *endingContext) Err() error {
	select {
	case <-c.done:
		return c.err
	default:
		return nil
	}
}

// endAfterFirstConversation hands List one conversation, then ends the request.
type endAfterFirstConversation struct {
	loops.Store

	ctx *endingContext
}

func (s endAfterFirstConversation) LoopConversationsContext(ctx context.Context, q store.LoopQuery) iter.Seq2[store.LoopConversation, error] {
	return func(yield func(store.LoopConversation, error) bool) {
		for conv, err := range s.Store.LoopConversationsContext(ctx, q) {
			if !yield(conv, err) || err != nil {
				return
			}
			close(s.ctx.done)
			yield(store.LoopConversation{}, s.ctx.Err())
			return
		}
	}
}

func TestListReturnsCheckedConversationsWhenTheRequestDeadlinePasses(t *testing.T) {
	f := storetest.New(t)
	waiting := f.PersistEmail(storetest.EmailSpec{Thread: "waiting", From: me, To: []string{"sam@example.test"}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: ago(5 * day)})
	f.PersistEmail(storetest.EmailSpec{Thread: "owed", From: alex, To: []string{me}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: ago(3 * day)})
	for _, tt := range []struct {
		name string
		err  error
	}{
		{"deadline", context.DeadlineExceeded},
		{"caller left", context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			ctx := &endingContext{Context: t.Context(), done: make(chan struct{}), err: tt.err}
			result, err := loops.List(ctx, endAfterFirstConversation{Store: f.Store, ctx: ctx}, loops.Options{}, now)
			if errors.Is(tt.err, context.Canceled) {
				require.ErrorIs(err, context.Canceled)
				return
			}
			require.NoError(err)
			assert.True(result.CoverageIncomplete, "a deadline reports incomplete coverage")
			require.Len(result.Loops, 1, "only the conversation checked in full is returned")
			assert.Equal(waiting, result.Loops[0].Anchor.ID)
		})
	}
}

func TestListRecomputesEvidenceFromBeforeLoopTextRulesWereVersioned(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{
		From: alex, To: []string{me}, Body: "Can you send the contract?", SentAt: ago(3 * day),
	})

	// This is the cached-version format before the loop text producers were
	// included. Its stale facts must not hide the question from the current list.
	const previousEvidenceVersion = 1<<16 | mime.AutomationEvidenceVersion
	_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), id, previousEvidenceVersion)
	require.NoError(err)
	require.False(hit)
	require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), id, previousEvidenceVersion, token, store.LoopMessageEvidence{Empty: true}))

	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 1)
	assert.Equal(id, result.Loops[0].Anchor.ID)
}

func TestListSignatureOnlyReplyKeepsQuestionOpen(t *testing.T) {
	for _, tc := range []struct {
		name, body  string
		oldEvidence bool
	}{
		{name: "signature", body: "-- \nAlex Example"},
		{name: "signature after quote removal", body: "On Monday, Alex wrote:\n> Can you send the contract?\n-- \nAlex Example"},
		{name: "cached signature", body: "-- \nAlex Example", oldEvidence: true},
	} {
		for _, outbound := range []bool{false, true} {
			t.Run(tc.name+"/outbound="+strconv.FormatBool(outbound), func(t *testing.T) {
				require := require.New(t)
				f := storetest.New(t)
				from, to := me, alex
				if outbound {
					from, to = alex, me
				}
				question := f.PersistEmail(storetest.EmailSpec{Thread: "signature-only", From: from, To: []string{to}, Body: "Can you send the contract?", SentAt: ago(5 * day)})
				reply := f.PersistEmail(storetest.EmailSpec{Thread: "signature-only", From: to, To: []string{from}, Body: tc.body, SentAt: ago(4 * day)})

				// Version 1 treated the signature as substantive text. A list must
				// replace those retained facts when the detector rules change.
				if tc.oldEvidence {
					const previousVersion = 1<<20 | preprocess.LoopEvidenceTextVersion<<10 | mime.AutomationEvidenceVersion
					_, token, _, err := f.Store.LoopMessageEvidenceContext(t.Context(), reply, previousVersion)
					require.NoError(err)
					require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), reply, previousVersion, token, store.LoopMessageEvidence{}))
				}

				result := list(t, f, loops.Options{})
				require.Len(result.Loops, 1)
				assert.Equal(t, question, result.Loops[0].Anchor.ID)
			})
		}
	}
}

func TestListRecomputesPortLinkCachedAsAQuestion(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "See example.test:8443/report?version=2", SentAt: ago(3 * day)})

	// Version 2 read the query string after a port as a question mark. A list
	// must replace those retained facts instead of reusing them.
	const previousVersion = 2<<20 | preprocess.LoopEvidenceTextVersion<<10 | mime.AutomationEvidenceVersion
	_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), id, previousVersion)
	require.NoError(err)
	require.False(hit)
	require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), id, previousVersion, token, store.LoopMessageEvidence{Asks: true}))

	require.Empty(list(t, f, loops.Options{}).Loops)
}

func TestListRecomputesNonbreakingSpaceRequestCachedAsAStatement(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Please\u00a0confirm the booking.", SentAt: ago(3 * day)})

	// Version 3 missed request phrases joined by a nonbreaking space. A list
	// must replace those retained facts instead of reusing them.
	const previousVersion = 3<<20 | preprocess.LoopEvidenceTextVersion<<10 | mime.AutomationEvidenceVersion
	_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), id, previousVersion)
	require.NoError(err)
	require.False(hit)
	require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), id, previousVersion, token, store.LoopMessageEvidence{}))

	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 1)
	assert.Equal(t, id, result.Loops[0].Anchor.ID)
}

func TestListAutomaticReplyKeepsRequestOpen(t *testing.T) {
	const (
		notice       = "I am out of the office until Monday."
		displayed    = "Your message was displayed."
		reportHeader = "MIME-Version: 1.0\r\nContent-Type: multipart/report; report-type=disposition-notification; boundary=part\r\n"
		mixedHeader  = "MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=part\r\n"
		receiptPart  = "--part\r\nContent-Type: message/disposition-notification\r\n\r\n" +
			"Final-Recipient: rfc822; " + alex + "\r\n" +
			"Disposition: manual-action/MDN-sent-manually; displayed\r\n--part--"
	)
	withReceipt := func(text string) string {
		return "--part\r\nContent-Type: text/plain\r\n\r\n" + text + "\r\n" + receiptPart
	}
	for _, tc := range []struct {
		name, header, body string
		content            string // MIME content, when it differs from body
		oldEvidence        bool
		settles            bool
	}{
		{name: "X-Autoreply", header: "X-Autoreply: yes\r\n", body: notice},
		{name: "X-Autoreply cached as a reply", header: "X-Autoreply: yes\r\n", body: notice, oldEvidence: true},
		{name: "X-Autoreply denied", header: "X-Autoreply: no\r\n", body: "I will send it on Monday.", settles: true},
		{name: "read receipt", header: reportHeader, body: displayed, content: withReceipt(displayed)},
		{name: "read receipt cached as a reply", header: reportHeader, body: displayed, content: withReceipt(displayed), oldEvidence: true},
		{name: "human reply with a receipt attached", header: mixedHeader, body: "I will send it on Monday.", content: withReceipt("I will send it on Monday."), settles: true},
		{name: "human reply", body: "I will send it on Monday.", settles: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := storetest.New(t)
			request := f.PersistEmail(storetest.EmailSpec{Thread: "proposal", From: me, To: []string{alex}, Subject: "Proposal", Body: "Can you send the revised proposal?", SentAt: ago(5 * day)})
			before := list(t, f, loops.Options{})
			require.Len(before.Loops, 1)
			require.Equal(request, before.Loops[0].Anchor.ID)

			content := tc.content
			if content == "" {
				content = tc.body
			}
			reply := f.PersistEmail(storetest.EmailSpec{Thread: "proposal", From: alex, To: []string{me}, Subject: "Re: Proposal", Body: tc.body, SentAt: ago(4 * day),
				Raw: "From: " + alex + "\r\nTo: " + me + "\r\n" + tc.header + "Subject: Re: Proposal\r\n\r\n" + content + "\r\n"})

			// MIME evidence version 5 ignored X-Autoreply and read receipts. A
			// list must replace those retained facts instead of reusing them.
			if tc.oldEvidence {
				const previousVersion = loops.EvidenceRuleVersionForTest<<20 | preprocess.LoopEvidenceTextVersion<<10 | 5
				_, token, hit, err := f.Store.LoopMessageEvidenceContext(t.Context(), reply, previousVersion)
				require.NoError(err)
				require.False(hit)
				require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), reply, previousVersion, token, store.LoopMessageEvidence{}))
			}

			after := list(t, f, loops.Options{})
			if tc.settles {
				require.Empty(after.Loops)
				return
			}
			require.Len(after.Loops, 1)
			assert.Equal(t, request, after.Loops[0].Anchor.ID)
			assert.Equal(t, loops.AwaitingReply, after.Loops[0].Kind)
		})
	}
}

func TestListUsesStoredMIMEForAttachmentOnlyRepliesWithoutAttachmentRows(t *testing.T) {
	const pdfOriginal = "MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=proof\r\n\r\n" +
		"--proof\r\nContent-Type: application/pdf; name=contract.pdf\r\n" +
		"Content-Disposition: attachment; filename=contract.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\ncGRm\r\n--proof--\r\n"
	for _, tc := range []struct {
		name, body, raw string
		unknownRole     bool
		flagMissing     bool
		settles         bool
	}{
		{name: "PDF without attachment rows", settles: true, raw: pdfOriginal},
		{name: "PDF without attachment flag", settles: true, flagMissing: true, raw: pdfOriginal},
		{name: "acknowledgement with PDF without attachment flag", body: "Thanks!", settles: true, flagMissing: true, raw: pdfOriginal},
		{name: "inline logo with unknown attachment role", body: "Thanks!", unknownRole: true,
			raw: "From: " + alex + "\r\nTo: " + me + "\r\nSubject: Re: Contract\r\n" +
				"MIME-Version: 1.0\r\nContent-Type: multipart/related; boundary=signature\r\n\r\n" +
				"--signature\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nThanks!\r\n" +
				"--signature\r\nContent-Type: image/png; name=logo.png\r\n" +
				"Content-Disposition: inline; filename=logo.png\r\nContent-ID: <logo>\r\n" +
				"Content-Transfer-Encoding: base64\r\n\r\naGVsbG8=\r\n--signature--\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			questionFrom, replyFrom := alex, me
			if tc.unknownRole {
				questionFrom, replyFrom = me, alex
			}
			question := f.PersistEmail(storetest.EmailSpec{
				Thread: "mime-attachment-only", From: questionFrom, To: []string{replyFrom},
				Body: "Can you send the contract?", SentAt: ago(5 * day),
			})
			reply := f.PersistEmail(storetest.EmailSpec{
				Thread: "mime-attachment-only", From: replyFrom, To: []string{questionFrom},
				Body: tc.body, Raw: tc.raw, SentAt: ago(4 * day),
			})
			if tc.unknownRole {
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
					INSERT INTO attachments (message_id, filename, mime_type, storage_path, attachment_role, role_source)
					VALUES (?, 'logo.png', 'image/png', '', 'unknown', 'unknown')`), reply)
				require.NoError(err)
			} else {
				var rows int
				require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
					`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), reply).Scan(&rows))
				require.Zero(rows, "the imported message has no exported attachment rows")
			}
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
				`UPDATE messages SET has_attachments = ?, attachment_count = 0 WHERE id = ?`), !tc.flagMissing, reply)
			require.NoError(err)
			result := list(t, f, loops.Options{})
			if tc.settles {
				assert.Empty(result.Loops, "the PDF reply settles the incoming question")
			} else {
				require.Len(result.Loops, 1)
				assert.Equal(question, result.Loops[0].Anchor.ID, "an unknown historical attachment role must not turn an inline logo into file evidence")
			}
		})
	}
}

func TestListBccReplySettlesTheRecipientQuestion(t *testing.T) {
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{Thread: "bcc-settlement", From: "sam@example.test", To: []string{me}, Body: "Can you send the budget?", SentAt: ago(8 * day)})
	f.PersistEmail(storetest.EmailSpec{Thread: "bcc-settlement", From: me, Bcc: []string{"sam@example.test"}, Body: "Here is the budget.", SentAt: ago(7 * day)})
	result := list(t, f, loops.Options{})
	assert.Empty(t, result.Loops, "a newer outbound Bcc message settles the Bcc recipient's question")
}

type cancelOriginalReadStore struct {
	loops.Store

	cancel    context.CancelFunc
	originals int
}

func (s *cancelOriginalReadStore) LoopOriginalEvidenceContext(ctx context.Context, id int64) (mime.AutomationSignals, bool, bool, error) {
	signals, attachment, unreadable, err := s.Store.LoopOriginalEvidenceContext(ctx, id)
	if err == nil {
		s.originals++
		s.cancel()
	}
	return signals, attachment, unreadable, err
}

func TestListReturnsCanceledOriginalRead(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the contract?", SentAt: ago(2 * day)})
	st := &cancelOriginalReadStore{Store: f.Store, cancel: cancel}
	result, err := loops.List(ctx, st, loops.Options{}, now)
	require.ErrorIs(err, context.Canceled)
	assert.Equal(1, st.originals, "cancellation follows a completed real original read")
	assert.Empty(result.Loops)
	assert.False(result.CoverageIncomplete)
}

func TestListPersonFilterRetainsUnansweredQuestionAfterAnotherPersonIsAnswered(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{Thread: "two-people", From: alex, To: []string{me}, Body: "Can you review the contract?", SentAt: ago(6 * day)})
	f.PersistEmail(storetest.EmailSpec{Thread: "two-people", From: me, To: []string{alex}, Body: "I reviewed the contract.", SentAt: ago(5 * day)})
	samQuestion := f.PersistEmail(storetest.EmailSpec{Thread: "two-people", From: "sam@example.test", To: []string{me}, Body: "Can you send the budget?", SentAt: ago(4 * day)})

	alexParticipant := f.EnsureParticipant(alex, "", "example.test")
	alexPerson, _, err := f.Store.CreatePersonFromParticipant(alexParticipant)
	require.NoError(err)
	samParticipant := f.EnsureParticipant("sam@example.test", "", "example.test")
	samPerson, _, err := f.Store.CreatePersonFromParticipant(samParticipant)
	require.NoError(err)

	all := list(t, f, loops.Options{})
	require.Len(all.Loops, 1)
	assert.Equal(samQuestion, all.Loops[0].Anchor.ID)
	assert.Equal(loops.ReplyOwed, all.Loops[0].Kind)
	assert.Equal(samPerson.ID, all.Loops[0].Counterparty.PersonID)

	samOnly := list(t, f, loops.Options{PersonID: samPerson.ID})
	require.Len(samOnly.Loops, 1)
	assert.Equal(samQuestion, samOnly.Loops[0].Anchor.ID)
	assert.Empty(list(t, f, loops.Options{PersonID: alexPerson.ID}).Loops)
}

func TestListReplyFromLinkedAddressSettles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	work := f.EnsureParticipant(alex, "", "example.test")
	home := f.EnsureParticipant("alex@home.example.test", "", "home.example.test")
	question := f.PersistEmail(storetest.EmailSpec{From: me, To: []string{alex}, Body: "Can you send the contract?", SentAt: ago(5 * day)})
	f.PersistEmail(storetest.EmailSpec{From: "alex@home.example.test", To: []string{me}, Body: "Here is the contract.", SentAt: ago(4 * day)})

	unlinked := list(t, f, loops.Options{})
	require.Len(unlinked.Loops, 1)
	assert.Equal(question, unlinked.Loops[0].Anchor.ID)
	assert.Zero(unlinked.Loops[0].Counterparty.PersonID, "an unlinked address has no person")

	_, err := f.Store.LinkParticipants(work, home)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipant(work)
	require.NoError(err)
	assert.Empty(list(t, f, loops.Options{}).Loops)

	f.PersistEmail(storetest.EmailSpec{Thread: "question", From: "alex@home.example.test", To: []string{me}, Body: "Can you send the contract?", SentAt: ago(3 * day)})
	f.PersistEmail(storetest.EmailSpec{Thread: "question", From: alex, To: []string{me}, Body: "Can you also send the report?", SentAt: ago(2 * day)})
	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 1)
	assert.Equal(loops.ReplyOwed, result.Loops[0].Kind)
	assert.Len(result.Loops[0].Questions, 2, "linked senders share one current-person turn")
	assert.Equal(home, result.Loops[0].Counterparty.ParticipantID)
	assert.Equal(person.ID, result.Loops[0].Counterparty.PersonID)
}

func TestListUsesArchivedFromAddressAfterParticipantMerge(t *testing.T) {
	for _, tc := range []struct {
		name     string
		from     string
		survivor string
		missing  bool
		wantLoop bool
	}{
		{name: "no-reply address absorbed by human address", from: "no-reply@example.test", survivor: alex},
		{name: "single archived From address when sender is missing", from: "no-reply@example.test", survivor: alex, missing: true},
		{name: "human address absorbed by no-reply address", from: alex, survivor: "no-reply@example.test", wantLoop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			sender := f.EnsureParticipant(tc.from, "", "example.test")
			survivor := f.EnsureParticipant(tc.survivor, "", "example.test")
			question := f.PersistEmail(storetest.EmailSpec{
				From: tc.from, To: []string{me}, Body: "Can you send the report?", SentAt: ago(3 * day),
			})
			if tc.missing {
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), question)
				require.NoError(err)
			}
			require.NoError(f.Store.MergeParticipants(sender, survivor))

			result := list(t, f, loops.Options{})
			if tc.wantLoop {
				require.Len(result.Loops, 1)
				assert.Equal(question, result.Loops[0].Anchor.ID)
			} else {
				assert.Empty(result.Loops)
			}
		})
	}
}

func TestListUsesFromAddressMatchingResolvedSender(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	human := f.EnsureParticipant("z-human@example.test", "", "example.test")
	noReply := f.EnsureParticipant("a-no-reply@example.test", "", "example.test")
	owner := f.EnsureParticipant(me, "", "example.com")
	question := f.PersistEmail(storetest.EmailSpec{
		Thread: "multiple-from", From: me, To: []string{"z-human@example.test"},
		Body: "Can you send the report?", SentAt: ago(4 * day),
	})
	before := list(t, f, loops.Options{})
	require.Len(before.Loops, 1)
	questionRef, err := f.Store.MessageConversation(t.Context(), question)
	require.NoError(err)
	_, err = f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.Source.ID, ConversationID: questionRef.ConversationID, SourceMessageID: "multiple-from-reply",
			MessageType: store.MessageTypeEmail, SenderID: sql.NullInt64{Int64: human, Valid: true},
			SentAt: sql.NullTime{Time: ago(3 * day), Valid: true},
		},
		BodyText: sql.NullString{String: "Here is the report.", Valid: true},
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{human, noReply}, EmailAddresses: []string{"z-human@example.test", "a-no-reply@example.test"}},
			{Type: "to", ParticipantIDs: []int64{owner}, EmailAddresses: []string{me}},
		},
	})
	require.NoError(err)

	result := list(t, f, loops.Options{})
	assert.Empty(result.Loops)
}

func TestDecisionsHideOnlyTheQuestionsYouSaw(t *testing.T) {
	for _, state := range []string{store.LoopStateDone, store.LoopStateSnoozed} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			mark := func(anchor int64) {
				var err error
				if state == store.LoopStateSnoozed {
					_, err = loops.Snooze(t.Context(), f.Store, anchor, nil, now.Add(2*day), now)
				} else {
					_, err = loops.Done(t.Context(), f.Store, anchor, nil, now)
				}
				require.NoError(err)
			}
			f.PersistEmail(storetest.EmailSpec{From: me, To: []string{alex}, Body: "Hi", SentAt: ago(20 * day)})
			question := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the contract?", SentAt: ago(5 * day)})
			mark(question)
			require.Empty(list(t, f, loops.Options{}).Loops, "the question you marked stays hidden")
			if state == store.LoopStateDone {
				later, err := loops.List(t.Context(), f.Store, loops.Options{}, now.Add(20*day))
				require.NoError(err)
				assert.Empty(later.Loops, "a done loop stays done")
			}
			f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Just following up.", SentAt: ago(4 * day)})
			assert.Empty(list(t, f, loops.Options{}).Loops, "a follow-up that asks nothing leaves it hidden")
			olderImport := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "And the invoice?", SentAt: ago(6 * day)})
			result := list(t, f, loops.Options{})
			require.Len(result.Loops, 1, "an older imported question brings the loop back")
			assert.Equal(olderImport, result.Loops[0].Anchor.ID)
			assert.True(result.Loops[0].OwedSince.Equal(ago(6 * day)))
			mark(olderImport)

			assert.Empty(list(t, f, loops.Options{}).Loops)
			followUp := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "And the invoice?", SentAt: ago(3 * day)})
			result = list(t, f, loops.Options{})
			require.Len(result.Loops, 1, "a newer unseen question brings the loop back")
			assert.Equal(followUp, result.Loops[0].Anchor.ID)
			assert.True(result.Loops[0].OwedSince.Equal(ago(3 * day)))
			mark(followUp)
			assert.Empty(list(t, f, loops.Options{}).Loops, "marking it again covers the newer question")
			f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you also send the deck?", SentAt: ago(day)})
			assert.Len(list(t, f, loops.Options{}).Loops, 1, "the next question brings it back again")
		})
	}
}

func TestDecisionsCoverOnlyTheListedQuestions(t *testing.T) {
	for _, state := range []string{store.LoopStateDone, store.LoopStateSnoozed} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			mark := func(anchor int64, questions []int64) error {
				var err error
				if state == store.LoopStateSnoozed {
					_, err = loops.Snooze(t.Context(), f.Store, anchor, questions, now.Add(2*day), now)
				} else {
					_, err = loops.Done(t.Context(), f.Store, anchor, questions, now)
				}
				return err
			}
			contract := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the contract?", SentAt: ago(8 * day)})
			deck := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "And the deck?", SentAt: ago(5 * day)})
			listed := list(t, f, loops.Options{})
			require.Len(listed.Loops, 1)
			var seen []int64
			for _, q := range listed.Loops[0].Questions {
				seen = append(seen, q.ID)
			}
			require.Equal([]int64{contract, deck}, seen)

			backfilled := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Did the invoice go out?", SentAt: ago(6 * day)})
			newer := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can we talk Friday?", SentAt: ago(2 * day)})
			require.ErrorIs(mark(contract, []int64{contract, deck, newer + 1000}), loops.ErrNotOpen, "a listed question that is not open refuses the action")
			require.NoError(mark(contract, seen))

			result := list(t, f, loops.Options{})
			require.Len(result.Loops, 1, "questions that appeared after the list stay open")
			var open []int64
			for _, q := range result.Loops[0].Questions {
				open = append(open, q.ID)
			}
			assert.Equal([]int64{backfilled, newer}, open, "a question imported between two listed ones stays open")
		})
	}
}

func TestDoneAcceptsWhatListShows(t *testing.T) {
	for _, tt := range []struct {
		name    string
		age     time.Duration
		advance time.Duration
		missing bool
		wantErr bool
	}{
		{name: "missing message", missing: true, wantErr: true},
		{name: "inside the grace period", age: 2 * time.Hour, wantErr: true},
		{name: "silent for 31 days", age: 31 * day},
		{name: "grace period passed", age: 2 * time.Hour, advance: 23 * time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			anchor := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the contract?", SentAt: ago(tt.age)})
			if tt.missing {
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM messages WHERE id = ?`), anchor)
				require.NoError(err)
			}
			listed, err := loops.List(t.Context(), f.Store, loops.Options{}, now.Add(tt.advance))
			require.NoError(err)
			if tt.wantErr {
				assert.Empty(listed.Loops)
			} else {
				require.Len(listed.Loops, 1)
				assert.Equal(anchor, listed.Loops[0].Anchor.ID)
			}
			_, err = loops.Done(t.Context(), f.Store, anchor, nil, now.Add(tt.advance))
			if tt.wantErr {
				require.ErrorIs(err, loops.ErrNotOpen)
			} else {
				require.NoError(err)
			}
			if tt.wantErr {
				_, err = loops.Snooze(t.Context(), f.Store, anchor, nil, now.Add(day), now)
				assert.ErrorIs(err, loops.ErrNotOpen)
			}
		})
	}
}

func TestWarmChecksNoReplyMail(t *testing.T) {
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{From: "no-reply@example.test", To: []string{me}, Body: "Receipt.", SentAt: ago(5 * day)})
	assert.True(t, list(t, f, loops.Options{}).Unchecked)
	require.NoError(t, loops.Warm(t.Context(), f.Store, 0))
	assert.False(t, list(t, f, loops.Options{}).Unchecked)
}

func TestListCountsUnreadableOriginals(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	asked := f.PersistEmail(storetest.EmailSpec{From: me, To: []string{alex}, Body: "Can you review it?", SentAt: ago(5 * day)})
	f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "[MIME parsing failed: expected slash after first token]", SentAt: ago(4 * day),
		Raw: "From: " + alex + "\r\nTo: " + me + "\r\nSubject: Re: Review\r\nMIME-Version: 1.0\r\nContent-Type: multipart mixed; boundary=outer\r\n\r\n--outer\r\nContent-Type: text/plain\r\n\r\nLooks good\r\n--outer--\r\n"})

	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 1)
	assert.Equal(asked, result.Loops[0].Anchor.ID)
	assert.Equal(1, result.SkippedUnparseable, "the list says one original could not be read")
}

// countingStore counts the conversations and message content List reads.
type countingStore struct {
	loops.Store

	scans     int
	originals int
	bodies    int
}

func (c *countingStore) LoopConversationsContext(ctx context.Context, q store.LoopQuery) iter.Seq2[store.LoopConversation, error] {
	c.scans++
	return c.Store.LoopConversationsContext(ctx, q)
}

// Other tests can write to unrelated databases on the same PostgreSQL
// server. Check for those writes independently of the cache's version.
func serverSnapshot(t *testing.T, st *store.Store) string {
	t.Helper()
	var snapshot string
	if st.IsPostgreSQL() {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT pg_current_snapshot()::text").Scan(&snapshot))
	}
	return snapshot
}

func (c *countingStore) GetMessageBodyText(ctx context.Context, messageID int64) (string, error) {
	c.bodies++
	return c.Store.GetMessageBodyText(ctx, messageID)
}

func (c *countingStore) LoopOriginalEvidenceContext(
	ctx context.Context, messageID int64,
) (mime.AutomationSignals, bool, bool, error) {
	c.originals++
	return c.Store.LoopOriginalEvidenceContext(ctx, messageID)
}

func TestListSortsOldestFirstAcrossNewestFirstConversations(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	var ids []int64
	for i := range 60 {
		ids = append(ids, f.PersistEmail(storetest.EmailSpec{Thread: "q" + strconv.Itoa(i), From: alex, To: []string{me}, Body: "Can you send the contract?",
			SentAt: ago(2*day + time.Duration(i)*7*time.Hour)}))
	}
	// A thread that started long ago and was nudged lately lists with its old anchor.
	old := f.PersistEmail(storetest.EmailSpec{Thread: "old", From: alex, To: []string{me}, Body: "Can you send the deck?", SentAt: ago(45 * day)})
	f.PersistEmail(storetest.EmailSpec{Thread: "old", From: alex, To: []string{me}, Body: "Any update?", SentAt: ago(3 * day)})
	_, err := loops.Done(t.Context(), f.Store, ids[len(ids)-1], nil, now)
	require.NoError(err)

	all := list(t, f, loops.Options{Limit: 1000})
	require.Len(all.Loops, 60)
	assert.Equal(old, all.Loops[0].Anchor.ID, "the old question lists first")
	assert.False(all.Truncated)

	for _, limit := range []int{1, 5, 59, 60} {
		result, err := loops.List(t.Context(), f.Store, loops.Options{Limit: limit}, now)
		require.NoError(err)
		require.Len(result.Loops, limit)
		for i, l := range result.Loops {
			assert.Equal(all.Loops[i].Anchor.ID, l.Anchor.ID, "limit %d, loop %d", limit, i)
		}
		assert.Equal(limit < 60, result.Truncated, "limit %d", limit)
	}
}

func TestExpiredSnoozeRestoresQuestion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alexQuestion := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you approve the contract?", SentAt: ago(25 * day)})
	samQuestion := f.PersistEmail(storetest.EmailSpec{From: "sam@example.test", To: []string{me}, Body: "Can you send the report?", SentAt: ago(24 * day)})
	_, err := loops.Snooze(t.Context(), f.Store, alexQuestion, nil, now.Add(30*day), now)
	require.NoError(err)
	before, err := loops.List(t.Context(), f.Store, loops.Options{}, now.Add(5*day))
	require.NoError(err)
	require.Len(before.Loops, 1)
	assert.Equal(samQuestion, before.Loops[0].Anchor.ID, "the active snooze hides Alex while Sam remains open")
	after, err := loops.List(t.Context(), f.Store, loops.Options{}, now.Add(31*day))
	require.NoError(err)
	require.Len(after.Loops, 2)
	assert.Equal(alexQuestion, after.Loops[0].Anchor.ID)
	assert.Equal(samQuestion, after.Loops[1].Anchor.ID)
}

func TestLoopActionLeavesQuestionInsideItsGraceUnmarked(t *testing.T) {
	for _, action := range []string{"done", "snooze"} {
		t.Run(action, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			old := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you approve the contract?", SentAt: ago(5 * day)})
			fresh := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the report?", SentAt: ago(time.Hour)})
			before := list(t, f, loops.Options{})
			require.Len(before.Loops, 1)
			assert.Equal(old, before.Loops[0].Anchor.ID)

			var err error
			if action == "done" {
				_, err = loops.Done(t.Context(), f.Store, old, nil, now)
			} else {
				_, err = loops.Snooze(t.Context(), f.Store, old, nil, now.Add(2*day), now)
			}
			require.NoError(err)
			assert.Empty(list(t, f, loops.Options{}).Loops, "the fresh question stays hidden inside its own grace period")
			marks, err := f.Store.LoopMarksContext(t.Context())
			require.NoError(err)
			assert.NotContains(marks, fresh, "the action covers questions whose own grace period has elapsed")

			after, err := loops.List(t.Context(), f.Store, loops.Options{}, now.Add(day))
			require.NoError(err)
			require.Len(after.Loops, 1, "the fresh question appears after its own grace, including while the older question is snoozed")
			assert.Equal(fresh, after.Loops[0].Anchor.ID)
		})
	}
}

func TestListRetainsEvidenceAcrossAnInterruptedConversation(t *testing.T) {
	// serial: changes the package global listEvidenceBudget.
	loops.SetListEvidenceBudgetForTest(t, listTestEvidenceBudget)
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	anchor := f.PersistEmail(storetest.EmailSpec{Thread: "long", From: alex, To: []string{me}, Body: "Can you send the original?", SentAt: ago(80 * day)})
	for i := range listTestEvidenceBudget {
		f.PersistEmail(storetest.EmailSpec{Thread: "long", From: alex, To: []string{me}, Body: "Any update?", SentAt: ago(4*day + time.Duration(i)*time.Minute)})
	}
	current := f.PersistEmail(storetest.EmailSpec{Thread: "current", From: "sam@example.test", To: []string{me}, Body: "Can you send the current draft?", SentAt: ago(5 * day)})
	counted := &countingStore{Store: f.Store}
	first, err := loops.List(t.Context(), counted, loops.Options{}, now)
	require.NoError(err)
	require.True(first.CoverageIncomplete)
	require.Len(first.Loops, 1, "the interrupted conversation cannot expose a provisional anchor")
	assert.Equal(current, first.Loops[0].Anchor.ID)
	assert.Equal(listTestEvidenceBudget, counted.bodies)
	assert.Equal(listTestEvidenceBudget, counted.originals)
	counted.bodies, counted.originals = 0, 0
	second, err := loops.List(t.Context(), counted, loops.Options{}, now)
	require.NoError(err)
	assert.False(second.CoverageIncomplete)
	require.Len(second.Loops, 2)
	assert.Equal(anchor, second.Loops[0].Anchor.ID, "cached facts let the next scan reach the oldest question")
	assert.Equal(current, second.Loops[1].Anchor.ID)
	assert.Equal(2, counted.bodies)
	assert.Equal(2, counted.originals)
	counted.bodies, counted.originals = 0, 0
	third, err := loops.List(t.Context(), counted, loops.Options{}, now)
	require.NoError(err)
	assert.False(third.CoverageIncomplete)
	assert.Equal(second.Loops, third.Loops)
	assert.Zero(counted.bodies)
	assert.Zero(counted.originals)
}

func TestColdListIncludesOldestEligibleLoopBeforeEvidenceCap(t *testing.T) {
	// serial: changes the package global listEvidenceBudget.
	loops.SetListEvidenceBudgetForTest(t, listTestEvidenceBudget)
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	var oldest int64
	for i := range listTestEvidenceBudget + 1 {
		oldest = f.PersistEmail(storetest.EmailSpec{
			Thread: "eligible-" + strconv.Itoa(i), From: alex, To: []string{me},
			Body: "Can you send the contract?", SentAt: ago(2*day + time.Duration(i)*time.Minute),
		})
	}

	result := list(t, f, loops.Options{Limit: 1})
	require.Len(result.Loops, 1)
	assert.True(result.CoverageIncomplete)
	assert.Equal(oldest, result.Loops[0].Anchor.ID, "the first partial response must include the oldest eligible question")
}

func addChatQuestion(t *testing.T, f *storetest.Fixture, id string, outgoing bool, metadata string) int64 {
	t.Helper()
	require := require.New(t)

	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, me, "manual"))
	owner := f.EnsureParticipant(me, "", "example.com")
	friend := f.EnsureParticipant(alex, "", "example.test")

	chat, err := f.Store.EnsureConversationWithType(f.Source.ID, id, "direct_chat", id)
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(chat, owner, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(chat, friend, "member"))
	sender := friend
	if outgoing {
		sender = owner
	}
	message, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: f.Source.ID, ConversationID: chat, MessageType: "telegram", SourceMessageID: id,
			SenderID: sql.NullInt64{Int64: sender, Valid: true}, SentAt: sql.NullTime{Time: ago(5 * day), Valid: true},
		},
		BodyText: sql.NullString{String: "Can you send me your bank details today?", Valid: true},
		Metadata: &sql.NullString{String: metadata, Valid: true},
	})
	require.NoError(err)
	return message
}

func TestListChatDoesNotReadMIMEOriginal(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	question, _ := f.PersistChatQuestion("whatsapp", ago(5*day), "")
	counted := &countingStore{Store: f.Store}

	result, err := loops.List(t.Context(), counted, loops.Options{}, now)
	require.NoError(err)
	require.Len(result.Loops, 1)
	assert.Equal(question, result.Loops[0].Anchor.ID)
	assert.Equal(store.ChannelChat, result.Loops[0].Channel)
	assert.Zero(counted.originals, "chat detection must skip email MIME evidence")
}

func TestListIgnoresAutomaticRepliesAndReactions(t *testing.T) {
	const fallback = "👍 Ann reacted via Gmail https://example.test/reaction"
	const gmailReaction = "MIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=reaction\r\n\r\n" +
		"--reaction\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + fallback + "\r\n" +
		"--reaction\r\nContent-Type: text/vnd.google.email-reaction+json\r\n\r\n" +
		`{"version":1,"emoji":"👍"}` + "\r\n--reaction--\r\n"

	for _, tt := range []struct {
		name, body, raw string
	}{
		{"X-Autorespond", "I am away.", "X-Autorespond: yes\r\n\r\nI am away."},
		{"Precedence", "I am away.", "Precedence: auto_reply\r\n\r\nI am away."},
		{"Gmail reaction", fallback, gmailReaction},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := storetest.New(t)
			question := f.PersistEmail(storetest.EmailSpec{Thread: "signature", From: me, To: []string{alex}, Body: "Can you sign it?", SentAt: ago(5 * day)})
			f.PersistEmail(storetest.EmailSpec{Thread: "signature", From: alex, To: []string{me}, Body: tt.body, Raw: tt.raw, SentAt: ago(4 * day)})
			result := list(t, f, loops.Options{})
			require.Len(t, result.Loops, 1)
			assert.Equal(t, question, result.Loops[0].Anchor.ID)
		})
	}
}

func TestListChatDeletionMarker(t *testing.T) {
	for _, provider := range []string{"whatsapp", "slack"} {
		t.Run(provider, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			question, reply := f.PersistChatQuestion(provider, ago(5*day), "You deleted this message.")
			// Version 5 counted the deletion notice as a substantive reply.
			const previousVersion = 5<<20 | preprocess.LoopEvidenceTextVersion<<10 | mime.AutomationEvidenceVersion
			_, token, _, err := f.Store.LoopMessageEvidenceContext(t.Context(), reply, previousVersion)
			require.NoError(err)
			require.NoError(f.Store.SaveLoopMessageEvidenceContext(t.Context(), reply, previousVersion, token, store.LoopMessageEvidence{}))
			result, err := loops.List(t.Context(), f.Store, loops.Options{}, now)
			require.NoError(err)
			if provider == "slack" {
				assert.Empty(result.Loops)
				return
			}
			require.Len(result.Loops, 1)
			assert.Equal(question, result.Loops[0].Anchor.ID)
		})
	}
}

func TestListPriorImportedTelegramHistory(t *testing.T) {
	f := storetest.New(t)
	id := addChatQuestion(t, f, "imported", false, `{"forwarded_from":"Ann"}`)
	msg := tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}, Message: "Can you send me your bank details today?"}
	msg.SetFwdFrom(tg.MessageFwdHeader{Imported: true, FromName: "Ann"})
	var buf bin.Buffer
	require.NoError(t, msg.Encode(&buf))
	require.NoError(t, f.Store.UpsertMessageRawWithFormat(id, buf.Raw(), fmt.Sprintf("telegram_tl_layer_%d", tg.Layer)))

	result := list(t, f, loops.Options{})
	require.Len(t, result.Loops, 1)
	assert.Equal(t, id, result.Loops[0].Anchor.ID)
}

func TestListIgnoresForwardedTelegramQuestions(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	const forwarded = `{"forwarded_from":"Channel"}`
	incoming := addChatQuestion(t, f, "incoming", false, forwarded)
	outgoing := addChatQuestion(t, f, "outgoing", true, forwarded)
	direct := addChatQuestion(t, f, "direct", false, "{}")

	result := list(t, f, loops.Options{})
	require.Len(result.Loops, 1)
	assert.Equal(t, direct, result.Loops[0].Anchor.ID)

	const body = "Can you send me your bank details today?"
	for _, id := range []int64{incoming, outgoing, direct} {
		require.NoError(f.Store.SaveCommitmentReads(t.Context(), []peoplesweep.CommitmentRead{{
			MessageID: id, BodySHA256: store.CommitmentBodyHash(body),
			Promises: []peoplesweep.CommitmentPromise{{Summary: "Synthetic", Quote: body}},
		}}))
	}
	result = list(t, f, loops.Options{})
	require.Len(result.Commitments, 1, "forwarded words are not the sender's promise")
	assert.Equal(t, direct, result.Commitments[0].MessageID)
}

func TestListCacheReusesDetectionUntilReply(t *testing.T) {
	f := storetest.New(t)
	f.PersistEmail(storetest.EmailSpec{Thread: "lunch", From: me, To: []string{alex}, Body: "Are you free for lunch?", SentAt: ago(5 * day)})
	require.NoError(t, loops.Warm(t.Context(), f.Store, 0))
	st := &countingStore{Store: f.Store}
	snapshot := serverSnapshot(t, f.Store)
	opts := loops.Options{Cache: &loops.Cache{}}
	first, err := loops.List(t.Context(), st, opts, now)
	require.NoError(t, err)
	require.Len(t, first.Loops, 1)
	again, err := loops.List(t.Context(), st, opts, now)
	require.NoError(t, err)
	assert.Equal(t, first, again)
	if serverSnapshot(t, f.Store) == snapshot {
		require.Equal(t, 1, st.scans)
	}
	f.PersistEmail(storetest.EmailSpec{Thread: "lunch", From: alex, To: []string{me}, Body: "Friday works for me.", SentAt: ago(day)})
	after, err := loops.List(t.Context(), st, opts, now)
	require.NoError(t, err)
	assert.Empty(t, after.Loops)
}

func TestListCacheRechecksSnoozesAndGrace(t *testing.T) {
	f := storetest.New(t)
	old := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you approve the contract?", SentAt: ago(5 * day)})
	fresh := f.PersistEmail(storetest.EmailSpec{From: alex, To: []string{me}, Body: "Can you send the report?", SentAt: ago(time.Hour)})
	require.NoError(t, loops.Warm(t.Context(), f.Store, 0))
	_, err := loops.Snooze(t.Context(), f.Store, old, nil, now.Add(2*day), now)
	require.NoError(t, err)
	st := &countingStore{Store: f.Store}
	snapshot := serverSnapshot(t, f.Store)
	opts := loops.Options{Cache: &loops.Cache{}}
	before, err := loops.List(t.Context(), st, opts, now)
	require.NoError(t, err)
	assert.Empty(t, before.Loops)
	after, err := loops.List(t.Context(), st, opts, now.Add(day))
	require.NoError(t, err)
	require.Len(t, after.Loops, 1)
	assert.Equal(t, fresh, after.Loops[0].Anchor.ID)
	after, err = loops.List(t.Context(), st, opts, now.Add(3*day))
	require.NoError(t, err)
	require.Len(t, after.Loops, 1)
	assert.Equal(t, old, after.Loops[0].Anchor.ID)
	if serverSnapshot(t, f.Store) == snapshot {
		require.Equal(t, 1, st.scans)
	}
}

func TestListCacheSkipsIncompleteScan(t *testing.T) {
	f := storetest.New(t)
	f.PersistChatQuestion("whatsapp", ago(5*day), "")
	st := &countingStore{Store: f.Store}
	opts := loops.Options{Cache: &loops.Cache{}}
	restore := loops.OverrideListEvidenceBudgetForTest(0)
	first, err := loops.List(t.Context(), st, opts, now)
	restore()
	require.NoError(t, err)
	require.True(t, first.CoverageIncomplete)
	again, err := loops.List(t.Context(), st, opts, now)
	require.NoError(t, err)
	require.Len(t, again.Loops, 1)
	assert.Equal(t, 2, st.scans)
}
