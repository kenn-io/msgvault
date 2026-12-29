// Package meetinglink identifies meeting copies and resolves explicit links and splits.
package meetinglink

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/calrecur"
)

const (
	Event   = "evt"
	Message = "msg"
)

type OccurrenceRef struct {
	MessageID int64
	Identity  calrecur.Identity
}

// Parse parses a note or event occurrence reference.
func Parse(value string) (Ref, error) {
	kind, value, ok := strings.Cut(value, ":")
	if !ok || kind != Event && kind != Message {
		return Ref{}, errors.New("use msg:<id> or evt:<id>[@occurrence key]")
	}
	message, key, hasKey := strings.Cut(value, "@")
	id, err := strconv.ParseInt(message, 10, 64)
	if err != nil || id <= 0 || hasKey && (kind != Event || key == "") {
		return Ref{}, errors.New("invalid meeting reference")
	}
	var identity calrecur.Identity
	if hasKey {
		var base string
		base, identity, ok = calrecur.ParseInstanceID("event_" + key)
		if !ok || base != "event" {
			return Ref{}, errors.New("invalid occurrence key")
		}
	}
	return Ref{Kind: kind, MessageID: id, Identity: identity}, nil
}

func FormatOccurrence(ref OccurrenceRef) string {
	value := fmt.Sprintf("evt:%d", ref.MessageID)
	if ref.Identity != (calrecur.Identity{}) {
		value += "@" + ref.Identity.Key()
	}
	return value
}

type Ref struct {
	OccurrenceRef

	Kind string
}

type Endpoint struct {
	ID        int64
	Kind, Key string
}

func (e Endpoint) Reference() string {
	if e.Kind == Event {
		ref, err := e.MeetingRef()
		if err == nil {
			return FormatOccurrence(ref.OccurrenceRef)
		}
	}
	return fmt.Sprintf("%s:%d", e.Kind, e.ID)
}

func FromRef(ref Ref) Endpoint {
	e := Endpoint{ID: ref.MessageID, Kind: ref.Kind}
	if ref.Identity != (calrecur.Identity{}) {
		e.Key = ref.Identity.Key()
	}
	return e
}

func (e Endpoint) MeetingRef() (Ref, error) {
	ref := fmt.Sprintf("%s:%d", e.Kind, e.ID)
	if e.Key != "" {
		ref += "@" + e.Key
	}
	return Parse(ref)
}

func Compare(a, b Endpoint) int {
	if a.ID < b.ID {
		return -1
	}
	if a.ID > b.ID {
		return 1
	}
	if c := strings.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return strings.Compare(a.Key, b.Key)
}
