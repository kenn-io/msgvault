package synccmd

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/store"
)

func TestGoogleCalendarsListsAccountWhenSelectionCanGrow(t *testing.T) {
	calendar := func(cfg string) []*store.Source {
		return []*store.Source{{SyncConfig: sql.NullString{String: cfg, Valid: true}}}
	}
	primary := calendar(`{"calendar_id":"primary"}`)
	for name, tc := range map[string]struct {
		registered []*store.Source
		full       bool
		opts       calsync.Options
		want       bool
	}{
		"registered":                  {registered: primary},
		"registered selection":        {registered: primary, opts: calsync.Options{Calendars: []string{"primary"}}},
		"first sync":                  {want: true},
		"no calendar ID":              {registered: calendar(`{"account_email":"user@example.com"}`), want: true},
		"new selection":               {registered: primary, opts: calsync.Options{Calendars: []string{"shared@example.com"}}, want: true},
		"partly registered selection": {registered: primary, opts: calsync.Options{Calendars: []string{"primary", "shared@example.com"}}, want: true},
		"full":                        {registered: primary, full: true, want: true},
		"all calendars":               {registered: primary, opts: calsync.Options{AllCalendars: true}, want: true},
		"minimum role":                {registered: primary, opts: calsync.Options{MinAccessRole: "reader"}, want: true},
		"after":                       {registered: primary, opts: calsync.Options{TimeMin: "2024-01-01T00:00:00Z"}, want: true},
		"before":                      {registered: primary, opts: calsync.Options{TimeMax: "2024-12-31T00:00:00Z"}, want: true},
		"limit":                       {registered: primary, opts: calsync.Options{Limit: 10}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			run := GoogleCalendars{Registered: tc.registered, Full: tc.full, Options: tc.opts}
			assert.Equal(t, tc.want, run.needsFull())
		})
	}
}
