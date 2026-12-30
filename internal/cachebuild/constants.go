package cachebuild

// Analytics dataset / SQLite table names: the Parquet subdirectory under
// analytics/, the source table in build-cache and repair-encoding queries,
// and the entity label in stats output. JSON response fields and CLI flag
// names that happen to share these strings use their own literals/constants,
// so renaming a storage entity cannot silently change an external contract.
const (
	TableMessages                 = "messages"
	TableLabels                   = "labels"
	TableAttachments              = "attachments"
	tableMessageRecords           = "message_records"
	tablePersonDisplayNames       = "person_display_names"
	TableParticipants             = "participants"
	tableParticipantIdentifiers   = "participant_identifiers"
	TableConversations            = "conversations"
	tableConversationParticipants = "conversation_participants"
	tableOwnerParticipants        = "owner_participants"
	tableParticipantClusters      = "participant_clusters"
)
