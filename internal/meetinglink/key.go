package meetinglink

import (
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/textutil"
)

// Key is a tuple so provider identifiers cannot collide through separators.
type Key [4]string

func CanonicalKey(kind, namespace, value string, at *time.Time) Key {
	key := Key{kind, strings.ToLower(strings.TrimSpace(namespace)), value, ""}
	if at != nil {
		key[3] = at.UTC().Format(time.RFC3339Nano)
	}
	return key
}

func (k Key) Text() string {
	return textutil.JSONStrings(k[:]...)
}

func ContentKey(content meetingcontent.Content) Key {
	evidence := content.LinkEvidence
	if evidence.GoogleEventID != "" && strings.TrimSpace(evidence.CalendarOwner) != "" {
		return CanonicalKey("google_event_id", evidence.CalendarOwner, evidence.GoogleEventID, nil)
	}
	if evidence.ICalUID != "" && evidence.ScheduledAt != nil {
		return CanonicalKey("ical_uid", "", evidence.ICalUID, evidence.ScheduledAt)
	}
	return Key{}
}
