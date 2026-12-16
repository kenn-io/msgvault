package store

// ConversationGroupSQL resolves a trusted archive conversation ID expression.
// Apply policy to the physical room before using this key for aggregation.
func ConversationGroupSQL(id string) string {
	return "COALESCE((SELECT cr.terminal_id FROM conversation_replacements cr WHERE cr.conversation_id = " + id + "), " + id + ")"
}

// GroupRoomVisibleSQL preserves the visibility of unlinked archival details.
// A link never authorizes including a Cold room in another room's view.
func GroupRoomVisibleSQL(alias string) string {
	return `(NOT EXISTS (SELECT 1 FROM conversation_replacements cr
     WHERE cr.conversation_id=` + alias + `.id OR cr.terminal_id=` + alias + `.id)
     OR ` + FullConversationWhere(alias) + `)`
}

// ConversationMembersSQL accepts one trusted archive ID expression or bind.
// Starting with the sparse reverse index keeps timeline lookups on the
// physical messages.conversation_id index.
func ConversationMembersSQL(id string) string {
	return `SELECT id FROM (` + conversationRoomsSQL(ConversationGroupSQL("requested.id"), id) + `) AS eligible_rooms`
}

// A chunk of already resolved terminal IDs can use the same lookup.
func conversationRoomsSQL(groupID, ids string) string {
	return conversationRoomIDsSQL(groupID, ids) + `
 SELECT room.id, room_ids.group_id FROM room_ids JOIN conversations room ON room.id=room_ids.id
 WHERE ` + GroupRoomVisibleSQL("room")
}

// Operator reports also need the physical members that policy excludes.
func conversationRoomIDsSQL(groupID, ids string) string {
	return `WITH target AS (
    SELECT ` + groupID + ` AS id FROM conversations requested WHERE requested.id IN (` + ids + `)
 ), room_ids AS (
    SELECT id, id AS group_id FROM target
    UNION ALL
    SELECT cr.conversation_id, cr.terminal_id FROM conversation_replacements cr
    JOIN target ON target.id=cr.terminal_id
 )`
}
