package mcp

import "strings"

// ArchiveFamilies describes source and integration families present in an archive.
// A nil snapshot preserves the catalog for embedders without archive discovery.
type ArchiveFamilies struct {
	Calendar, CalendarRecords, Meetings, Chat, Slack, Drafts, CardDAV, Kata bool
	// CardDAVSaved also counts orphaned saved connections, whose stored books,
	// runs and conflicts remain readable, and book roles writable, without a
	// configured connection.
	CardDAVSaved bool
}

func (f *ArchiveFamilies) allows(name string) bool {
	if f == nil {
		return true
	}
	switch {
	case strings.HasPrefix(name, "calendar_"):
		return f.Calendar
	case strings.HasPrefix(name, "draft_"):
		return f.Drafts
	case strings.Contains(name, "_kata_") || name == ToolGetPersonAgenda:
		return f.Kata
	case strings.Contains(name, "_slack_"):
		return f.Slack
	}
	switch name {
	case ToolListCalendarEvents:
		return f.Calendar || f.CalendarRecords
	case ToolGetMeetingRecord, ToolSuggestMeetingLinks, ToolLinkMeeting, ToolUnlinkMeeting, ToolResetMeetingLink:
		return f.Meetings || f.Calendar || f.CalendarRecords
	case ToolGetMeetingContext, ToolListMeetingActionItems, ToolGetMeetingMetrics:
		return f.Meetings
	case ToolFindChat:
		return f.Chat
	case ToolGetCardDAVPublication, ToolPreviewCardDAVPublication, ToolApproveCardDAVPublication, ToolSyncCardDAV, ToolGetCardDAVSyncStatus,
		"resolve_carddav_conflict", "unpublish_carddav_person":
		return f.CardDAV
	}
	return !strings.Contains(name, "_carddav_") || f.CardDAVSaved
}
