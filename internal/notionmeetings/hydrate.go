package notionmeetings

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/meetingidentity"
)

const (
	sectionTranscript    = "transcript"
	UserLookupTimeout    = time.Minute
	maxHydrationDepth    = 32
	maxHydrationRequests = 256
	maxHydrationBytes    = 32 << 20
	maxHydrationBlocks   = 10000
)

type hydrationSource interface {
	RetrievePageMarkdown(ctx context.Context, pageID string, includeTranscript bool) (*MarkdownPage, error)
	RetrieveBlock(ctx context.Context, blockID string) (*Block, error)
	RetrieveBlockChildren(ctx context.Context, blockID, cursor string) (*BlockPage, error)
	ListUsers(ctx context.Context, cursor string) (*UserPage, error)
}

type blockTree struct {
	Root   *Block
	Blocks []Block
	Pages  []jsontext.Value
}

type HydratedMeeting struct {
	// With a users token, archived emails are recovered only for failed lookups.
	failedAttendeeIDs          map[string]bool
	keptRawTrees               map[string]jsontext.Value
	keptMarkdown               jsontext.Value
	Discovery                  MeetingNote
	MeetingBlock               *Block
	SummaryTree                blockTree
	NotesTree                  blockTree
	TranscriptTree             blockTree
	PageMarkdown               *MarkdownPage
	Summary                    string
	Notes                      string
	Transcript                 string
	Attendees                  []meetingarchive.Person
	AttendeeLabels             []string
	UnresolvedAttendeeIDs      []string
	AttendeeResolutionDegraded bool
	Warnings                   []string
	Incomplete                 []string
	MarkdownTranscriptFallback bool
	ResolvedUsers              []resolvedUser
}

type resolvedUser struct {
	ID            string   `json:"id"`
	Name          string   `json:"name,omitempty"`
	Email         string   `json:"email,omitempty"`
	EmailAliases  []string `json:"email_aliases,omitempty"`
	EmailVerified bool     `json:"email_verified,omitzero"`
}

// UserSource is used only for workspace members and guest identities.
type UserSource interface {
	RetrieveUser(ctx context.Context, id string) (*User, error)
}

// restoreKeptBlockIDs writes the block IDs of the kept sections into the raw
// discovery evidence. Evidence without meeting notes stays unchanged.
func (m *HydratedMeeting) restoreKeptBlockIDs() error {
	var discovery, notes, children map[string]jsontext.Value
	hasNotes := json.Unmarshal(m.Discovery.Raw, &discovery) == nil && json.Unmarshal(discovery["meeting_notes"], &notes) == nil && json.Unmarshal(notes["children"], &children) == nil
	if !hasNotes {
		return nil
	}
	var err error
	for name := range m.keptRawTrees {
		var id string
		switch name {
		case "summary":
			id = m.Discovery.MeetingNotes.Children.SummaryBlockID
		case "notes":
			id = m.Discovery.MeetingNotes.Children.NotesBlockID
		case sectionTranscript:
			id = m.Discovery.MeetingNotes.Children.TranscriptBlockID
		}
		if children[name+"_block_id"], err = json.Marshal(id); err != nil {
			return fmt.Errorf("encode %s block ID: %w", name, err)
		}
	}
	if notes["children"], err = json.Marshal(children, json.Deterministic(true)); err != nil {
		return fmt.Errorf("encode meeting sections: %w", err)
	}
	if discovery["meeting_notes"], err = json.Marshal(notes, json.Deterministic(true)); err != nil {
		return fmt.Errorf("encode meeting notes: %w", err)
	}
	raw, err := json.Marshal(discovery, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode meeting discovery: %w", err)
	}
	m.Discovery.Raw = raw
	return nil
}

type Hydrator struct {
	userSource       UserSource
	source           hydrationSource
	users            map[string]*User
	usersRead        bool
	usersUnavailable bool
	usersIncomplete  bool
	usersFailure     error
	requests         int
	bytes            int
	blocks           int
}

func NewHydrator(source hydrationSource) *Hydrator {
	return &Hydrator{source: source, users: map[string]*User{}}
}

// WithUserSource routes user requests to a separate credential.
func (h *Hydrator) WithUserSource(source UserSource) *Hydrator {
	h.userSource = source
	return h
}

func (h *Hydrator) Hydrate(ctx context.Context, meeting MeetingNote) (*HydratedMeeting, error) {
	if h == nil || h.source == nil {
		return nil, errors.New("notion meeting hydrator is unavailable")
	}
	if strings.TrimSpace(meeting.ID) == "" {
		return nil, errors.New("notion meeting query returned a blank block ID")
	}
	h.requests, h.bytes, h.blocks = 0, 0, 0

	meetingBlock, err := h.retrieveBlock(ctx, meeting.ID)
	if err != nil {
		return nil, fmt.Errorf("retrieve meeting-note block %s: %w", meeting.ID, err)
	}
	if meetingBlock.Object != "block" || meetingBlock.ID != meeting.ID || meetingBlock.Type != "meeting_notes" {
		return nil, fmt.Errorf("%w: retrieved meeting-note block has unexpected identity or type", ErrMalformedResponse)
	}
	if strings.TrimSpace(meeting.Parent.PageID) == "" {
		meeting.Parent = meetingBlock.Parent
	}
	result := &HydratedMeeting{Discovery: meeting, MeetingBlock: meetingBlock}
	children := meeting.MeetingNotes.Children
	sections := []struct {
		name, id string
		tree     *blockTree
		text     *string
	}{
		{"summary", children.SummaryBlockID, &result.SummaryTree, &result.Summary},
		{"notes", children.NotesBlockID, &result.NotesTree, &result.Notes},
		{sectionTranscript, children.TranscriptBlockID, &result.TranscriptTree, &result.Transcript},
	}
	for _, section := range sections {
		if section.id == "" {
			continue
		}
		if h.blocks >= maxHydrationBlocks {
			result.markIncomplete(section.name, "limit: block count limit")
			continue
		}
		*section.tree, err = h.readTree(ctx, section.id)
		if err != nil {
			reason := incompleteReason(ctx, err)
			if reason == "" {
				err = fmt.Errorf("hydrate %s block %s: %w", section.name, section.id, err)
				if len(result.Incomplete) > 0 {
					return result, err
				}
				return nil, err
			}
			result.markIncomplete(section.name, reason)
			continue
		}
		*section.text = renderTree(*section.tree)
	}

	if err := h.hydratePageMarkdown(ctx, result); err != nil {
		if len(result.Incomplete) > 0 {
			return result, err
		}
		return nil, err
	}

	if err := h.resolveAttendees(ctx, result); err != nil {
		if len(result.Incomplete) > 0 {
			return result, err
		}
		return nil, err
	}
	return result, nil
}

//nolint:nilerr // budget exhaustion marks the transcript incomplete for retry
func (h *Hydrator) hydratePageMarkdown(ctx context.Context, result *HydratedMeeting) error {
	pageID := strings.TrimSpace(result.Discovery.Parent.PageID)
	if pageID == "" || strings.TrimSpace(result.Transcript) != "" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := h.reserveRequest(); err != nil {
		result.markIncomplete(sectionTranscript, "limit: request or byte limit")
		return nil
	}
	page, err := h.source.RetrievePageMarkdown(ctx, pageID, true)
	if err != nil {
		if ctx.Err() == nil && (transcriptTemporarilyUnavailable(err) || errors.Is(err, ErrMalformedResponse)) {
			result.markIncomplete(sectionTranscript, "markdown")
			return nil
		}
		return fmt.Errorf("retrieve Notion page Markdown: %w", err)
	}
	if err := h.reserveBytes(page.Raw); err != nil {
		result.markIncomplete(sectionTranscript, "limit: byte limit")
		return nil
	}
	result.PageMarkdown = page
	result.reconcileMarkdown(page)
	return nil
}

func (h *Hydrator) retrieveBlock(ctx context.Context, id string) (*Block, error) {
	if err := h.reserveRequest(); err != nil {
		return nil, err
	}
	block, err := h.source.RetrieveBlock(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := h.reserveBytes(block.Raw); err != nil {
		return nil, err
	}
	return block, nil
}

func (h *Hydrator) readTree(ctx context.Context, id string) (blockTree, error) {
	root, err := h.retrieveBlock(ctx, id)
	if err != nil {
		if errors.Is(err, ErrMalformedResponse) && ctx.Err() == nil {
			return blockTree{}, &sectionReadError{reason: "provider", err: err}
		}
		return blockTree{}, err
	}
	tree := blockTree{Root: root, Blocks: []Block{*root}}
	h.blocks++
	if h.blocks > maxHydrationBlocks {
		return blockTree{}, hydrationLimit("block")
	}
	if root.HasChildren {
		if err := h.readChildren(ctx, root.ID, 1, &tree); err != nil {
			return blockTree{}, err
		}
	}
	return tree, nil
}

func (h *Hydrator) readChildren(ctx context.Context, blockID string, depth int, tree *blockTree) error {
	if depth > maxHydrationDepth {
		return hydrationLimit("depth")
	}
	cursor := ""
	seen := map[string]struct{}{}
	for {
		if err := h.reserveRequest(); err != nil {
			return err
		}
		page, err := h.source.RetrieveBlockChildren(ctx, blockID, cursor)
		if err != nil {
			if (cursor != "" || errors.Is(err, ErrMalformedResponse)) && ctx.Err() == nil && !permanentProviderError(err) {
				return &sectionReadError{reason: "pagination", err: err}
			}
			return err
		}
		if err := h.reserveBytes(page.Raw); err != nil {
			return err
		}
		tree.Pages = append(tree.Pages, append(jsontext.Value(nil), page.Raw...))
		for _, child := range page.Results {
			h.blocks++
			if h.blocks > maxHydrationBlocks {
				return hydrationLimit("block")
			}
			if child.Type == "meeting_notes" {
				continue
			}
			tree.Blocks = append(tree.Blocks, child)
			if child.HasChildren {
				if err := h.readChildren(ctx, child.ID, depth+1, tree); err != nil {
					return err
				}
			}
		}
		if !page.HasMore {
			return nil
		}
		next := strings.TrimSpace(page.NextCursor)
		if next == "" {
			return &sectionReadError{reason: "pagination", err: fmt.Errorf("notion child block %s has_more without next_cursor", blockID)}
		}
		if _, duplicate := seen[next]; duplicate {
			return &sectionReadError{reason: "pagination", err: fmt.Errorf("notion child block %s returned repeated child cursor %q", blockID, next)}
		}
		seen[next] = struct{}{}
		cursor = next
	}
}

func (h *Hydrator) resolveAttendees(ctx context.Context, result *HydratedMeeting) error {
	if h.userSource == nil && !h.usersRead {
		cursor := ""
		seen := map[string]struct{}{}
		for {
			if err := h.reserveRequest(); err != nil {
				if len(result.Incomplete) == 0 {
					return err
				}
				result.AttendeeResolutionDegraded = true
				result.Warnings = append(result.Warnings, "Notion User Information lookup deferred: hydration limit reached")
				break
			}
			page, err := h.source.ListUsers(ctx, cursor)
			if err != nil {
				if errors.Is(err, ErrUnauthorized) || errors.Is(err, context.Canceled) ||
					errors.Is(err, context.DeadlineExceeded) {
					return err
				}
				h.usersUnavailable = true
				h.usersFailure = err
				h.usersRead = true
				break
			}
			if err := h.reserveBytes(page.Raw); err != nil {
				return err
			}
			for i := range page.Results {
				user := &page.Results[i]
				h.users[user.ID] = user
			}
			if !page.HasMore {
				h.usersRead = true
				break
			}
			next := strings.TrimSpace(page.NextCursor)
			if next == "" {
				h.usersUnavailable = true
				h.usersIncomplete = true
				h.usersFailure = errors.New("has_more without next_cursor")
				h.usersRead = true
				break
			}
			if _, duplicate := seen[next]; duplicate {
				h.usersUnavailable = true
				h.usersIncomplete = true
				h.usersFailure = fmt.Errorf("repeated cursor %q", next)
				h.usersRead = true
				break
			}
			seen[next] = struct{}{}
			cursor = next
		}
	}
	if h.userSource == nil && h.usersUnavailable {
		result.AttendeeResolutionDegraded = true
		if h.usersIncomplete {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("Notion User Information pagination was incomplete: %v", h.usersFailure))
		} else if errors.Is(h.usersFailure, ErrUserInformation) {
			result.Warnings = append(result.Warnings, "Notion User Information access unavailable; attendee emails were not resolved")
		} else {
			result.Warnings = append(result.Warnings,
				fmt.Sprintf("Notion User Information lookup failed: %v; attendee emails were not resolved", h.usersFailure))
		}
	}

	if h.userSource != nil {
		result.failedAttendeeIDs = map[string]bool{}
	}
	for _, id := range result.Discovery.MeetingNotes.CalendarEvent.Attendees {
		user := h.users[id]
		if h.userSource != nil {
			var err error
			user, err = h.lookupUser(ctx, id)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				if len(result.failedAttendeeIDs) == 0 {
					result.Warnings = append(result.Warnings, fmt.Sprintf("Notion attendee lookup failed: %v; preserved meeting content", err))
				}
				result.failedAttendeeIDs[id] = true
				result.AttendeeResolutionDegraded = true
			}
		}
		label := id
		if user != nil && strings.TrimSpace(user.Name) != "" {
			label = strings.TrimSpace(user.Name)
		}
		result.AttendeeLabels = append(result.AttendeeLabels, label)
		if user == nil || !user.Person.EmailVerified || strings.TrimSpace(user.Person.Email) == "" {
			result.UnresolvedAttendeeIDs = append(result.UnresolvedAttendeeIDs, id)
			continue
		}
		result.Attendees = append(result.Attendees, meetingarchive.Person{
			Name: strings.TrimSpace(user.Name), Email: meetingidentity.Normalize(user.Person.Email), Anchor: userAnchor(id),
		})
		result.ResolvedUsers = append(result.ResolvedUsers, resolvedUser{
			ID: id, Name: strings.TrimSpace(user.Name), Email: meetingidentity.Normalize(user.Person.Email), EmailVerified: true,
		})
	}
	return nil
}

// lookupUser shares successful responses and service failures across this import.
func (h *Hydrator) lookupUser(ctx context.Context, id string) (*User, error) {
	if user, cached := h.users[id]; cached {
		if user == nil {
			return nil, errors.New("notion attendee information is unavailable")
		}
		return user, nil
	}
	if h.usersUnavailable {
		return nil, h.usersFailure
	}
	if err := h.reserveRequest(); err != nil {
		return nil, err
	}
	lookupCtx, cancel := context.WithTimeout(ctx, UserLookupTimeout)
	user, err := h.userSource.RetrieveUser(lookupCtx, id)
	cancel()
	if err != nil {
		var apiErr *APIError
		if errors.Is(err, ErrMalformedResponse) || errors.As(err, &apiErr) && apiErr.Status == 404 {
			h.users[id] = nil
		} else {
			h.usersUnavailable, h.usersFailure = true, err
		}
		return nil, err
	}
	if err := h.reserveBytes(user.Raw); err != nil {
		return nil, err
	}
	h.users[id] = user
	return user, nil
}

func (h *Hydrator) reserveRequest() error {
	if h.requests >= maxHydrationRequests || h.bytes >= maxHydrationBytes {
		return hydrationLimit("request or byte")
	}
	h.requests++
	return nil
}

func (h *Hydrator) reserveBytes(raw []byte) error {
	h.bytes += len(raw)
	if h.bytes > maxHydrationBytes {
		return hydrationLimit("byte")
	}
	return nil
}

func renderTree(tree blockTree) string {
	lines := make([]string, 0, len(tree.Blocks))
	for _, block := range tree.Blocks {
		text := strings.TrimSpace(block.PlainText())
		if checked := block.content.Checked; block.Type == "to_do" && checked != nil {
			marker := "- [ ]"
			if *checked {
				marker = "- [x]"
			}
			text = strings.TrimSpace(marker + " " + text)
		}
		if text == "" {
			continue
		}
		switch block.Type {
		case "bulleted_list_item":
			text = "- " + text
		case "numbered_list_item":
			text = "1. " + text
		case "quote":
			text = "> " + text
		}
		lines = append(lines, text)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

type sectionReadError struct {
	reason string
	err    error
}

func (e *sectionReadError) Error() string { return e.err.Error() }
func (e *sectionReadError) Unwrap() error { return e.err }
func hydrationLimit(kind string) error {
	return &sectionReadError{reason: "limit", err: fmt.Errorf("notion meeting hydration exceeded %s limit", kind)}
}

// reconcileMarkdown uses complete page Markdown as a transcript fallback.
func (m *HydratedMeeting) reconcileMarkdown(page *MarkdownPage) {
	markdown := extractMarkdownTranscript(page.Markdown)
	complete := !page.Truncated && len(page.UnknownBlockIDs) == 0
	switch {
	case !complete:
		m.markIncomplete(sectionTranscript, "markdown")
	case markdown != "":
		m.Transcript = markdown
		m.MarkdownTranscriptFallback = true
		m.Warnings = append(m.Warnings, "used page Markdown transcript")
	}
}

func (m *HydratedMeeting) markIncomplete(section, reason string) {
	if !slices.Contains(m.Incomplete, section) {
		m.Incomplete = append(m.Incomplete, section)
	}
	m.Warnings = append(m.Warnings, section+" incomplete: "+reason)
}
func permanentProviderError(err error) bool {
	var api *APIError
	return errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != 404 && api.Status != 429
}
func incompleteReason(ctx context.Context, err error) string {
	if ctx.Err() != nil {
		return ""
	}
	if section, ok := errors.AsType[*sectionReadError](err); ok {
		if section.reason == "limit" {
			return "limit: " + section.err.Error()
		}
		return section.reason
	}
	if transcriptTemporarilyUnavailable(err) {
		return "provider"
	}
	return ""
}
func transcriptTemporarilyUnavailable(err error) bool {
	if errors.Is(err, ErrRateLimited) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET) {
		return true
	}
	if api, ok := errors.AsType[*APIError](err); ok {
		return api.Status >= 500 && api.Status < 600 || api.Status == 404 && api.Code == "object_not_found"
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.EOF)
}

func extractMarkdownTranscript(markdown string) string {
	lines := strings.Split(strings.ReplaceAll(markdown, "\r\n", "\n"), "\n")
	for index, line := range lines {
		headingLevel, heading, isHeading := markdownHeading(line)
		if !isHeading {
			heading = strings.TrimSpace(line)
		}
		inline, found := transcriptMarker(heading)
		if !found {
			continue
		}
		if inline != "" {
			return inline
		}
		end := len(lines)
		if !isHeading {
			headingLevel = 6
		}
		for next := index + 1; next < len(lines); next++ {
			level, _, ok := markdownHeading(lines[next])
			if ok && level <= headingLevel {
				end = next
				break
			}
		}
		return strings.TrimSpace(strings.Join(lines[index+1:end], "\n"))
	}
	return ""
}

func markdownHeading(line string) (int, string, bool) {
	trimmed := strings.TrimSpace(line)
	level := 0
	for level < len(trimmed) && trimmed[level] == '#' {
		level++
	}
	if level == 0 || level > 6 || (level < len(trimmed) && trimmed[level] != ' ' && trimmed[level] != '\t') {
		return 0, "", false
	}
	heading := strings.TrimSpace(trimmed[level:])
	heading = strings.TrimSpace(strings.TrimRight(heading, "#"))
	return level, heading, true
}

func transcriptMarker(value string) (string, bool) {
	label := strings.TrimSpace(value)
	inline := ""
	if colon := strings.Index(label, ":"); colon >= 0 {
		inline = strings.TrimSpace(label[colon+1:])
		label = strings.TrimSpace(label[:colon])
	}
	if !strings.EqualFold(label, "transcript") {
		return "", false
	}
	return inline, true
}

func parseNotionTime(value string) time.Time {
	parsed, _ := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
	return parsed
}
