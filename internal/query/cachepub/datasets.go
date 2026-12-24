package cachepub

import (
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

// RequiredParquetDirs lists the analytics subdirectories that must each
// contain at least one .parquet file for the cache to be considered complete.
// Shared between the cache builder, TUI, and MCP startup paths.
var RequiredParquetDirs = []string{
	"mailbox_state",
	parquetviews.DatasetMessages,
	"sources",
	parquetviews.DatasetParticipants,
	parquetviews.DatasetParticipantIdentifiers,
	"message_recipients",
	"labels",
	"message_labels",
	"attachments",
	parquetviews.DatasetConversations,
	parquetviews.DatasetConversationParticipants,
	parquetviews.DatasetOwnerParticipants,
	parquetviews.DatasetParticipantClusters,
	parquetviews.DatasetPersonDisplayNames,
	identityindex.DatasetActivity,
	identityindex.DatasetPeople,
	identityindex.DatasetDomains,
	identityindex.DatasetExploreGroupTotals,
	identityindex.DatasetDomainMembers,
	identityindex.DatasetRelationshipDaily,
	identityindex.DatasetLogicalContributions,
	identityindex.DatasetTemperatureContributions,
	identityindex.DatasetMeetingGroups,
}

// OptionalParquetDirs are published by current builders but may be absent
// from older caches and fixtures; their views fall back to an empty schema.
var OptionalParquetDirs = []string{parquetviews.DatasetMessageRecords}
