package wakeups

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested test scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested test scopes.
	"go.kenn.io/msgvault/internal/changefeed"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestQualifiesRequiresRecentMessageDateAndLiveRow(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := now.Add(-365 * 24 * time.Hour)
	recent := now.Add(-time.Hour)
	for _, tc := range []struct {
		name string
		row  store.ChangedMessage
		want bool
	}{
		{"undated", store.ChangedMessage{ContentChangedAt: now}, false},
		{"old sent overrides recent received", store.ChangedMessage{SentAt: &old, ReceivedAt: &recent}, false},
		{"recent received", store.ChangedMessage{ReceivedAt: &recent}, true},
		{"deleted", store.ChangedMessage{SentAt: &recent, DeletedAt: &recent}, false},
		{"removed from source", store.ChangedMessage{SentAt: &recent, DeletedFromSourceAt: &recent}, false},
	} {
		t.Run(tc.name, func(t *testing.T) { Assert.Equal(t, tc.want, qualifies(tc.row, now, 72*time.Hour)) })
	}
}
func TestRetryDelayIsCapped(t *testing.T) {
	Assert.Equal(t, 30*time.Second, retryDelay(1))
	Assert.Equal(t, time.Minute, retryDelay(2))
	Assert.Equal(t, time.Hour, retryDelay(100))
}
func TestEngineRetriesFailedDeliveryAndAdvancesAfterSuccess(t *testing.T) {
	t.Run("same range", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)

		st := testutil.NewTestStore(t)
		ctx := t.Context()
		now := time.Now().UTC()
		start := now.Add(-time.Hour)
		id := seedWakeup(t, st, "wakeup@example.com", 0, 1, now)
		initializedWakeup(t, st, "inbox", start)
		attemptAt := now
		var bodies []payload
		status := http.StatusInternalServerError
		var decodeErr error
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p payload
			decodeErr = json.NewDecoder(r.Body).Decode(&p)
			bodies = append(bodies, p)
			if len(bodies) == 1 {
				now = now.Add(5 * time.Second)
			}
			w.WriteHeader(status)
		}))
		defer server.Close()
		sub := Subscription{Name: "inbox", StateKey: store.WakeupStateKey("inbox"), URL: "https://example.com/hook", Secret: []byte(strings.Repeat("a", 32)), Filter: changefeed.Filter{IncomingOnly: true}, MaxMessageAge: 72 * time.Hour, Client: testWebhookClient(t, server)}
		engine := Engine{Store: &observedStore{Store: st, fixedBound: now.Add(-time.Second)}, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
		require.NoError(engine.RunPass(ctx))
		require.Len(bodies, 1)
		require.NoError(decodeErr)
		assert.Equal([]int64{id}, bodies[0].Matched.MessageIDs)
		state, _, err := st.LoadWakeupStateKey(ctx, store.WakeupStateKey("inbox"))
		require.NoError(err)
		assert.Equal(start, state.At)
		assert.Equal(1, state.Failures)
		assert.Equal(attemptAt.Add(30*time.Second), state.NextAttemptAt)
		require.NoError(engine.RunPass(ctx))
		assert.Len(bodies, 1)
		status = http.StatusNoContent
		now = now.Add(31 * time.Second)
		require.NoError(engine.RunPass(ctx))
		require.Len(bodies, 2)
		assert.Equal(bodies[0].CursorFrom, bodies[1].CursorFrom)
		assert.Equal(bodies[0].CursorTo, bodies[1].CursorTo)
		assert.Equal(bodies[0].DeliveryID, bodies[1].DeliveryID)
		state, _, err = st.LoadWakeupStateKey(ctx, store.WakeupStateKey("inbox"))
		require.NoError(err)
		assert.True(state.At.After(start))
		assert.Zero(state.Failures)
	})
	t.Run("range changed", func(t *testing.T) {
		assert := Assert.New(t)
		require := Require.New(t)

		st := testutil.NewTestStore(t)
		now := time.Now().UTC()
		first, err := st.EnsureParticipant("first@example.com", "First", "example.com")
		require.NoError(err)
		second, err := st.EnsureParticipant("second@example.com", "Second", "example.com")
		require.NoError(err)
		person, _, err := st.CreatePersonFromParticipant(first)
		require.NoError(err)
		incoming := true
		filter := FilterFromConfig(config.WakeupConfig{PersonID: &person.ID, IncomingOnly: &incoming})
		initializedWakeup(t, st, "person", now.Add(-time.Hour))
		firstID := seedWakeup(t, st, "first-source@example.com", first, 1, now)
		var deliveries []payload
		status := http.StatusInternalServerError
		var decodeErr error
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p payload
			decodeErr = json.NewDecoder(r.Body).Decode(&p)
			deliveries = append(deliveries, p)
			w.WriteHeader(status)
		}))
		defer server.Close()
		observed := &observedStore{Store: st, fixedBound: now.Add(-30 * time.Second)}
		engine := Engine{Store: observed, Subscriptions: []Subscription{testSubscription(t, "person", server, filter)}, Now: func() time.Time { return now }}
		require.NoError(engine.RunPass(t.Context()))
		require.NoError(decodeErr)
		require.Len(deliveries, 1)
		assert.Equal([]int64{firstID}, deliveries[0].Matched.MessageIDs)
		_, err = st.LinkParticipants(first, second)
		require.NoError(err)
		secondID := seedWakeup(t, st, "second-source@example.com", second, 2, now)
		status = http.StatusNoContent
		observed.fixedBound = now.Add(-time.Second)
		now = now.Add(31 * time.Second)
		require.NoError(engine.RunPass(t.Context()))
		require.NoError(decodeErr)
		require.Len(deliveries, 2)
		assert.ElementsMatch([]int64{firstID, secondID}, deliveries[1].Matched.MessageIDs)
		assert.NotEqual(deliveries[0].CursorTo, deliveries[1].CursorTo)
		assert.NotEqual(deliveries[0].DeliveryID, deliveries[1].DeliveryID)
	})
}

func TestEngineTruncatesIDsWithoutLosingCount(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)

	st := testutil.NewTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	var ids []int64
	for i := range 60 {
		ids = append(ids, seedWakeup(t, st, "bulk@example.com", 0, i, now))
	}
	initializedWakeup(t, st, "bulk", start)
	var got payload
	var decodeErr error
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decodeErr = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	engine := Engine{Store: st, Subscriptions: []Subscription{{Name: "bulk", StateKey: store.WakeupStateKey("bulk"), URL: "https://example.com/hook", Secret: []byte(strings.Repeat("a", 32)), Filter: changefeed.Filter{IncomingOnly: true}, MaxMessageAge: 72 * time.Hour, Client: testWebhookClient(t, server)}}, Now: func() time.Time { return now }}
	require.NoError(engine.RunPass(ctx))
	require.NoError(decodeErr)
	assert.Equal(60, got.Matched.Count)
	assert.True(got.Matched.Truncated)
	assert.Equal(ids[10:], got.Matched.MessageIDs)
}

func TestNativeDeliveryDropsPermanentAndEventuallyAdvances(t *testing.T) {
	for _, status := range []int{http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			assert := Assert.New(t)
			require := Require.New(t)
			st := testutil.NewTestStore(t)
			ctx := t.Context()
			now := time.Now().UTC()
			start := now.Add(-time.Hour)
			src, err := st.GetOrCreateSource("gmail", "events@example.com")
			require.NoError(err)
			seedWakeup(t, st, "events@example.com", 0, 1, now)
			key := store.MCPEventsPositionKey("sub-x")
			ok, err := st.AdvanceWakeupStateKey(ctx, key, nil, store.WakeupState{At: start})
			require.NoError(err)
			require.True(ok)
			var bodies []map[string]any
			var ids []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				bodies = append(bodies, body)
				ids = append(ids, r.Header.Get("Webhook-Id"))
				assert.Equal("sub-x", r.Header.Get("X-Mcp-Subscription-Id"))
				w.WriteHeader(status)
			}))
			defer server.Close()
			sub := Subscription{Name: "sub-x", StateKey: key, Native: true, URL: "https://example.com/hook", Secret: []byte(strings.Repeat("a", 32)), Filter: changefeed.Filter{SourceIDs: []int64{src.ID}, IncomingOnly: true}, MaxMessageAge: 72 * time.Hour, Client: testWebhookClient(t, server)}
			nativeCalls := 0
			engine := Engine{Store: st, Native: func(context.Context) ([]Subscription, error) {
				nativeCalls++
				return []Subscription{sub}, nil
			}, Now: func() time.Time { return now }}
			attempts := 1
			if status == 500 {
				attempts = 5
			}
			for range attempts {
				require.NoError(engine.RunPass(ctx))
				now = now.Add(time.Hour)
			}
			assert.Equal(attempts, nativeCalls)
			require.Len(bodies, attempts)
			assert.Equal("msgvault.messages.changed", bodies[0]["name"])
			cursor, present := bodies[0]["cursor"]
			assert.True(present)
			assert.Nil(cursor)
			assert.NotEqual(ids[0], bodies[0]["eventId"])
			state, _, err := st.LoadWakeupStateKey(ctx, key)
			require.NoError(err)
			assert.True(state.At.After(start))
			assert.Zero(state.Failures)
			assert.NotEmpty(state.LastError)
			assert.NotNil(state.FailedSince)
		})
	}
}

func TestNativeInterruptedFinalAttempt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
	}{
		{"fifth reservation", 5},
		{"sixth reservation", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := Require.New(t)
			assert := Assert.New(t)
			st := testutil.NewTestStore(t)
			now := time.Now().UTC()
			start := now.Add(-time.Hour)
			seedWakeup(t, st, "exhausted@example.com", 0, 1, now)
			key := store.MCPEventsPositionKey("exhausted")
			reservation := &store.NativeDelivery{
				WebhookID: "msg_interrupted", EventID: "evt_interrupted",
				Timestamp: now.Add(-time.Minute), EndAt: now.Add(-time.Minute),
			}
			deadline := now.Add(time.Minute)
			ok, err := st.AdvanceWakeupStateKey(t.Context(), key, nil, store.WakeupState{
				At: start, Failures: tc.failures, NextAttemptAt: deadline, NativeDelivery: reservation,
			})
			require.NoError(err)
			require.True(ok)
			var ids []string
			var bodies []map[string]any
			var decodeErr error
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				decodeErr = json.NewDecoder(r.Body).Decode(&body)
				bodies = append(bodies, body)
				ids = append(ids, r.Header.Get("Webhook-Id"))
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer server.Close()
			sub := testSubscription(t, "exhausted", server, changefeed.Filter{IncomingOnly: true})
			sub.StateKey, sub.Native = key, true
			engine := Engine{Store: st, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
			require.NoError(engine.RunPass(t.Context()))
			assert.Empty(ids)
			now = deadline
			// A fresh engine must resume the reservation stored before interruption.
			engine = Engine{Store: st, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
			require.NoError(engine.RunPass(t.Context()))
			require.NoError(decodeErr)
			require.Len(ids, 1)
			require.Len(bodies, 1)
			assert.Equal(reservation.WebhookID, ids[0])
			assert.Equal(reservation.EventID, bodies[0]["eventId"])
			assert.Equal(reservation.Timestamp.Format(time.RFC3339Nano), bodies[0]["timestamp"])
			state, _, err := st.LoadWakeupStateKey(t.Context(), key)
			require.NoError(err)
			assert.Equal(reservation.EndAt, state.At)
			assert.Zero(state.Failures)
			assert.Nil(state.NativeDelivery)
		})
	}
}

func TestNativeSuccessfulDeliveryClearsFailureStatus(t *testing.T) {
	assert := Assert.New(t)
	require := Require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	src, err := st.GetOrCreateSource("gmail", "downtime@example.com")
	require.NoError(err)
	key := store.MCPEventsPositionKey("restart")
	ok, err := st.AdvanceWakeupStateKey(ctx, key, nil, store.WakeupState{At: start, LastError: "http_5xx", FailedSince: &start})
	require.NoError(err)
	require.True(ok)
	seedWakeup(t, st, "downtime@example.com", 0, 1, now)
	var bodies []map[string]any
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	sub := Subscription{Name: "restart", Native: true, StateKey: key, URL: "https://example.com/hook", Secret: []byte(strings.Repeat("a", 32)), Filter: changefeed.Filter{SourceIDs: []int64{src.ID}, IncomingOnly: true}, MaxMessageAge: 72 * time.Hour, Client: testWebhookClient(t, server)}
	engine := Engine{Store: st, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
	require.NoError(engine.RunPass(ctx))
	require.Len(bodies, 1)
	assert.Equal("msgvault.messages.changed", bodies[0]["name"])
	state, _, err := st.LoadWakeupStateKey(ctx, key)
	require.NoError(err)
	assert.NotNil(state.LastDeliveryAt)
	assert.Empty(state.LastError)
	assert.Nil(state.FailedSince)
}

func TestNativeRetryKeepsDeliveryIdentityWhenFeedAdvances(t *testing.T) {
	require := Require.New(t)
	assert := Assert.New(t)
	st := testutil.NewTestStore(t)
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	seedWakeup(t, st, "native@example.test", 0, 1, now)
	key := store.MCPEventsPositionKey("fixture")
	ok, err := st.AdvanceWakeupStateKey(t.Context(), key, nil, store.WakeupState{At: start})
	require.NoError(err)
	require.True(ok)
	var ids, bodies []string
	status := http.StatusInternalServerError
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		err := json.NewDecoder(r.Body).Decode(&body)
		if err == nil {
			b, _ := json.Marshal(body)
			bodies = append(bodies, string(b))
		}
		ids = append(ids, r.Header.Get("Webhook-Id"))
		w.WriteHeader(status)
	}))
	defer server.Close()
	observed := &observedStore{Store: st, fixedBound: now.Add(-30 * time.Second)}
	sub := testSubscription(t, "fixture", server, changefeed.Filter{})
	sub.Native, sub.StateKey = true, key
	engine := Engine{Store: observed, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
	require.NoError(engine.RunPass(t.Context()))
	require.Len(ids, 1)
	secondID := seedWakeup(t, st, "native@example.test", 0, 2, now)
	stamp := now.Add(-10 * time.Second).Format(store.SQLiteTimestampLayout)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET content_changed_at=? WHERE id=?`), stamp, secondID)
	require.NoError(err)
	observed.fixedBound = now.Add(-time.Second)
	status = http.StatusNoContent
	now = now.Add(time.Minute)
	require.NoError(engine.RunPass(t.Context()))
	require.Len(ids, 2)
	require.Len(bodies, 2)
	assert.Equal(ids[0], ids[1])
	assert.Equal(bodies[0], bodies[1])
	var body map[string]any
	require.NoError(json.Unmarshal([]byte(bodies[0]), &body))
	assert.NotEqual(body["eventId"], ids[0])
	require.NoError(engine.RunPass(t.Context()))
	require.Len(ids, 3)
	assert.NotEqual(ids[0], ids[2])
}

func TestNativeRotationDuringFifthAttemptRetriesOnce(t *testing.T) {
	st := testutil.NewTestStore(t)
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	src, err := st.GetOrCreateSource("gmail", "retry@example.test")
	Require.NoError(t, err)
	seedWakeup(t, st, "retry@example.test", 0, 1, now)
	key := store.MCPEventsPositionKey("rotation")
	ok, err := st.AdvanceWakeupStateKey(t.Context(), key, nil, store.WakeupState{At: start, Failures: 4})
	Require.NoError(t, err)
	Require.True(t, ok)
	secret := []byte(strings.Repeat("a", 24))
	var ids []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids = append(ids, r.Header.Get("Webhook-Id"))
		secret = []byte(strings.Repeat(string(rune('b'+len(ids)-1)), 24))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	sub := Subscription{Name: "rotation", StateKey: key, Native: true, URL: "https://example.com/hook", Secret: secret, Filter: changefeed.Filter{SourceIDs: []int64{src.ID}, IncomingOnly: true}, MaxMessageAge: 72 * time.Hour, Client: testWebhookClient(t, server), CurrentCredentials: func(context.Context) ([]byte, []byte, time.Time, bool, error) {
		return secret, nil, time.Time{}, true, nil
	}}
	engine := Engine{Store: st, Subscriptions: []Subscription{sub}, Now: func() time.Time { return now }}
	Require.NoError(t, engine.RunPass(t.Context()))
	state, _, err := st.LoadWakeupStateKey(t.Context(), key)
	Require.NoError(t, err)
	Require.NotNil(t, state.NativeDelivery)
	Assert.Equal(t, 5, state.Failures)
	Assert.False(t, state.NextAttemptAt.After(now))
	Require.NoError(t, engine.RunPass(t.Context()))
	state, _, err = st.LoadWakeupStateKey(t.Context(), key)
	Require.NoError(t, err)
	Require.Len(t, ids, 2)
	Assert.Equal(t, ids[0], ids[1])
	Assert.Nil(t, state.NativeDelivery)
	Assert.Zero(t, state.Failures)
}
