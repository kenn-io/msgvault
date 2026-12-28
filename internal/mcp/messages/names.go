package messages

const (
	ToolSearchMessages          = "search_messages"
	ToolSearchMetadata          = "search_metadata"
	ToolSearchMessageBodies     = "search_message_bodies"
	ToolSemanticSearchMessages  = "semantic_search_messages"
	ToolGetMessage              = "get_message"
	ToolListMessages            = "list_messages"
	ToolGetStats                = "get_stats"
	ToolAggregate               = "aggregate"
	ToolSearchByDomains         = "search_by_domains"
	ToolFindSimilarMessages     = "find_similar_messages"
	ToolSearchVisualAttachments = "search_visual_attachments"
	ToolSearchInMessage         = "search_in_message"
	ToolSearchPersonFiles       = "search_person_files"
)

// search_message_bodies/search_in_message mode values (wire format).
const (
	SearchModeKeyword = "keyword"
	SearchModeVector  = "vector"
	SearchModeHybrid  = "hybrid"
)
