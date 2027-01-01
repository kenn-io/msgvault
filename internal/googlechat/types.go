// Package googlechat imports explicitly supplied, extracted Google Chat Takeout parts.
package googlechat

import (
	"encoding/json/jsontext"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/apiimport"
)

const SourceType = "google_chat"

// ImportOptions never defaults to a provider account or a user data directory.
type ImportOptions struct {
	Me             string
	Roots          []string
	AttachmentsDir string
}

type ImportSummary struct {
	SourceID                                                                                                  int64
	Duration                                                                                                  time.Duration
	Conversations, MembershipWithoutMessages, MessagesSupplied, ReactionsSupplied                             int
	Duplicates, Unsupported, DatesUnparsed, UnknownSenders, UnknownMembers                                    int
	AttachmentsStored, AttachmentsMissing, AttachmentsUnsupported, AttachmentsOversized, AttachmentsAmbiguous int
	MessagesAdded                                                                                             int64
}

type person struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

type messageVersion struct {
	Created string `json:"created_date"`
	Updated string `json:"updated_date"`
}

type quotedMessage struct {
	Creator person         `json:"creator"`
	Text    string         `json:"text"`
	Files   []attachedFile `json:"attached_files"`
}

type message struct {
	ID               string           `json:"message_id"`
	Topic            string           `json:"topic_id"`
	Creator          person           `json:"creator"`
	Created          string           `json:"created_date"`
	Updated          string           `json:"updated_date"`
	PreviousVersions []messageVersion `json:"previous_message_versions"`
	Text             string           `json:"text"`
	Quoted           *quotedMessage   `json:"quoted_message_metadata"`
	Reactions        jsontext.Value   `json:"reactions"`
	Files            []attachedFile   `json:"attached_files"`
}

type reaction struct {
	Emoji struct {
		Unicode string `json:"unicode"`
	} `json:"emoji"`
	ReactorEmails []string `json:"reactor_emails"`
}

type attachedFile struct {
	Original string `json:"original_name"`
	Export   string `json:"export_name"`
}

type groupInfo struct {
	Name    string   `json:"name"`
	Members []person `json:"members"`
}

type userInfo struct {
	User        person `json:"user"`
	Memberships []struct {
		Group string `json:"group_id"`
		State string `json:"membership_state"`
	} `json:"membership_info"`
}

// NormalizeOwner validates a bare account email for both CLI and package callers.
func NormalizeOwner(value string) (string, error) {
	return apiimport.NormalizeEmail("googlechat: --me", value)
}

func parseDate(value string) time.Time {
	value = strings.ReplaceAll(strings.ReplaceAll(value, "\u202f", " "), "\u00a0", " ")
	// Only English UTC dates are interpreted. Other zone
	// names have no trustworthy offset and remain available in the raw record.
	if !strings.HasSuffix(value, " UTC") {
		return time.Time{}
	}
	for _, layout := range []string{
		"Monday, January 2, 2006 at 3:04:05 PM MST",
		"Monday, 2 January 2006 at 15:04:05 MST",
	} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

// resolvedDate returns the message's send time and raw date label. Edited
// Google Chat messages omit created_date and keep the original timestamp in
// previous_message_versions, falling back to updated_date when absent.
func (m *message) resolvedDate() (time.Time, string) {
	if t := parseDate(m.Created); !t.IsZero() {
		return t, m.Created
	}
	var earliest time.Time
	var earliestRaw string
	for _, v := range m.PreviousVersions {
		if t := parseDate(v.Created); !t.IsZero() && (earliest.IsZero() || t.Before(earliest)) {
			earliest, earliestRaw = t, v.Created
		}
	}
	if !earliest.IsZero() {
		return earliest, earliestRaw
	}
	for _, v := range m.PreviousVersions {
		if t := parseDate(v.Updated); !t.IsZero() && (earliest.IsZero() || t.Before(earliest)) {
			earliest, earliestRaw = t, v.Updated
		}
	}
	if !earliest.IsZero() {
		return earliest, earliestRaw
	}
	if t := parseDate(m.Updated); !t.IsZero() {
		return t, m.Updated
	}
	if m.Created != "" {
		return time.Time{}, m.Created
	}
	return time.Time{}, m.Updated
}
