package actions

import (
	"go.kenn.io/msgvault/internal/query"
)

// SearchMode represents the active message search strategy.
type SearchMode int

const (
	SearchModeFast     SearchMode = iota // Parquet metadata only (subject, sender, recipient)
	SearchModeDeep                       // SQLite FTS5 (includes body text)
	SearchModeSemantic                   // Hybrid lexical/vector ranking through the daemon
)

// EmailMessageType scopes the original TUI mode to email records. The shared
// query datasets also contain meetings and text messages, so every Email-mode
// query must carry this explicit constraint. Query engines interpret "email"
// as typed email plus legacy NULL/empty message_type rows.
const EmailMessageType = "email"

// EmailScopedMessageFilter applies the Email-mode contract at the engine
// boundary. Keeping this out of hasDrillFilter means the mandatory mode scope
// does not make every top-level view look like a user-selected drill-down.
func EmailScopedMessageFilter(filter query.MessageFilter) query.MessageFilter {
	filter.MessageType = EmailMessageType
	return filter
}
