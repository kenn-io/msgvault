package api

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
)

type timelineAPIFixture struct {
	srv    *Server
	st     *store.Store
	reg    *agentgrant.Registry
	src1ID int64
	calID  int64
	msg1ID int64
	evtRef string
}

func newTimelineTestServer(t *testing.T) timelineAPIFixture {
	t.Helper()
	require := require.New(t)

	dbPath := filepath.Join(t.TempDir(), "timeline-api.db")
	st, err := store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchema())

	ctx := t.Context()
	src1, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src1.ID, "owner@example.test", "manual"))
	src2, err := st.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src2.ID, "other@example.test", "manual"))

	conv1, err := st.EnsureConversation(ctx, src1.ID, "conv-1", "Budget Q4")
	require.NoError(err)
	conv2, err := st.EnsureConversation(ctx, src2.ID, "conv-2", "Private Thread")
	require.NoError(err)

	owner, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(err)
	otherOwner, err := st.EnsureParticipant("other@example.test", "Other", "example.test")
	require.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(err)
	aliceTwo, err := st.EnsureParticipant("alice.south@example.test", "Alice", "example.test")
	require.NoError(err)
	bob, err := st.EnsureParticipant("bob@example.test", "Bob Secret", "example.test")
	require.NoError(err)

	_, _, err = st.CreatePersonFromParticipant(alice)
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipant(aliceTwo)
	require.NoError(err)

	sentAt := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	msg1ID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conv1,
		SourceID:        src1.ID,
		SourceMessageID: "api-tl-1",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
		Subject:         sql.NullString{String: "Budget Q4", Valid: true},
		Snippet:         sql.NullString{String: "Numbers look ready", Valid: true},
		SenderID:        sql.NullInt64{Int64: alice, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(msg1ID, "from", []int64{alice}, []string{"Alice"}))
	require.NoError(st.ReplaceMessageRecipients(msg1ID, "to", []int64{owner}, []string{"Owner"}))

	msg2ID, err := st.UpsertMessage(&store.Message{
		ConversationID:  conv2,
		SourceID:        src2.ID,
		SourceMessageID: "api-tl-2",
		MessageType:     "email",
		SentAt:          sql.NullTime{Time: sentAt.Add(time.Minute), Valid: true},
		Subject:         sql.NullString{String: "Private Thread", Valid: true},
		Snippet:         sql.NullString{String: "Top secret note", Valid: true},
		SenderID:        sql.NullInt64{Int64: bob, Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(msg2ID, "from", []int64{bob}, []string{"Bob Secret"}))
	require.NoError(st.ReplaceMessageRecipients(msg2ID, "to", []int64{otherOwner}, []string{"Other"}))

	// Archived calendar event on the same day.
	calSrc, err := st.GetOrCreateSource("gcal", "owner@example.test")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(ctx, calSrc.ID, `{"calendar_id":"owner@example.test","time_zone":"UTC"}`))
	evtStart := sentAt.Add(2 * time.Hour)
	evtEnd := evtStart.Add(30 * time.Minute)
	rawEvt := `{"id":"evt-api-1","status":"confirmed","start":{"dateTime":"` + evtStart.Format(time.RFC3339) + `"},"end":{"dateTime":"` + evtEnd.Format(time.RFC3339) + `"}}`
	evtID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calSrc.ID,
			SourceMessageID: "cal-api-1",
			MessageType:     "calendar_event",
			Subject:         sql.NullString{String: "Board Prep", Valid: true},
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "cal-api-1",
			ConversationType:     "calendar",
			Title:                "Board Prep",
		},
		RawMIME:   []byte(rawEvt),
		RawFormat: "gcal_json",
		Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
	})
	require.NoError(err)

	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(ctx)
	require.NoError(err)

	reg := agentgrant.NewRegistry()
	cfg := config.NewDefaultConfig()
	cfg.Server.APIKey = "owner-key"
	cfg.Data.DataDir = t.TempDir()
	srv := NewServerWithOptions(ServerOptions{
		Config:    cfg,
		Store:     st,
		Logger:    testLogger(),
		Scheduler: newMockScheduler(),
	})
	t.Cleanup(func() { shutdownLoopServer(t, srv) })
	srv.agentGrants = reg
	srv.clock = func() time.Time { return sentAt.Add(time.Hour) }
	return timelineAPIFixture{
		srv:    srv,
		st:     st,
		reg:    reg,
		src1ID: src1.ID,
		calID:  calSrc.ID,
		msg1ID: msg1ID,
		evtRef: "evt:" + strconv.FormatInt(evtID, 10),
	}
}

func TestTimelineFillsLoopEvidenceAfterBuildError(t *testing.T) {
	t.Parallel()
	fx := newTimelineTestServer(t)
	t.Cleanup(func() { shutdownLoopServer(t, fx.srv) })
	// Relationship timelines read loops before validating the history window.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?with=alice@example.test&date=invalid", nil)
	req.Header.Set("X-Api-Key", "owner-key")
	rec := httptest.NewRecorder()
	fx.srv.Router().ServeHTTP(rec, req)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())

	fx.srv.importWG.Wait()
	var saved int
	require.NoError(t, fx.st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence WHERE message_id = ? AND facts IS NOT NULL`, fx.msg1ID).Scan(&saved))
	assert.Equal(t, 1, saved)
}

func TestTimelineContinuesLoopEvidence(t *testing.T) { //nolint:paralleltest // overrides the package-wide evidence budget
	t.Cleanup(loops.OverrideListEvidenceBudgetForTest(0))
	fx := newTimelineTestServer(t)
	read := func(query string) timeline.Timeline {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?"+query, nil)
		req.Header.Set("X-Api-Key", "owner-key")
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var tl timeline.Timeline
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tl))
		return tl
	}
	const alice = "with=alice@example.test"
	require.True(t, read(alice).LoopsIncomplete)
	fx.srv.importWG.Wait()
	require.False(t, read(alice).LoopsIncomplete)

	// Bob's messages should still need preparation after viewing Alice.
	const day = "date=2026-10-22"
	require.True(t, read(day).LoopsIncomplete)
	fx.srv.importWG.Wait()
	assert.False(t, read(day).LoopsIncomplete)
}

func TestTimelineHTTPEndpoint(t *testing.T) {
	t.Parallel()
	fx := newTimelineTestServer(t)

	t.Run("owner JSON and Markdown include bursts and meetings", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil)
		req.Header.Set("X-Api-Key", "owner-key")
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal("no-store", rec.Header().Get("Cache-Control"))
		assert.Equal("nosniff", rec.Header().Get("X-Content-Type-Options"))
		assert.Contains(rec.Header().Get("Content-Type"), "application/json")

		var tl timeline.Timeline
		require.NoError(json.Unmarshal(rec.Body.Bytes(), &tl))
		assert.Equal(timeline.ModeDay, tl.Mode)
		require.Len(tl.Days, 1)
		assert.Len(tl.Days[0].Bursts, 2)
		assert.Len(tl.Days[0].Meetings, 1)
		assert.Contains(rec.Body.String(), "Numbers look ready")
		assert.Contains(rec.Body.String(), "Board Prep")

		mdReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22&format=markdown", nil)
		mdReq.Header.Set("X-Api-Key", "owner-key")
		mdRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(mdRec, mdReq)
		require.Equal(http.StatusOK, mdRec.Code, mdRec.Body.String())
		assert.Contains(mdRec.Header().Get("Content-Type"), "text/markdown")
		assert.Contains(mdRec.Body.String(), "Board Prep")
	})

	t.Run("ambiguous person returns 409 with candidates", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?with=Alice", nil)
		req.Header.Set("X-Api-Key", "owner-key")
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusConflict, rec.Code, rec.Body.String())
		var body TimelineAmbiguityResponse
		require.NoError(json.Unmarshal(rec.Body.Bytes(), &body))
		assert.Equal("ambiguous_reference", body.Error)
		assert.Len(body.Candidates, 2)
	})

	t.Run("invalid parameters return 400", func(t *testing.T) {
		assert := assert.New(t)
		for _, raw := range []string{
			"/api/v1/timeline?days=0",
			"/api/v1/timeline?date=2026-10-22&date=2026-10-23",
			"/api/v1/timeline?format=xml",
		} {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
			req.Header.Set("X-Api-Key", "owner-key")
			rec := httptest.NewRecorder()
			fx.srv.Router().ServeHTTP(rec, req)
			assert.Equal(http.StatusBadRequest, rec.Code, "path=%s body=%s", raw, rec.Body.String())
		}
	})

	t.Run("delegated message.read without calendar.event.read hides meetings and denies evt anchor and with", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		sources := []agentgrant.SourceRef{
			{ID: fx.src1ID, Type: "gmail", Identifier: "owner@example.test"},
			{ID: fx.calID, Type: "gcal", Identifier: "owner@example.test"},
		}
		_, secret, _, err := fx.reg.Issue("msg-only", []agentgrant.Permission{agentgrant.PermissionMessageRead}, sources, time.Time{})
		require.NoError(err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, secret)
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusOK, rec.Code, rec.Body.String())
		assert.Contains(rec.Body.String(), "Numbers look ready")
		assert.NotContains(rec.Body.String(), "Top secret note")
		assert.NotContains(rec.Body.String(), "Board Prep")

		var tl timeline.Timeline
		require.NoError(json.Unmarshal(rec.Body.Bytes(), &tl))
		assert.Contains(tl.OmittedSections, "meetings")
		assert.Contains(tl.OmittedSections, "upcoming")
		require.Len(tl.Days, 1)
		assert.Empty(tl.Days[0].Meetings)
		for _, open := range tl.Days[0].Bursts[0].Open {
			assert.Equal("get_message", open.Tool)
		}

		// Relationship mode is denied for delegated grants.
		withReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?with=alice@example.test", nil)
		withReq.Header.Set(apiprotocol.AgentTokenHeader, secret)
		withRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(withRec, withReq)
		assert.Equal(http.StatusForbidden, withRec.Code, withRec.Body.String())

		// Event anchor is denied without calendar.event.read.
		evtReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?around="+fx.evtRef, nil)
		evtReq.Header.Set(apiprotocol.AgentTokenHeader, secret)
		evtRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(evtRec, evtReq)
		assert.Equal(http.StatusForbidden, evtRec.Code, evtRec.Body.String())

		// Message anchor succeeds within granted source.
		msgReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?around=msg:"+strconv.FormatInt(fx.msg1ID, 10), nil)
		msgReq.Header.Set(apiprotocol.AgentTokenHeader, secret)
		msgRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(msgRec, msgReq)
		assert.Equal(http.StatusOK, msgRec.Code, msgRec.Body.String())
	})

	t.Run("delegated message.read plus calendar.event.read admits granted meetings and evt anchor", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		sources := []agentgrant.SourceRef{
			{ID: fx.src1ID, Type: "gmail", Identifier: "owner@example.test"},
			{ID: fx.calID, Type: "gcal", Identifier: "owner@example.test"},
		}
		_, secret, _, err := fx.reg.Issue("msg-and-cal", []agentgrant.Permission{
			agentgrant.PermissionMessageRead,
			agentgrant.PermissionCalendarEventRead,
		}, sources, time.Time{})
		require.NoError(err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, secret)
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusOK, rec.Code, rec.Body.String())
		var tl timeline.Timeline
		require.NoError(json.Unmarshal(rec.Body.Bytes(), &tl))
		require.Len(tl.Days, 1)
		require.Len(tl.Days[0].Meetings, 1)
		assert.Equal("Board Prep", tl.Days[0].Meetings[0].Meeting.Title.Text)
		require.NotEmpty(tl.Days[0].Meetings[0].Open)
		assert.Equal("get_meeting_record", tl.Days[0].Meetings[0].Open[0].Tool)

		evtReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?around="+fx.evtRef, nil)
		evtReq.Header.Set(apiprotocol.AgentTokenHeader, secret)
		evtRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(evtRec, evtReq)
		assert.Equal(http.StatusOK, evtRec.Code, evtRec.Body.String())
	})

	t.Run("delegated calendar.event.read alone is denied", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		sources := []agentgrant.SourceRef{{ID: fx.calID, Type: "gcal", Identifier: "owner@example.test"}}
		_, secret, _, err := fx.reg.Issue("cal-only", []agentgrant.Permission{agentgrant.PermissionCalendarEventRead}, sources, time.Time{})
		require.NoError(err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, secret)
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		assert.Equal(http.StatusForbidden, rec.Code, rec.Body.String())
	})

	t.Run("delegated timeline masks verification codes in messages and calendar events unless verification.read is granted", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		ctx := t.Context()
		day := time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC)

		owner, err := fx.st.EnsureParticipant("owner@example.test", "Owner", "example.test")
		require.NoError(err)
		authSender, err := fx.st.EnsureParticipant("security@example.test", "Security", "example.test")
		require.NoError(err)
		conv, err := fx.st.EnsureConversation(ctx, fx.src1ID, "conv-otp", "Your login code")
		require.NoError(err)
		otpMsgID, err := fx.st.UpsertMessage(&store.Message{
			ConversationID:  conv,
			SourceID:        fx.src1ID,
			SourceMessageID: "api-tl-otp",
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: day, Valid: true},
			Subject:         sql.NullString{String: "Your verification code is 482913", Valid: true},
			Snippet:         sql.NullString{String: "Use code 482913 to sign in", Valid: true},
			SenderID:        sql.NullInt64{Int64: authSender, Valid: true},
		})
		require.NoError(err)
		require.NoError(fx.st.UpsertMessageBody(otpMsgID, sql.NullString{String: "Your verification code is 482913", Valid: true}, sql.NullString{}))
		require.NoError(fx.st.ReplaceMessageRecipients(otpMsgID, "from", []int64{authSender}, []string{"Security"}))
		require.NoError(fx.st.ReplaceMessageRecipients(otpMsgID, "to", []int64{owner}, []string{"Owner"}))

		evtStart := day.Add(time.Hour)
		evtEnd := evtStart.Add(30 * time.Minute)
		rawEvt := `{"id":"evt-otp","status":"confirmed","start":{"dateTime":"` + evtStart.Format(time.RFC3339) + `"},"end":{"dateTime":"` + evtEnd.Format(time.RFC3339) + `"},"attendees":[{"email":"code@example.test","displayName":"Code 482913"}]}`
		otpEvtID, err := fx.st.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        fx.calID,
				SourceMessageID: "cal-otp",
				MessageType:     "calendar_event",
				Subject:         sql.NullString{String: "Your verification code is 482913", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "cal-otp",
				ConversationType:     "calendar",
				Title:                "Your verification code is 482913",
			},
			RawMIME:   []byte(rawEvt),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)
		require.NoError(fx.st.UpsertMessageBody(otpEvtID, sql.NullString{String: "Your verification code is 482913", Valid: true}, sql.NullString{}))

		projector, err := activity.NewProjector(fx.st, activity.Options{Timezone: "UTC"})
		require.NoError(err)
		_, err = projector.RunOnce(ctx)
		require.NoError(err)

		sources := []agentgrant.SourceRef{
			{ID: fx.src1ID, Type: "gmail", Identifier: "owner@example.test"},
			{ID: fx.calID, Type: "gcal", Identifier: "owner@example.test"},
		}
		_, maskedSecret, _, err := fx.reg.Issue("no-verif", []agentgrant.Permission{
			agentgrant.PermissionMessageRead,
			agentgrant.PermissionCalendarEventRead,
		}, sources, time.Time{})
		require.NoError(err)

		for _, path := range []string{
			"/api/v1/timeline?date=2026-10-23",
			"/api/v1/timeline?date=2026-10-23&format=markdown",
		} {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
			req.Header.Set(apiprotocol.AgentTokenHeader, maskedSecret)
			rec := httptest.NewRecorder()
			fx.srv.Router().ServeHTTP(rec, req)
			require.Equal(http.StatusOK, rec.Code, rec.Body.String())
			assert.NotContains(rec.Body.String(), "482913", "path=%s", path)
			assert.Contains(rec.Body.String(), "[verification content masked]", "path=%s", path)
		}

		_, revealSecret, _, err := fx.reg.Issue("with-verif", []agentgrant.Permission{
			agentgrant.PermissionMessageRead,
			agentgrant.PermissionCalendarEventRead,
			agentgrant.PermissionVerificationRead,
		}, sources, time.Time{})
		require.NoError(err)
		revealReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/timeline?date=2026-10-23", nil)
		revealReq.Header.Set(apiprotocol.AgentTokenHeader, revealSecret)
		revealRec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(revealRec, revealReq)
		require.Equal(http.StatusOK, revealRec.Code, revealRec.Body.String())
		assert.Contains(revealRec.Body.String(), "482913")
	})

	t.Run("series anchor without occurrence key returns 400 with occurrence guidance", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		seriesStart := time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)
		rawSeries := fmt.Sprintf(`{"id":"evt-api-series","status":"confirmed","start":{"dateTime":%q,"timeZone":"UTC"},"end":{"dateTime":%q,"timeZone":"UTC"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=4"]}`,
			seriesStart.Format(time.RFC3339), seriesStart.Add(30*time.Minute).Format(time.RFC3339))
		seriesID, err := fx.st.PersistMessage(&store.MessagePersistData{
			Message: &store.Message{
				SourceID:        fx.calID,
				SourceMessageID: "cal-api-series",
				MessageType:     "calendar_event",
				SentAt:          sql.NullTime{Time: seriesStart, Valid: true},
				Subject:         sql.NullString{String: "Weekly Staff", Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: "cal-api-series",
				ConversationType:     "calendar",
				Title:                "Weekly Staff",
			},
			RawMIME:   []byte(rawSeries),
			RawFormat: "gcal_json",
			Metadata:  &sql.NullString{String: `{"calendar_id":"owner@example.test"}`, Valid: true},
		})
		require.NoError(err)

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?around=evt:"+strconv.FormatInt(seriesID, 10), nil)
		req.Header.Set("X-Api-Key", "owner-key")
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(rec.Body.String(), store.ErrMeetingOccurrenceRequired.Error())
	})

	t.Run("owner timeline stays read-only while operationGate is held", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		ctx := t.Context()
		// Earlier requests can still be saving evidence in the background.
		// Use a separate archive and server before blocking this request's writes.
		fx := newTimelineTestServer(t)
		fx.srv.operationGate = busyOperationGate{}

		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil)
		req.Header.Set("X-Api-Key", "owner-key")
		rec := httptest.NewRecorder()
		fx.srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusOK, rec.Code, rec.Body.String())

		fx.srv.importWG.Wait()
		var cached int
		require.NoError(fx.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&cached))
		assert.Equal(0, cached, "timeline GET must not write loop evidence while operationGate is busy")
	})
}

type busyOperationGate struct{}

func (busyOperationGate) BeginWork() (func(), bool)                       { return nil, false }
func (busyOperationGate) BeginWorkContext(context.Context) (func(), bool) { return nil, false }

func TestTimelineReadQueuesProjection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		setup  func(*testing.T, *storetest.Fixture)
	}{
		{"rebuild refused", http.StatusServiceUnavailable, func(t *testing.T, f *storetest.Fixture) {
			t.Helper()
			_, err := f.Store.ClaimActivityTimezoneTransitionContext(t.Context(), "America/New_York")
			require.NoError(t, err)
		}},
		{"pending", http.StatusOK, func(t *testing.T, f *storetest.Fixture) {
			t.Helper()
			projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
			require.NoError(t, err)
			_, err = projector.RunOnce(t.Context())
			require.NoError(t, err)
			f.NewMessage().WithSourceMessageID("imported").WithSentAt(time.Now()).Create(t, f.Store)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			tc.setup(t, f)
			sched := newMockScheduler()
			cfg := config.NewDefaultConfig()
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: f.Store, Scheduler: sched, Logger: testLogger()})
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline", nil))
			assert.Equal(t, tc.status, rec.Code, rec.Body.String())
			assert.Equal(t, []string{ActivityProjectionJob}, sched.startedJobs)
		})
	}
}

func TestTimelineDuringFirstIndex(t *testing.T) {
	f := storetest.New(t)
	day := time.Date(2024, 2, 1, 12, 0, 0, 0, time.UTC)
	for _, date := range []time.Time{day, day.AddDate(0, 0, 1)} {
		f.PersistEmail(storetest.EmailSpec{From: "sender@example.test", To: []string{storetest.OwnerAddress}, Body: "Receipt.", SentAt: date})
	}
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipant(sender)
	require.NoError(t, err)
	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC", BatchSize: 1, MaxBatches: 1})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.ErrorIs(t, err, activity.ErrWorkRemaining)

	sched := newMockScheduler()
	srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: sched, Logger: testLogger()})
	t.Cleanup(func() { shutdownLoopServer(t, srv) })
	for _, query := range []string{"?date=2024-02-01", "", "?with=sender@example.test"} {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline"+query, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var tl timeline.Timeline
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tl))
		assert.True(t, tl.ActivityUninitialized)
		assert.True(t, tl.ActivityPending)
		switch query {
		case "":
			require.Len(t, tl.History, 1)
			assert.Equal(t, day.Format(time.DateOnly), tl.History[0].Time.Format(time.DateOnly))
		case "?with=sender@example.test":
			require.NotNil(t, tl.Person)
			assert.Positive(t, tl.Person.PersonID)
			assert.Zero(t, tl.Person.InteractionCount)
			assert.Nil(t, tl.Person.LastContactAt)
			assert.Empty(t, tl.Person.CadenceStatus)
		default:
			assert.Empty(t, tl.History)
			require.Len(t, tl.Days, 1)
			assert.NotEmpty(t, tl.Days[0].Bursts)
		}
	}
	assert.Contains(t, sched.startedJobs, ActivityProjectionJob)
}

func TestFillsUncheckedMailWithCompleteCoverage(t *testing.T) {
	for _, endpoint := range []string{"loops", "timeline"} {
		t.Run(endpoint, func(t *testing.T) {
			f := storetest.New(t)
			f.PersistEmail(storetest.EmailSpec{From: "no-reply@example.test", To: []string{storetest.OwnerAddress}, Body: "Receipt.", SentAt: time.Now().Add(-48 * time.Hour)})
			srv := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
			t.Cleanup(func() { shutdownLoopServer(t, srv) })
			if endpoint == "loops" {
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops", nil))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
				var list LoopListResponse
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
				assert.False(t, list.CoverageIncomplete)
			} else {
				projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
				require.NoError(t, err)
				_, err = projector.RunOnce(t.Context())
				require.NoError(t, err)
				rec := httptest.NewRecorder()
				srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline", nil))
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
				var tl timeline.Timeline
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tl))
				assert.False(t, tl.LoopsIncomplete)
			}
			srv.importWG.Wait()
			result, err := loops.List(t.Context(), f.Store, loops.Options{}, time.Now())
			require.NoError(t, err)
			assert.False(t, result.Unchecked)
		})
	}
}

func TestTimelineFillsUncheckedChatEvidence(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	sentAt := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	f.PersistChatQuestion("whatsapp", sentAt, "")
	projector, err := activity.NewProjector(f.Store, activity.Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: f.Store, Scheduler: newMockScheduler(), Logger: testLogger()})
	srv.clock = func() time.Time { return sentAt.Add(48 * time.Hour) }
	t.Cleanup(func() { shutdownLoopServer(t, srv) })
	requestTimeline := func() {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/timeline?date=2026-10-22", nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var tl timeline.Timeline
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &tl))
		require.Len(t, tl.OpenLoops, 1)
		assert.False(t, tl.LoopsIncomplete)
	}
	srv.importsClosed = true
	requestTimeline()
	var saved int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence`).Scan(&saved))
	assert.Zero(t, saved)

	srv.importsClosed = false
	requestTimeline()
	srv.importWG.Wait()
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM loop_message_evidence WHERE facts IS NOT NULL`).Scan(&saved))
	assert.Equal(t, 1, saved)
}
