package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"iter"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/kataevidence"
	"go.kenn.io/msgvault/internal/kataissues"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/katatest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/textutil"
)

func TestLoopAgendaUnavailableWithoutAgenda(t *testing.T) {
	f := storetest.New(t)
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Logger: testLogger()})
	for _, path := range []string{"/api/v1/loops/1/agenda", "/api/v1/loops/commitments/c1/agenda"} {
		t.Run(path, func(t *testing.T) {
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, request)
			assert.Equal(t, http.StatusServiceUnavailable, response.Code)
			assert.JSONEq(t, `{"error":"kata_unavailable","message":"Kata issues are unavailable"}`, response.Body.String())
		})
	}
}

func TestLoopAgendaFilesReplyAndReplays(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	id := f.PersistEmail(storetest.EmailSpec{Thread: "thread", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Contract", Body: "Can you send the contract?", SentAt: now.Add(-48 * time.Hour)})
	participant := f.EnsureParticipant("alex@example.test", "", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "https://vault.example.test")
	first, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	assert.False(t, first.Replayed)
	identity, err := f.Store.MessageIdentityContext(t.Context(), id)
	require.NoError(t, err)
	assert.Contains(t, first.Issue.Body, "Can you send the contract?")
	assert.Contains(t, first.Issue.Body, fmt.Sprintf("https://vault.example.test/messages/%d?source=%s", id, identity.Message))
	assert.Equal(t, "Reply to alex@example.test: Contract", first.Issue.Title)
	assert.Equal(t, "replies", first.Issue.Metadata["msgvault.list"])
	assert.Equal(t, person.VCardUID, first.Issue.Metadata["msgvault.person"])
	conversation, err := f.Store.MessageConversation(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, strconv.FormatInt(conversation.ConversationID, 10), first.Issue.Metadata["msgvault.conversation"])
	assert.NotContains(t, first.Issue.Metadata, "deadline_on")
	again, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	assert.True(t, again.Replayed)
	assert.Equal(t, first.Issue.UID, again.Issue.UID)
	apiServer := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, LoopAgenda: agenda, Logger: testLogger()})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/agenda", id), nil)
	response := httptest.NewRecorder()
	apiServer.Router().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var receipt LoopAgendaResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &receipt))
	assert.True(t, receipt.Replayed)
	assert.Equal(t, first.Issue.UID, receipt.Issue.UID)
	// Once the owner answers, the loop closes, and filing it again still returns its issue.
	f.PersistEmail(storetest.EmailSpec{Thread: "thread", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Subject: "Re: Contract", Body: "Attached.", SentAt: now.Add(-24 * time.Hour)})
	_, err = loops.Open(t.Context(), f.Store, id, now)
	require.ErrorIs(t, err, loops.ErrNotOpen)
	answered, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	assert.True(t, answered.Replayed)
	assert.Equal(t, first.Issue.UID, answered.Issue.UID)
}

func TestLoopAgendaFileSkipsAwaiting(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	waitingID := f.PersistEmail(storetest.EmailSpec{Thread: "waiting", From: storetest.OwnerAddress, To: []string{"other@example.test"}, Subject: "Question", Body: "Can you reply?", SentAt: now.Add(-96 * time.Hour)})
	participant := f.EnsureParticipant("other@example.test", "", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "https://vault.example.test")
	_, err = agenda.File(t.Context(), strconv.FormatInt(waitingID, 10), now)
	require.ErrorIs(t, err, loops.ErrNotOpen)
}

func TestLoopAgendaFilesPromise(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	quote := strings.Repeat("I will send the draft. ", 50) + "Due December 1."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "promise", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Subject: "Draft", Body: quote, SentAt: now.Add(-time.Hour)})
	participant := f.EnsureParticipant("alex@example.test", "", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "https://vault.example.test")
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{{ID: 12, PersonID: person.ID, AnchorMessageID: id, Quote: quote, Start: 0, End: int64(len([]rune(quote))), Summary: "Send the draft", Direction: "owed_by", PromisedAt: now.Add(-time.Hour), DueOn: new("2026-12-01")}}}
	result, err := agenda.File(t.Context(), "c12", now)
	require.NoError(t, err)
	assert.Contains(t, result.Issue.Body, quote[:1000])
	assert.Contains(t, result.Issue.Body, quote[1000:])
	assert.Contains(t, result.Issue.Body, fmt.Sprintf("https://vault.example.test/messages/%d", id))
	assert.Equal(t, "promises", result.Issue.Metadata["msgvault.list"])
	assert.Equal(t, "Promise: “"+textutil.TruncateRunes(quote, loopAgendaQuoteRunes)+"”", result.Issue.Title)
	assert.Equal(t, person.VCardUID, result.Issue.Metadata["msgvault.person"])
	conversation, err := f.Store.MessageConversation(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, strconv.FormatInt(conversation.ConversationID, 10), result.Issue.Metadata["msgvault.conversation"])
	assert.Equal(t, "2026-12-01", result.Issue.Metadata["deadline_on"])
}

func TestLoopAgendaFilesLaterLoopUnderOpenIssue(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	firstID := f.PersistEmail(storetest.EmailSpec{Thread: "thread", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "First", Body: "Can you send the draft?", SentAt: now.Add(-72 * time.Hour)})
	participant := f.EnsureParticipant("alex@example.test", "", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "http://localhost:8080")
	first, err := agenda.File(t.Context(), strconv.FormatInt(firstID, 10), now)
	require.NoError(t, err)
	f.PersistEmail(storetest.EmailSpec{Thread: "thread", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: "Here it is.", SentAt: now.Add(-60 * time.Hour)})
	laterID := f.PersistEmail(storetest.EmailSpec{Thread: "thread", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Follow up", Body: "Can you revise it?", SentAt: now.Add(-48 * time.Hour)})
	later, err := agenda.File(t.Context(), strconv.FormatInt(laterID, 10), now)
	require.NoError(t, err)
	assert.Equal(t, first.Issue.UID, agendaParent(t, native, server, later.Issue.UID))
}

func TestLoopAgendaRequiresLinkedPerson(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	id := f.PersistEmail(storetest.EmailSpec{Thread: "unlinked", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Request", Body: "Can you reply?", SentAt: now.Add(-48 * time.Hour)})
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "http://localhost:8080")
	apiServer := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, LoopAgenda: agenda, Logger: testLogger()})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/agenda", id), nil)
	response := httptest.NewRecorder()
	apiServer.Router().ServeHTTP(response, request)
	require.Equal(t, http.StatusConflict, response.Code)
	assert.JSONEq(t, `{"error":"person_required","message":"link the contact to a person first: alex@example.test"}`, response.Body.String())
	require.NoError(t, runAgenda(t, agenda, now))
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 100)
	require.NoError(t, err)
	assert.Empty(t, issues)
	participant := f.EnsureParticipant("alex@example.test", "", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	require.NoError(t, runAgenda(t, agenda, now))
	issues, _, err = client.OpenIssues(t.Context(), katatest.Project, 100)
	require.NoError(t, err)
	require.Len(t, issues, 1)
	assert.Equal(t, person.VCardUID, issues[0].Metadata["msgvault.person"])
}

func TestLoopAgendaRouteValidation(t *testing.T) {
	f := storetest.New(t)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, LoopAgenda: agenda, Logger: testLogger()})
	for _, tc := range []struct {
		path   string
		status int
		code   string
	}{
		{"/api/v1/loops/c12/agenda", http.StatusBadRequest, "invalid_request"},
		{"/api/v1/loops/0/agenda", http.StatusBadRequest, "invalid_request"},
		{"/api/v1/loops/999999/agenda", http.StatusNotFound, "loop_not_open"},
		{"/api/v1/loops/commitments/bad/agenda", http.StatusBadRequest, "invalid_request"},
		{"/api/v1/loops/commitments/c999999/agenda", http.StatusNotFound, "commitment_not_found"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, nil))
			assert.Equal(t, tc.status, response.Code)
			assert.Contains(t, response.Body.String(), tc.code)
		})
	}
}

type agendaTestArchive struct {
	loopAgendaArchive

	promises   []store.PersonCommitment
	incomplete bool
	// replacedAfter makes identity reads after the first n report another
	// message, as when a replacement reuses the archive row mid-filing.
	replacedAfter, identityReads int
	// onIdentity runs on each identity read, once per filing step.
	onIdentity func()
	// onScan runs as the scan of every open loop starts, with its context;
	// scanned counts the conversations that scan read.
	onScan  func(context.Context)
	scanned int
	// unreadable makes every promise read as gone from its message, as when
	// the message was emptied, while its saved key stays.
	unreadable bool
}

func (a *agendaTestArchive) LoopConversationsContext(ctx context.Context, q store.LoopQuery) iter.Seq2[store.LoopConversation, error] {
	return func(yield func(store.LoopConversation, error) bool) {
		every := q == store.LoopQuery{}
		if every && a.onScan != nil {
			a.onScan(ctx)
		}
		for conv, err := range a.loopAgendaArchive.LoopConversationsContext(ctx, q) {
			if every && err == nil {
				a.scanned++
			}
			if !yield(conv, err) {
				return
			}
		}
	}
}

func (a *agendaTestArchive) MessageIdentityContext(ctx context.Context, messageID int64) (store.MessageIdentity, error) {
	identity, err := a.loopAgendaArchive.MessageIdentityContext(ctx, messageID)
	a.identityReads++
	if a.onIdentity != nil {
		a.onIdentity()
	}
	if a.replacedAfter > 0 && a.identityReads > a.replacedAfter {
		identity.Message = strings.Repeat("f", 64)
	}
	return identity, err
}

// sourced gives a promise without a source key one of its own, as the store
// gives each promise its source message's key.
func sourced(c store.PersonCommitment) store.PersonCommitment {
	if c.SourceKey == "" {
		c.SourceKey = "source-" + strconv.FormatInt(c.ID, 10)
	}
	if c.State == "" {
		c.State = store.LoopStateOpen
	}
	return c
}

func (a *agendaTestArchive) PersonCommitmentFilingContext(_ context.Context, id int64, _ time.Time) (store.PersonCommitment, []string, error) {
	for _, c := range a.promises {
		if c.ID == id && !a.unreadable {
			c = sourced(c)
			return c, []string{c.SourceKey}, nil
		}
	}
	return store.PersonCommitment{}, nil, sql.ErrNoRows
}
func (a *agendaTestArchive) PersonCommitmentSavedKeysContext(_ context.Context, id int64) ([]string, error) {
	for _, c := range a.promises {
		if c.ID == id {
			return []string{sourced(c).SourceKey}, nil
		}
	}
	return nil, sql.ErrNoRows
}
func (a *agendaTestArchive) WalkOpenPersonCommitments(_ context.Context, _ time.Time, visit func(store.PersonCommitment) error) error {
	for _, c := range a.promises {
		if err := visit(sourced(c)); err != nil {
			return err
		}
	}
	return nil
}
func (a *agendaTestArchive) LoopMarksContext(ctx context.Context) (map[int64]store.LoopMark, error) {
	if a.incomplete {
		return nil, loops.ErrEvidenceIncomplete
	}
	return a.loopAgendaArchive.LoopMarksContext(ctx)
}

func TestLoopAgendaPromiseScopeAndOrder(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	firstAt := now.Add(-72 * time.Hour)
	body := "I will send the draft."
	const copyQuote = "I will send a copy."
	firstID := f.PersistEmail(storetest.EmailSpec{Thread: "scope", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body + " " + copyQuote, SentAt: firstAt})
	laterID := f.PersistEmail(storetest.EmailSpec{Thread: "scope", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you revise it?", SentAt: now.Add(-48 * time.Hour)})
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(p)
	require.NoError(t, err)
	promise := store.PersonCommitment{ID: 1, PersonID: person.ID, AnchorMessageID: firstID, Direction: "owed_by", Quote: body, Start: 0, End: int64(len(body)), Summary: "Send draft", PromisedAt: firstAt}
	// The same message holds a second, separately quoted promise.
	second := promise
	second.ID, second.Summary, second.Quote = 2, "Send copy", copyQuote
	second.Start, second.End = int64(len(body)+1), int64(len(body)+1+len(copyQuote))
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "http://localhost:8080")
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{promise, second}}
	require.NoError(t, runAgenda(t, agenda, now))
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 100)
	require.NoError(t, err)
	require.Len(t, issues, 3)
	// Filing by hand afterward finds each issue the scheduled pass filed.
	one, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	two, err := agenda.File(t.Context(), "c2", now)
	require.NoError(t, err)
	reply, err := agenda.File(t.Context(), strconv.FormatInt(laterID, 10), now)
	require.NoError(t, err)
	for _, filed := range []kataissues.Result{one, two, reply} {
		assert.True(t, filed.Replayed)
	}
	assert.NotEqual(t, one.Issue.UID, two.Issue.UID)
	assert.ElementsMatch(t, []string{one.Issue.UID, two.Issue.UID, reply.Issue.UID}, []string{issues[0].UID, issues[1].UID, issues[2].UID})
	assert.Empty(t, agendaParent(t, native, server, one.Issue.UID))
	assert.Empty(t, agendaParent(t, native, server, two.Issue.UID))
	assert.Equal(t, one.Issue.UID, agendaParent(t, native, server, reply.Issue.UID))
	// A promise after an earlier reply for the same person nests under it.
	replyID := f.PersistEmail(storetest.EmailSpec{Thread: "reply-first", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you send it?", SentAt: now.Add(-48 * time.Hour)})
	earlierReply, err := agenda.File(t.Context(), strconv.FormatInt(replyID, 10), now)
	require.NoError(t, err)
	lastID := f.PersistEmail(storetest.EmailSpec{Thread: "reply-first", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-time.Hour)})
	fourth := promise
	fourth.AnchorMessageID = lastID
	fourth.ID = 4
	fourth.PersonID = person.ID
	fourth.PromisedAt = now.Add(-time.Hour)
	archive, ok := agenda.archive.(*agendaTestArchive)
	require.True(t, ok)
	archive.promises = append(archive.promises, fourth)
	last, err := agenda.File(t.Context(), "c4", now)
	require.NoError(t, err)
	assert.Equal(t, earlierReply.Issue.UID, agendaParent(t, native, server, last.Issue.UID))
}

func TestLoopAgendaWaitingAndIncompleteScan(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "waiting", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: body, SentAt: now.Add(-time.Hour)})
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), p, new("Alex"))
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "http://localhost:8080")
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, incomplete: true, promises: []store.PersonCommitment{{ID: 1, PersonID: person.ID, AnchorMessageID: id, Direction: "owed_to", Quote: body, End: int64(len(body)), Summary: "Send it", PromisedAt: now.Add(-time.Hour)}}}
	t.Run("promises wait for a finished loop scan", func(t *testing.T) {
		more, err := agenda.Run(t.Context(), now)
		require.NoError(t, err)
		assert.True(t, more)
		client, err := connectKata(t.Context(), cfg)
		require.NoError(t, err)
		issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 100)
		require.NoError(t, err)
		assert.Empty(t, issues, "an earlier question the scan has not reached could parent the promise")
	})
	t.Run("waiting title and list", func(t *testing.T) {
		complete := NewLoopAgenda(cfg, f.Store, "http://localhost:8080")
		archive, ok := agenda.archive.(*agendaTestArchive)
		require.True(t, ok)
		copyArchive := *archive
		copyArchive.incomplete = false
		complete.archive = &copyArchive
		result, err := complete.File(t.Context(), "c1", now)
		require.NoError(t, err)
		assert.Equal(t, "Waiting on Alex: “I will send it.”", result.Issue.Title)
		assert.Equal(t, "waiting", result.Issue.Metadata["msgvault.list"])
	})
	t.Run("incomplete scan HTTP mapping", func(t *testing.T) {
		apiServer := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, LoopAgenda: agenda, Logger: testLogger()})
		response := httptest.NewRecorder()
		apiServer.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("/api/v1/loops/%d/agenda", id), nil))
		assert.Equal(t, http.StatusServiceUnavailable, response.Code)
		assert.Contains(t, response.Body.String(), "loop_scan_incomplete")
	})
}

func TestLoopAgendaRunSkipsChangedQuote(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "changed", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-time.Hour)})
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(p)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "http://localhost:8080")
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{{ID: 1, PersonID: person.ID, AnchorMessageID: id, Direction: "owed_by", Quote: body, End: int64(len(body)), Summary: "Send it", PromisedAt: now.Add(-time.Hour)}}}
	// The archived message is edited after the promise was found, so its quote no longer matches.
	editMessageBody(t, f, id, "I will send it soon.")
	require.NoError(t, runAgenda(t, agenda, now))
	_, err = agenda.File(t.Context(), "c1", now)
	require.ErrorIs(t, err, kataevidence.ErrChanged)
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 10)
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func editMessageBody(t *testing.T, f *storetest.Fixture, id int64, body string) {
	t.Helper()
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), body, id)
	require.NoError(t, err)
}

func TestLoopAgendaSkipsPersonWithoutStableIdentity(t *testing.T) {
	assert.True(t, loopAgendaSkips(fmt.Errorf("lookup: %w", personagenda.ErrPersonIdentity)))
}

func TestLoopAgendaReplayBeforeCitationValidation(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "retry", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-time.Hour)})
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(p)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	archive := &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{{ID: 1, PersonID: person.ID, AnchorMessageID: id, Quote: body, End: int64(len(body)), Summary: "Send it", Direction: "owed_by", PromisedAt: now.Add(-time.Hour)}}}
	agenda.archive = archive
	first, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	// After the archived message is edited, the citation no longer validates, but the issue already exists.
	editMessageBody(t, f, id, "I will send it soon.")
	replay, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	assert.True(t, replay.Replayed)
	assert.Equal(t, first.Issue.UID, replay.Issue.UID)
	// Once the message no longer reads as a promise at all, its saved key
	// still finds the issue.
	archive.unreadable = true
	replay, err = agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	assert.True(t, replay.Replayed)
	assert.Equal(t, first.Issue.UID, replay.Issue.UID)
	// A promise never filed still reports that it is gone.
	archive.promises = append(archive.promises, store.PersonCommitment{ID: 2, PersonID: person.ID, AnchorMessageID: id, Quote: body, End: int64(len(body)), Direction: "owed_by"})
	_, err = agenda.File(t.Context(), "c2", now)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestLoopAgendaPromiseReplayAfterPersonMerge(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "merge", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-time.Hour)})
	markPromiseSent(t, f, id)
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	absorbed, _, err := f.Store.CreatePersonFromParticipant(p)
	require.NoError(t, err)
	p2 := f.EnsureParticipant("sam@example.test", "Sam", "example.test")
	survivor, _, err := f.Store.CreatePersonFromParticipant(p2)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	promise := store.PersonCommitment{ID: 1, PersonID: absorbed.ID, AnchorMessageID: id, Quote: body, End: int64(len(body)), Summary: "Send it", Direction: "owed_by", PromisedAt: now.Add(-time.Hour)}
	promise.SourceKey = promiseSourceKey(t, f, absorbed.ID, promise, now)
	archive := &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{promise}}
	agenda.archive = archive
	first, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	_, err = f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: survivor.ID, AbsorbedID: absorbed.ID, ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision, IdempotencyKey: "agenda-merge", Actor: "test"})
	require.NoError(t, err)
	// Discovery finds the promise again for the surviving contact, which saves
	// it as a new row; its key comes from that contact's own discovery window.
	rediscovered := promise
	rediscovered.ID, rediscovered.PersonID = 2, survivor.ID
	rediscovered.SourceKey = promiseSourceKey(t, f, survivor.ID, rediscovered, now)
	archive.promises = []store.PersonCommitment{rediscovered}
	require.NoError(t, runAgenda(t, agenda, now))
	replay, err := agenda.File(t.Context(), "c2", now)
	require.NoError(t, err)
	assert.True(t, replay.Replayed)
	assert.Equal(t, first.Issue.UID, replay.Issue.UID)
}

func TestLoopAgendaPromiseKeyFollowsSource(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	first := f.PersistEmail(storetest.EmailSpec{Thread: "source-key", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-2 * time.Hour)})
	markPromiseSent(t, f, first)
	p := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(p)
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	promise := store.PersonCommitment{ID: 1, PersonID: person.ID, AnchorMessageID: first, Quote: body, End: int64(len(body)), Summary: "Send it", Direction: "owed_by", PromisedAt: now.Add(-2 * time.Hour)}
	promise.SourceKey = promiseSourceKey(t, f, person.ID, promise, now)
	archive := &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{promise}}
	agenda.archive = archive
	filed, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	// Editing the message moves the quote; the promise keeps its key and its issue.
	editMessageBody(t, f, first, "Hi. "+body)
	archive.promises[0].Start, archive.promises[0].End = 4, int64(4+len(body))
	archive.promises[0].SourceKey = promiseSourceKey(t, f, person.ID, archive.promises[0], now)
	assert.Equal(t, promise.SourceKey, archive.promises[0].SourceKey)
	reused, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	assert.True(t, reused.Replayed)
	assert.Equal(t, filed.Issue.UID, reused.Issue.UID)
	// New wording at the original position, after another edit, is a new promise.
	const reworded = "I will mail it."
	editMessageBody(t, f, first, reworded)
	replaced := promise
	replaced.ID, replaced.Quote = 2, reworded
	replaced.SourceKey = promiseSourceKey(t, f, person.ID, replaced, now)
	archive.promises = append(archive.promises, replaced)
	fresh, err := agenda.File(t.Context(), "c2", now)
	require.NoError(t, err)
	assert.False(t, fresh.Replayed)
	assert.NotEqual(t, filed.Issue.UID, fresh.Issue.UID)
}

// markPromiseSent gives an owner-authored email the Sent label that promise
// extraction requires before it counts the message as the owner's own words.
func markPromiseSent(t *testing.T, f *storetest.Fixture, id int64) {
	t.Helper()
	label, err := f.Store.EnsureLabel(t.Context(), f.Source.ID, "SENT", "SENT", "system")
	require.NoError(t, err)
	require.NoError(t, f.Store.AddMessageLabels(t.Context(), id, []int64{label}))
}

// promiseSourceKey computes a promise's key the way the store does, from the
// source promise discovery reads for its message.
func promiseSourceKey(t *testing.T, f *storetest.Fixture, personID int64, c store.PersonCommitment, now time.Time) string {
	t.Helper()
	cfg := peoplesweep.Config{}
	cfg.ApplyDefaults()
	cfg.Commitments.Enabled = true
	profile := peoplesweep.ProviderProfile{AllowSensitive: true, AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText}}
	window, err := f.Store.LoadPersonCommitmentWindow(t.Context(), personID, profile, cfg.Commitments, now)
	require.NoError(t, err)
	for _, source := range window.Sources {
		if source.MessageID == c.AnchorMessageID {
			require.True(t, source.MatchesQuote(c.Quote, c.Start, c.End))
			output, err := json.Marshal(map[string]any{"promises": []map[string]any{{"source_id": source.ID, "direction": source.Direction, "quote": c.Quote, "start": c.Start, "end": c.End, "summary": c.Summary, "due_on": nil, "due_phrase": nil}}})
			require.NoError(t, err)
			parsed, err := peoplesweep.ParseCommitments(output, window)
			require.NoError(t, err)
			require.Len(t, parsed.Promises, 1)
			return peoplesweep.CommitmentSourceKey(personID, parsed.Promises[0].TargetKey, source, c.Quote, source.ContentSHA256, c.Start, c.End)
		}
	}
	require.Failf(t, "no promise source", "message %d", c.AnchorMessageID)
	return ""
}

func TestLoopAgendaReusedRowIDsFileNewIssues(t *testing.T) {
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL sequences never reuse a deleted row's ID")
	}
	now := time.Now().UTC()
	first := f.PersistEmail(storetest.EmailSpec{Thread: "removed", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you send it?", SentAt: now.Add(-72 * time.Hour)})
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "", "example.test"))
	require.NoError(t, err)
	conversation, err := f.Store.MessageConversation(t.Context(), first)
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	filed, err := agenda.File(t.Context(), strconv.FormatInt(first, 10), now)
	require.NoError(t, err)
	// Removing the newest conversation frees its row IDs, and SQLite gives them to the next import.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM conversations WHERE id = ?`), conversation.ConversationID)
	require.NoError(t, err)
	second := f.PersistEmail(storetest.EmailSpec{Thread: "imported", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "Can you review it?", SentAt: now.Add(-48 * time.Hour)})
	require.Equal(t, first, second)
	reused, err := f.Store.MessageConversation(t.Context(), second)
	require.NoError(t, err)
	require.Equal(t, conversation.ConversationID, reused.ConversationID)
	fresh, err := agenda.File(t.Context(), strconv.FormatInt(second, 10), now)
	require.NoError(t, err)
	assert.False(t, fresh.Replayed)
	assert.NotEqual(t, filed.Issue.UID, fresh.Issue.UID)
	assert.Empty(t, agendaParent(t, native, kata, fresh.Issue.UID))
}

func TestLoopAgendaClosedPromiseKeepsItsIssue(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	body := "I will send it."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "closed", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: body, SentAt: now.Add(-time.Hour)})
	person, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	promise := store.PersonCommitment{ID: 1, PersonID: person.ID, AnchorMessageID: id, Quote: body, End: int64(len(body)), Summary: "Send it", Direction: "owed_by", PromisedAt: now.Add(-time.Hour)}
	const call = "I will call you."
	unfiled := promise
	unfiled.ID, unfiled.State, unfiled.Summary, unfiled.Quote, unfiled.End = 2, store.LoopStateDone, "Call", call, int64(len(call))
	unfiled.AnchorMessageID = f.PersistEmail(storetest.EmailSpec{Thread: "closed-call", From: storetest.OwnerAddress, To: []string{"alex@example.test"}, Body: call, SentAt: now.Add(-time.Hour)})
	archive := &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{promise, unfiled}}
	agenda.archive = archive
	filed, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	// Marking the promise done or snoozing it keeps returning its issue.
	for _, state := range []string{store.LoopStateDone, store.LoopStateSnoozed} {
		archive.promises[0].State = state
		again, err := agenda.File(t.Context(), "c1", now)
		require.NoError(t, err, state)
		assert.True(t, again.Replayed, state)
		assert.Equal(t, filed.Issue.UID, again.Issue.UID, state)
	}
	// A closed promise that was never filed files nothing.
	_, err = agenda.File(t.Context(), "c2", now)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// runAgenda runs one pass that has no history left to check.
func runAgenda(t *testing.T, agenda *LoopAgenda, now time.Time) error {
	t.Helper()
	more, err := agenda.Run(t.Context(), now)
	assert.False(t, more)
	return err
}

func agendaParent(t *testing.T, native katatest.Kata, server *httptest.Server, uid string) string {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("%s/api/v1/projects/%d/issues/%s", server.URL, native.ProjectID, uid), nil)
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer "+katatest.Token)
	response, err := server.Client().Do(request)
	require.NoError(t, err)
	defer func() { assert.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode)
	var body struct {
		Parent *struct {
			UID string `json:"uid"`
		} `json:"parent"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
	if body.Parent == nil {
		return ""
	}
	return body.Parent.UID
}

func TestLoopAgendaRefusesReplacedSource(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	id := f.PersistEmail(storetest.EmailSpec{Thread: "replaced", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Request", Body: "Can you send it?", SentAt: now.Add(-48 * time.Hour)})
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "")
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, replacedAfter: 1}
	_, err = agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.ErrorIs(t, err, kataevidence.ErrChanged)
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 10)
	require.NoError(t, err)
	assert.Empty(t, issues)
}

func TestLoopAgendaRunContinuesPastEvidenceBudget(t *testing.T) {
	t.Cleanup(loops.OverrideListEvidenceBudgetForTest(1))
	f := storetest.New(t)
	now := time.Now().UTC()
	for i, thread := range []string{"first", "second"} {
		f.PersistEmail(storetest.EmailSpec{Thread: thread, From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: thread, Body: "Can you send it?", SentAt: now.Add(-time.Duration(72-i) * time.Hour)})
	}
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "")
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	// The first pass checks one uncached message and asks for another pass
	// without filing; the second checks the other message, then files both.
	for _, pass := range []struct {
		more  bool
		filed int
	}{{true, 0}, {false, 2}} {
		more, err := agenda.Run(t.Context(), now)
		require.NoError(t, err)
		assert.Equal(t, pass.more, more)
		issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 10)
		require.NoError(t, err)
		assert.Len(t, issues, pass.filed)
	}
}

// A source link reveals nothing about a message the caller cannot read: an
// agent outside the message's source gets the answer a missing message gets,
// while the owner still learns that a link's message was replaced.
func TestMessageSourceLinkChecksAccessFirst(t *testing.T) {
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{Thread: "private", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Private", Body: "Synthetic body.", SentAt: time.Now().UTC().Add(-time.Hour)})
	identity, err := f.Store.MessageIdentityContext(t.Context(), id)
	require.NoError(t, err)
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: f.Store, Logger: testLogger()})
	t.Cleanup(srv.agentGrants.Close)
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: other.ID, Type: other.SourceType, Identifier: other.Identifier}}, time.Time{})
	require.NoError(t, err)
	get := func(path, header, secret string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		request.Header.Set(header, secret)
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		return response
	}
	// A grant on the message's own account that reads only another sender
	// cannot tell the message apart from a missing one either.
	_, senderToken, _, err := srv.agentGrants.Issue("sender", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: f.Source.ID, Type: f.Source.SourceType, Identifier: f.Source.Identifier, IncomingSenderKeys: []string{"other@example.test"}}}, time.Time{})
	require.NoError(t, err)
	missing := get("/api/v1/messages/999999?source="+identity.Message, apiprotocol.AgentTokenHeader, token)
	require.Equal(t, http.StatusNotFound, missing.Code, missing.Body.String())
	for _, secret := range []string{token, senderToken} {
		for _, source := range []string{identity.Message, strings.Repeat("0", 64)} {
			forbidden := get(fmt.Sprintf("/api/v1/messages/%d?source=%s", id, source), apiprotocol.AgentTokenHeader, secret)
			assert.Equal(t, missing.Code, forbidden.Code)
			assert.JSONEq(t, missing.Body.String(), forbidden.Body.String())
		}
	}
	replaced := get(fmt.Sprintf("/api/v1/messages/%d?source=%s", id, strings.Repeat("0", 64)), "X-Api-Key", "owner")
	assert.Equal(t, http.StatusNotFound, replaced.Code)
	assert.Contains(t, replaced.Body.String(), "no longer in the archive")
	current := get(fmt.Sprintf("/api/v1/messages/%d?source=%s", id, identity.Message), "X-Api-Key", "owner")
	assert.Equal(t, http.StatusOK, current.Code, current.Body.String())
}

// A pass that stops early resumes after the last obligation it reached, so
// rechecking issues filed earlier cannot hold later obligations back.
func TestLoopAgendaRunResumesAfterStoppedPass(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	for i, thread := range []string{"first", "second", "third"} {
		f.PersistEmail(storetest.EmailSpec{Thread: thread, From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: thread, Body: "Can you send it?", SentAt: now.Add(-time.Duration(72-i) * time.Hour)})
	}
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "")
	archive := &agendaTestArchive{loopAgendaArchive: f.Store}
	agenda.archive = archive
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	titles := func() []string {
		t.Helper()
		issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 10)
		require.NoError(t, err)
		var got []string
		for _, issue := range issues {
			got = append(got, issue.Title)
		}
		slices.Sort(got)
		return got
	}
	// Each of the first two passes yields after its first item, as a pass
	// does when the scheduler asks it to or its time runs out.
	for _, want := range [][]string{{"Reply to alex@example.test: first"}, {"Reply to alex@example.test: first", "Reply to alex@example.test: second"}} {
		ctx, yield := jobctx.WithPreemption(t.Context())
		archive.onIdentity = yield
		more, err := agenda.Run(ctx, now)
		require.NoError(t, err)
		assert.False(t, more)
		assert.Equal(t, want, titles())
	}
	archive.onIdentity = nil
	require.NoError(t, runAgenda(t, agenda, now))
	assert.Equal(t, []string{"Reply to alex@example.test: first", "Reply to alex@example.test: second", "Reply to alex@example.test: third"}, titles())
}

// A pass asked to yield while it scans for open loops stops scanning at once,
// and the next pass files what the stopped one had not reached.
func TestLoopAgendaRunYieldsDuringScan(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	for i, thread := range []string{"first", "second"} {
		f.PersistEmail(storetest.EmailSpec{Thread: thread, From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: thread, Body: "Can you send it?", SentAt: now.Add(-time.Duration(72-i) * time.Hour)})
	}
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	cfg := config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}
	agenda := NewLoopAgenda(cfg, f.Store, "")
	ctx, yield := jobctx.WithPreemption(t.Context())
	archive := &agendaTestArchive{loopAgendaArchive: f.Store, onScan: func(scan context.Context) {
		yield()
		select {
		case <-scan.Done():
		case <-t.Context().Done():
		}
	}}
	agenda.archive = archive
	more, err := agenda.Run(ctx, now)
	require.NoError(t, err)
	assert.False(t, more)
	assert.Zero(t, archive.scanned, "the scan stops before reading any conversation")
	archive.onScan = nil
	require.NoError(t, runAgenda(t, agenda, now))
	assert.Equal(t, 2, archive.scanned)
	client, err := connectKata(t.Context(), cfg)
	require.NoError(t, err)
	issues, _, err := client.OpenIssues(t.Context(), katatest.Project, 10)
	require.NoError(t, err)
	assert.Len(t, issues, 2)
}

// A replacement that reuses a linked message's row while the message is read
// never shows through the link.
func TestMessageSourceLinkRechecksAfterRead(t *testing.T) {
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{Thread: "linked", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Original", Body: "Synthetic body.", SentAt: time.Now().UTC().Add(-time.Hour)})
	identity, err := f.Store.MessageIdentityContext(t.Context(), id)
	require.NoError(t, err)
	engine := &querytest.MockEngine{GetMessageFunc: func(ctx context.Context, messageID int64) (*query.MessageDetail, error) {
		// The row now holds a later arrival, as when deletion and import reuse it.
		_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), time.Now().UTC().Add(time.Hour), messageID)
		require.NoError(t, err)
		return &query.MessageDetail{ID: messageID, SourceID: f.Source.ID, Subject: "Replacement"}, nil
	}}
	srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Engine: engine, Logger: testLogger()})
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d?source=%s", id, identity.Message), nil))
	assert.Equal(t, http.StatusNotFound, response.Code)
	assert.Contains(t, response.Body.String(), "no longer in the archive")
	assert.NotContains(t, response.Body.String(), "Replacement")
}

// Renaming or merging the source of a filed reply keeps the identity it was
// filed under, so filing again returns its issue.
func TestLoopAgendaReplyIdentitySurvivesSourceMerge(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	id := f.PersistEmail(storetest.EmailSpec{Thread: "merged", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Contract", Body: "Can you send the contract?", SentAt: now.Add(-48 * time.Hour)})
	_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	filed, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	require.NoError(t, f.Store.UpdateSourceIdentifier(t.Context(), f.Source.ID, "renamed@example.test"))

	into, err := f.Store.GetOrCreateSource(f.Source.SourceType, "merged@example.test")
	require.NoError(t, err)
	require.NoError(t, f.Store.AddAccountIdentity(into.ID, storetest.OwnerAddress, "manual"))
	_, err = f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: f.Source.ID, IntoSourceID: into.ID})
	require.NoError(t, err)

	again, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	assert.True(t, again.Replayed)
	assert.Equal(t, filed.Issue.UID, again.Issue.UID)
}

// Merging an account into another that holds a copy of a filed reply hides
// the filed copy. The kept copy finds the issue filed before the merge, and a
// follow-up in the merged chat sits beneath it.
func TestLoopAgendaFindsIssuesAcrossMergedAccounts(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	from, err := f.Store.GetOrCreateSource("beeper", "history@example.test")
	require.NoError(t, err)
	into, err := f.Store.GetOrCreateSource("beeper", "live@example.test")
	require.NoError(t, err)
	sender := f.EnsureParticipant("alex@example.test", "Alex", "example.test")
	_, _, err = f.Store.CreatePersonFromParticipant(sender)
	require.NoError(t, err)
	owner := f.EnsureParticipant(storetest.OwnerAddress, "", "example.com")
	persist := func(source *store.Source, from int64, sourceMessageID, body string, sentAt time.Time) int64 {
		t.Helper()
		require.NoError(t, f.Store.AddAccountIdentity(source.ID, storetest.OwnerAddress, "manual"))
		conversation, err := f.Store.EnsureConversationWithType(source.ID, "!contract:example.test", "direct_chat", "Contract")
		require.NoError(t, err)
		for _, member := range []int64{owner, sender} {
			require.NoError(t, f.Store.EnsureConversationParticipant(conversation, member, "member"))
		}
		id, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conversation, SourceMessageID: sourceMessageID,
				MessageType: "beeper", SenderID: sql.NullInt64{Int64: from, Valid: true},
				SentAt: sql.NullTime{Time: sentAt, Valid: true},
			},
			BodyText: sql.NullString{String: body, Valid: true},
		})
		require.NoError(t, err)
		return id
	}
	filedCopy := persist(from, sender, "ask", "Can you send the contract?", now.Add(-48*time.Hour))
	keptCopy := persist(into, sender, "ask", "Can you send the contract?", now.Add(-48*time.Hour))
	native := katatest.New(t)
	kata := httptest.NewServer(native.Service.Handler())
	t.Cleanup(kata.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: kata.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	filed, err := agenda.File(t.Context(), strconv.FormatInt(filedCopy, 10), now)
	require.NoError(t, err)

	merged, err := f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
	require.NoError(t, err)
	require.Equal(t, int64(1), merged.DuplicatesHidden)
	again, err := agenda.File(t.Context(), strconv.FormatInt(keptCopy, 10), now)
	require.NoError(t, err)
	assert.True(t, again.Replayed)
	assert.Equal(t, filed.Issue.UID, again.Issue.UID)

	// The owner answers in the merged chat, and Alex then asks again.
	persist(into, owner, "answer", "Here is the contract.", now.Add(-36*time.Hour))
	followUp := persist(into, sender, "follow-up", "Can you send the invoice?", now.Add(-24*time.Hour))
	later, err := agenda.File(t.Context(), strconv.FormatInt(followUp, 10), now)
	require.NoError(t, err)
	assert.False(t, later.Replayed)
	assert.Equal(t, filed.Issue.UID, agendaParent(t, native, kata, later.Issue.UID))
}

// A message that holds both a promise and a question files one issue for
// each, side by side, even when its time has more than microsecond detail.
func TestLoopAgendaOneMessageObligationsStaySiblings(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC()
	sent := now.Add(-48 * time.Hour).Truncate(time.Second).Add(1500 * time.Nanosecond)
	const promise = "I will call Monday."
	id := f.PersistEmail(storetest.EmailSpec{Thread: "both", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Plans", Body: "Can you send it? " + promise, SentAt: sent})
	person, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("alex@example.test", "Alex", "example.test"))
	require.NoError(t, err)
	native := katatest.New(t)
	server := httptest.NewServer(native.Service.Handler())
	t.Cleanup(server.Close)
	agenda := NewLoopAgenda(config.TaskIntegrationConfig{Enabled: true, Endpoint: server.URL, APIKey: katatest.Token, DefaultProject: katatest.Project}, f.Store, "")
	start := int64(len("Can you send it? "))
	agenda.archive = &agendaTestArchive{loopAgendaArchive: f.Store, promises: []store.PersonCommitment{{ID: 1, PersonID: person.ID, AnchorMessageID: id,
		Quote: promise, Start: start, End: start + int64(len(promise)), Summary: "Call", Direction: "owed_to", PromisedAt: sent.Truncate(time.Microsecond)}}}
	waiting, err := agenda.File(t.Context(), "c1", now)
	require.NoError(t, err)
	reply, err := agenda.File(t.Context(), strconv.FormatInt(id, 10), now)
	require.NoError(t, err)
	assert.NotEqual(t, waiting.Issue.UID, reply.Issue.UID)
	assert.Empty(t, agendaParent(t, native, server, reply.Issue.UID))
}
