package timeline

import (
	"fmt"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/store"
)

//nolint:revive,staticcheck // The guidance is a complete sentence shown to users.
var errAnchorFormat = fmt.Errorf("%w: Use a date like 2026-12-15 (YYYY-MM-DD) or msg:123.", ErrInvalidRequest)

type personRef struct {
	kind  string // "person" | "participant" | "email" | "name"
	value string
}

type anchorRef struct {
	kind string // "msg" | "conv" | "evt" | "date" | "datetime"
	id   int64
	raw  string
	date string
	at   time.Time
}

func parsePersonRef(raw string) (personRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return personRef{}, fmt.Errorf("%w: empty --with reference", ErrInvalidRequest)
	}
	if prefix, rest, ok := strings.Cut(trimmed, ":"); ok {
		switch strings.ToLower(prefix) {
		case "person", "participant":
			id, err := strconv.ParseInt(rest, 10, 64)
			if err != nil || id <= 0 {
				return personRef{}, fmt.Errorf("%w: invalid %s id", ErrInvalidRequest, prefix)
			}
			return personRef{kind: strings.ToLower(prefix), value: strconv.FormatInt(id, 10)}, nil
		}
	}
	if strings.Contains(trimmed, "@") {
		lower := strings.ToLower(trimmed)
		addr, err := mail.ParseAddress(lower)
		if err != nil || addr.Address != lower || addr.Name != "" {
			return personRef{}, fmt.Errorf("%w: invalid email reference", ErrInvalidRequest)
		}
		return personRef{kind: "email", value: lower}, nil
	}
	return personRef{kind: "name", value: trimmed}, nil
}

func parseAnchorRef(raw string, loc *time.Location) (anchorRef, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return anchorRef{}, fmt.Errorf("%w: empty --around reference", ErrInvalidRequest)
	}
	if store.IsValidLocalDate(trimmed) {
		t, _, err := calrecur.CivilDateBoundary(trimmed, loc)
		if err != nil {
			return anchorRef{}, fmt.Errorf("%w: invalid date anchor", ErrInvalidRequest)
		}
		return anchorRef{kind: "date", raw: trimmed, date: trimmed, at: t.Add(12 * time.Hour).UTC()}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, trimmed); err == nil {
		return anchorRef{kind: "datetime", raw: trimmed, at: parsed.UTC()}, nil
	}
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return anchorRef{kind: "datetime", raw: trimmed, at: parsed.UTC()}, nil
	}
	prefix, rest, ok := strings.Cut(trimmed, ":")
	if !ok {
		return anchorRef{}, errAnchorFormat
	}
	switch strings.ToLower(prefix) {
	case "msg", "conv":
		id, err := strconv.ParseInt(rest, 10, 64)
		if err != nil || id <= 0 {
			return anchorRef{}, fmt.Errorf("%w: invalid %s reference", ErrInvalidRequest, prefix)
		}
		return anchorRef{kind: strings.ToLower(prefix), id: id, raw: strings.ToLower(prefix) + ":" + strconv.FormatInt(id, 10)}, nil
	case "evt":
		parsed, err := store.ParseMeetingLinkRef(trimmed)
		if err != nil || parsed.Kind != "evt" {
			return anchorRef{}, fmt.Errorf("%w: invalid event reference", ErrInvalidRequest)
		}
		return anchorRef{kind: "evt", id: parsed.MessageID, raw: trimmed}, nil
	default:
		return anchorRef{}, errAnchorFormat
	}
}
