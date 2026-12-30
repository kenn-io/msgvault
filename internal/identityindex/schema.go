// Package identityindex defines the cache datasets and shared classification
// rules used to build and query identity-oriented analytical indexes.
package identityindex

import (
	"math"
	"slices"
	"strings"
)

const (
	DatasetActivity                 = "relationship_activity"
	DatasetPeople                   = "relationship_people"
	DatasetDomains                  = "relationship_domains"
	DatasetDomainMembers            = "explore_domain_members"
	DatasetExploreGroupTotals       = "explore_group_totals"
	DatasetRelationshipDaily        = "relationship_daily"
	DatasetLogicalContributions     = "relationship_logical_contributions"
	DatasetTemperatureContributions = "relationship_temperature_contributions"
	DatasetMeetingGroups            = "meeting_groups"

	ModalityEmail   uint8 = 1
	ModalityChat    uint8 = 2
	ModalityMeeting uint8 = 4

	RelationshipHalfLifeDays = 365.0
	RelationshipDecayRate    = math.Ln2 / RelationshipHalfLifeDays
)

var (
	TextMessageTypes = []string{
		"google_chat", "whatsapp", "imessage", "sms", "mms", "rcs",
		"google_voice_text", "teams", "discord", "beeper", "slack", "inline", "fbmessenger", "instagram", "matrix", "chatwoot", "telegram", "reddit_chat", "reddit_pm", "x_dm", "line", "facebook_comments", "instagram_comments", "instagram_mentions", "facebook_messages", "instagram_messages",
		"tiktok_export",
		"linkedin",
		"signal",
		"irc",
	}
	ChatFallbackMessageTypes = []string{"", "chat", "text"}
	ChatConversationTypes    = []string{"direct_chat", "group_chat", "channel", "chat"}
	ChatConversationTypesSQL = "('" + strings.Join(ChatConversationTypes, "', '") + "')"

	RequiredDatasets = []string{
		DatasetActivity,
		DatasetPeople,
		DatasetDomains,
		DatasetExploreGroupTotals,
		DatasetDomainMembers,
		DatasetRelationshipDaily,
		DatasetLogicalContributions,
		DatasetTemperatureContributions,
		DatasetMeetingGroups,
	}
)

// CacheStatsSummary contains the scalar archive statistics committed with a
// cache publication.
type CacheStatsSummary struct {
	TotalMessages       int64  `json:"total_messages"`
	Sources             int64  `json:"sources"`
	UniqueSenders       int64  `json:"unique_senders"`
	UniqueDomains       int64  `json:"unique_domains"`
	MinYear             *int64 `json:"min_year,omitzero"`
	MaxYear             *int64 `json:"max_year,omitzero"`
	TotalSizeBytes      int64  `json:"total_size_bytes"`
	AttachmentSizeBytes int64  `json:"attachment_size_bytes"`
}

// IsChatSQL renders the shared chat-classification predicate for trusted SQL
// column expressions.
func IsChatSQL(messageType, conversationType string) string {
	return "lower(" + messageType + ") IN (" + quotedList(TextMessageTypes) + ")" +
		" OR (lower(" + messageType + ") IN (" + quotedList(ChatFallbackMessageTypes) + ")" +
		" AND lower(" + conversationType + ") IN (" + quotedList(ChatConversationTypes) + "))"
}

// IsChat reports whether a message is grouped as a chat conversation.
func IsChat(messageType, conversationType string) bool {
	messageType = strings.ToLower(messageType)
	if slices.Contains(TextMessageTypes, messageType) {
		return true
	}
	return slices.Contains(ChatFallbackMessageTypes, messageType) &&
		slices.Contains(ChatConversationTypes, strings.ToLower(conversationType))
}

// EntryKindSQL renders the shared logical-entry classification for a trusted
// message-type SQL expression.
func EntryKindSQL(messageType string) string {
	return "CASE WHEN lower(" + messageType + ") = 'email' OR " + messageType + " = '' THEN 'email'" +
		" WHEN lower(" + messageType + ") = 'calendar_event' THEN 'event'" +
		" WHEN lower(" + messageType + ") IN ('meeting_transcript','meeting_note','meeting_minutes') THEN 'meeting'" +
		" ELSE 'item' END"
}

func quotedList(values []string) string {
	return "'" + strings.Join(values, "','") + "'"
}
