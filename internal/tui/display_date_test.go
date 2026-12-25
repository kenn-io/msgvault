package tui_test

import (
	"context"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/tui"
)

type datedTextEngine struct {
	query.TextEngine

	sentAt time.Time
}

func (e datedTextEngine) ListConversations(context.Context, query.TextFilter) ([]query.ConversationRow, error) {
	return []query.ConversationRow{{ConversationID: 7, Title: "Chatroom", LastMessageAt: e.sentAt}}, nil
}

func (e datedTextEngine) ListConversationMessages(context.Context, int64, query.TextFilter) ([]query.MessageSummary, error) {
	return []query.MessageSummary{{ID: 3, ConversationID: 7, MessageType: "sms", SentAt: e.sentAt}}, nil
}

func (e datedTextEngine) GetTextStats(context.Context, query.TextStatsOptions) (*query.TotalStats, error) {
	return &query.TotalStats{}, nil
}

func (e datedTextEngine) TextAggregate(context.Context, query.TextViewType, query.TextAggregateOptions) ([]query.AggregateRow, error) {
	return nil, nil
}

// press sends one key and feeds the loads it starts back into the model. The
// depth limit ends the spinner's self-renewing tick.
func press(t *testing.T, model tea.Model, key tea.KeyPressMsg) tea.Model {
	t.Helper()
	var run func(tea.Cmd, int)
	run = func(command tea.Cmd, depth int) {
		if command == nil || depth > 3 {
			return
		}
		message := command()
		if batch, ok := message.(tea.BatchMsg); ok {
			for _, next := range batch {
				run(next, depth)
			}
			return
		}
		var next tea.Cmd
		model, next = model.Update(message)
		run(next, depth+1)
	}
	model, command := model.Update(key)
	run(command, 0)
	return model
}

func TestMessageDatesUseDisplayLocation(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	sentAt := time.Date(2026, 7, 1, 0, 15, 0, 0, time.UTC)
	messages := []query.MessageSummary{
		{ID: 1, ConversationID: 5, Subject: "Mailrow", MessageType: "email", SentAt: sentAt},
		{ID: 2, ConversationID: 5, Subject: "Eventrow", MessageType: "calendar_event", SentAt: sentAt.Truncate(24 * time.Hour)},
	}
	engine := &querytest.MockEngine{
		ListResults: messages,
		Messages: map[int64]*query.MessageDetail{
			1: {ID: 1, Subject: "Mailrow", MessageType: "email", SentAt: sentAt},
		},
	}
	start := func() tea.Model {
		model, _ := tui.New(engine, tui.Options{
			DataDir:         t.TempDir(),
			TextEngine:      datedTextEngine{sentAt: sentAt},
			DisplayLocation: zone,
		}).Update(tea.WindowSizeMsg{Width: 200, Height: 40})
		return model
	}
	screen := func(model tea.Model) string { return ansi.Strip(model.View().Content) }
	enter := tea.KeyPressMsg{Code: tea.KeyEnter}
	assertRows := func(view string) {
		t.Helper()
		assert.Regexp(t, `2026-06-30 20:15.*Mailrow`, view)
		assert.Regexp(t, `2026-07-01 00:00.*Eventrow`, view)
	}

	list := press(t, start(), tea.KeyPressMsg{Code: 'a', Text: "a"})
	assertRows(screen(list))
	assertRows(screen(press(t, list, tea.KeyPressMsg{Code: 'T', Text: "T"})))
	assert.Contains(t, screen(press(t, list, enter)), "Tue, 30 Jun 2026 20:15:00 EDT")

	chats := press(t, start(), tea.KeyPressMsg{Code: 'm', Text: "m"})
	assert.Regexp(t, `Chatroom.*2026-06-30 20:15`, screen(chats))
	assert.Contains(t, screen(press(t, chats, enter)), "2026-06-30 20:15")
}
