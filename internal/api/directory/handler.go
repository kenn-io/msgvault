// Package directory serves the HTTP routes for people, organizations and their relationships.
package directory

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/store"
)

// Handler has the directory dependencies of the server serving this request.
// Each route checks for its own store capability so partially configured
// servers continue to return the route's feature-unavailable response.
type Handler struct {
	Store          any
	LoopEvidence   func(loops.Store) loops.Store
	MeetingActions interface {
		ListMeetingActionsContext(ctx context.Context, query store.MeetingActionsQuery) (*meetingcontent.ActionsPage, error)
	}
	Agenda               PersonAgendaOperations
	BriefGenerator       func() PersonBriefGenerator
	SenderAuth           func(ctx context.Context, id, sourceID int64, messageType, from string) *senderauth.Verdict
	ClockNow             func() time.Time
	Config               *config.Config
	Logger               *slog.Logger
	RefreshIdentityCache func(context.Context) string
	FillSenderCeiling    func(context.Context, *store.Person)
}

// Routes resolves the handler per request because servers share a router.
type Routes func(context.Context) *Handler

func (resolve Routes) bind(handle func(*Handler, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { handle(resolve(r.Context()), w, r) }
}
