package api

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/verification"
)

// MessageBodyLoader supplies complete message context in the caller's snapshot.
type MessageBodyLoader interface {
	PopulateMessageBodiesContext(ctx context.Context, messages []store.APIMessage) error
}

// verificationWithheld classifies complete messages in the authorized snapshot.
// A nil map means the caller has authority to read verification content.
func (s *Server) verificationWithheld(w http.ResponseWriter, r *http.Request, ids []int64) (map[int64]bool, bool) {
	if !s.withholdsVerification(r) {
		return nil, true
	}
	withheld, err := s.classifyVerification(r.Context(), ids)
	if err != nil {
		writeAPIHTTPError(w, newAPIHTTPError(503, "source_scope_unavailable", "Message content classification is unavailable"))
		return nil, false
	}
	return withheld, true
}

var errVerificationUnavailable = errors.New("message content classification is unavailable")

func (s *Server) classifyVerification(ctx context.Context, ids []int64) (map[int64]bool, error) {
	loader, ok := s.store.(MessageBodyLoader)
	withheld := make(map[int64]bool, len(ids))
	// Only one page of bodies is held at a time; verdicts outlive their batch.
	for start := 0; start < len(ids); start += maxPageSize {
		messages := make([]store.APIMessage, min(maxPageSize, len(ids)-start))
		for i := range messages {
			messages[i].ID = ids[start+i]
		}
		if !ok || loader.PopulateMessageBodiesContext(ctx, messages) != nil {
			return nil, errVerificationUnavailable
		}
		results := make([]bool, len(messages))
		var wg sync.WaitGroup
		for i, msg := range messages {
			wg.Go(func() {
				results[i] = HasVerificationContent(msg)
			})
		}
		wg.Wait()
		for i, msg := range messages {
			withheld[msg.ID] = results[i]
		}
	}
	return withheld, nil
}

// HasVerificationContent classifies a message that PopulateMessageBodiesContext
// completed.
func HasVerificationContent(msg store.APIMessage) bool {
	content := messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML, len(msg.Attachments), func(i int) string { return msg.Attachments[i].Filename })
	return verification.Is(content) || mailrecords.WithholdsImported(content, msg.ImportedRecords)
}

func (s *Server) analyzeVerificationFields(ctx context.Context, ids []int64) (map[int64]verification.FieldChecker, error) {
	loader, ok := s.store.(MessageBodyLoader)
	unique := make([]int64, 0, len(ids))
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id != 0 && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	checkers := make(map[int64]verification.FieldChecker, len(unique))
	// Only one page of bodies is held at a time; compact field checkers outlive their batch.
	for start := 0; start < len(unique); start += maxPageSize {
		messages := make([]store.APIMessage, min(maxPageSize, len(unique)-start))
		for i := range messages {
			messages[i].ID = unique[start+i]
		}
		if !ok || loader.PopulateMessageBodiesContext(ctx, messages) != nil {
			return nil, errVerificationUnavailable
		}
		results := make([]verification.FieldChecker, len(messages))
		var wg sync.WaitGroup
		for i, msg := range messages {
			wg.Go(func() {
				filename := func(j int) string { return msg.Attachments[j].Filename }
				checker := verification.Analyze(messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML, len(msg.Attachments), filename))
				// Calendar sync stores raw HTML descriptions in BodyText with BodyHTML empty;
				// also analyze BodyText as HTML without losing plaintext angle-bracketed codes.
				if strings.ContainsAny(msg.BodyText, "<&") {
					checker = checker.Merge(verification.Analyze(messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, "", msg.BodyText, len(msg.Attachments), filename)))
				}
				results[i] = checker
			})
		}
		wg.Wait()
		for i, msg := range messages {
			checkers[msg.ID] = results[i]
		}
	}
	return checkers, nil
}

func (s *Server) maskCalendarOccurrencesContext(ctx context.Context, occurrences []store.CalendarOccurrence) error {
	if len(occurrences) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(occurrences)*2)
	for _, row := range occurrences {
		ids = append(ids, row.MessageID)
		if row.SubjectOriginID != 0 {
			ids = append(ids, row.SubjectOriginID)
		}
		if row.SeriesMessageID != 0 {
			ids = append(ids, row.SeriesMessageID)
		}
	}
	checkers, err := s.analyzeVerificationFields(ctx, ids)
	if err != nil {
		return err
	}
	for i := range occurrences {
		row := &occurrences[i]
		own := checkers[row.MessageID]
		origin := checkers[row.SubjectOriginID]
		series := checkers[row.SeriesMessageID]
		if own.Withholds(row.Subject) ||
			row.SubjectOriginID != 0 && origin.Withholds(row.Subject) ||
			row.SeriesMessageID != 0 && row.SeriesMessageID != row.MessageID && series.Withholds(row.Subject) {
			row.Subject = verification.Masked
		}
		for j := range row.Attendees {
			attendee := &row.Attendees[j]
			for _, field := range []*string{&attendee.Email, &attendee.DisplayName} {
				if own.Withholds(*field) || row.SeriesMessageID != 0 && row.SeriesMessageID != row.MessageID && series.Withholds(*field) {
					*field = verification.Masked
				}
			}
		}
	}
	return nil
}

func (s *Server) maskCalendarOccurrences(w http.ResponseWriter, r *http.Request, occurrences []store.CalendarOccurrence) bool {
	if !s.withholdsVerification(r) || len(occurrences) == 0 {
		return true
	}
	if err := s.maskCalendarOccurrencesContext(r.Context(), occurrences); err != nil {
		writeAPIHTTPError(w, newAPIHTTPError(503, "source_scope_unavailable", "Message content classification is unavailable"))
		return false
	}
	return true
}

func messageVerificationContent(subject, snippet, title, text, html string, attachments int, filename func(int) string) verification.Content {
	names := make([]string, attachments)
	for i := range names {
		names[i] = filename(i)
	}
	return verification.Content{Subject: subject, Snippet: snippet, Title: title, Filenames: names, Text: text, HTML: html}
}

func (s *Server) withholdsVerification(r *http.Request) bool {
	grant := s.requestAuthentication(r).Grant
	return grant != nil && !grant.HasPermission(agentgrant.PermissionVerificationRead)
}

func withholdRows[T any](s *Server, w http.ResponseWriter, r *http.Request, rows []T, id func(*T) int64, mask func(*T)) (map[int64]bool, bool) {
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = id(&rows[i])
	}
	withheld, ok := s.verificationWithheld(w, r, ids)
	if ok {
		for i := range rows {
			if withheld[id(&rows[i])] {
				mask(&rows[i])
			}
		}
	}
	return withheld, ok
}

// foreignContactReader finds contact details that a source scope does not cover.
type foreignContactReader interface {
	ForeignContactValuesContext(ctx context.Context, messageIDs []int64) (map[int64]store.ForeignContactValues, error)
}

// foreignContacts returns the names and phone numbers to leave out of each
// message, because only accounts outside the caller's sources provide them.
func (s *Server) foreignContacts(ctx context.Context, ids ...int64) (map[int64]store.ForeignContactValues, error) {
	if !sourcescope.Restricted(ctx) {
		return map[int64]store.ForeignContactValues{}, nil
	}
	reader, ok := s.store.(foreignContactReader)
	if !ok {
		return nil, errVerificationUnavailable
	}
	values, err := reader.ForeignContactValuesContext(ctx, ids)
	if err != nil {
		s.logger.Error("check contact details against source scope", "error", err)
		return nil, errVerificationUnavailable
	}
	return values, nil
}

func cleanContactAddresses(addresses []query.Address, foreign store.ForeignContactValues) {
	for i := range addresses {
		addresses[i].Name, addresses[i].Email = foreign.Clean(addresses[i].Name, addresses[i].Email)
	}
}

func cleanContactLabels(labels []string, foreign store.ForeignContactValues) {
	for i := range labels {
		labels[i] = foreign.CleanLabel(labels[i])
	}
}

// cleanSender applies foreign to the separate fields of a sender.
func cleanSender(name, email, phone *string, foreign store.ForeignContactValues) {
	address := *email
	if address == "" {
		address = *phone
	}
	*name, _ = foreign.Clean(*name, address)
	_, *email = foreign.Clean("", *email)
	_, *phone = foreign.Clean("", *phone)
}

// maskForeignContacts applies foreignContacts to each row.
func maskForeignContacts[T any](s *Server, w http.ResponseWriter, r *http.Request, rows []T, id func(*T) int64, mask func(*T, store.ForeignContactValues)) bool {
	ids := make([]int64, len(rows))
	for i := range rows {
		ids[i] = id(&rows[i])
	}
	foreign, err := s.foreignContacts(r.Context(), ids...)
	if err != nil {
		writeAPIHTTPError(w, newAPIHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Contact details could not be checked against the granted sources"))
		return false
	}
	for i := range rows {
		if values, ok := foreign[id(&rows[i])]; ok {
			mask(&rows[i], values)
		}
	}
	return true
}

func (s *Server) maskMessageSummaries(w http.ResponseWriter, r *http.Request, rows []MessageSummary, contexts []BodySearchContext) bool {
	return s.maskMessageSummariesWithHandler(w, r, rows, contexts, s.writeIfContextError)
}

func (s *Server) maskMessageSummariesWithHandler(w http.ResponseWriter, r *http.Request, rows []MessageSummary, contexts []BodySearchContext, handleContextError func(http.ResponseWriter, error) bool) bool {
	if !fillMessageMarksWithHandler(s, w, r, rows, func(row *MessageSummary) int64 { return row.ID }, func(row *MessageSummary, m store.MessageMarks) {
		row.IsDraft, row.IsEdited, row.Reactions = m.IsDraft, m.IsEdited, m.Reactions
		row.ReplyToMessageID, row.AttachmentNames = m.ReplyToMessageID, m.AttachmentNames
		row.AttachmentCount = &m.AttachmentCount
	}, handleContextError) {
		return false
	}
	if !maskForeignContacts(s, w, r, rows, func(row *MessageSummary) int64 { return row.ID }, removeForeignFromSummary) {
		return false
	}
	withheld, ok := withholdRows(s, w, r, rows, func(row *MessageSummary) int64 { return row.ID }, func(row *MessageSummary) {
		for j := range row.AttachmentNames {
			row.AttachmentNames[j] = verification.Masked
		}
		row.Subject, row.Snippet = verification.Masked, verification.Masked
	})
	for i := range contexts {
		if withheld[contexts[i].MessageID] {
			for j := range contexts[i].ContextSnippets {
				contexts[i].ContextSnippets[j] = verification.Masked
			}
		}
	}
	return ok
}

func maskForeignStoreMessages(s *Server, w http.ResponseWriter, r *http.Request, messages []store.APIMessage) bool {
	return maskForeignContacts(s, w, r, messages, func(message *store.APIMessage) int64 { return message.ID }, func(message *store.APIMessage, foreign store.ForeignContactValues) {
		removeForeignFromStoreMessage(&message, foreign)
	})
}

func removeForeignFromStoreMessage(row **store.APIMessage, foreign store.ForeignContactValues) {
	msg := *row
	msg.From = foreign.CleanLabel(msg.From)
	cleanSender(&msg.FromName, &msg.FromEmail, &msg.FromPhone, foreign)
	for _, labels := range [][]string{msg.To, msg.Cc, msg.Bcc} {
		cleanContactLabels(labels, foreign)
	}
	for i := range msg.ToParticipants {
		msg.ToParticipants[i].Display = foreign.CleanLabel(msg.ToParticipants[i].Display)
	}
}

func removeForeignFromSummary(row *MessageSummary, foreign store.ForeignContactValues) {
	row.From = foreign.CleanLabel(row.From)
	cleanSender(&row.FromName, &row.FromEmail, &row.FromPhone, foreign)
	for _, labels := range [][]string{row.To, row.Cc, row.Bcc} {
		cleanContactLabels(labels, foreign)
	}
	if row.Recipients != nil {
		for _, addresses := range [][]query.Address{row.Recipients.To, row.Recipients.Cc, row.Recipients.Bcc} {
			cleanContactAddresses(addresses, foreign)
		}
	}
}

func (s *Server) maskQuerySummaries(w http.ResponseWriter, r *http.Request, rows []query.MessageSummary) bool {
	if !s.fillQuerySummaryMarks(w, r, rows) {
		return false
	}
	if !maskForeignContacts(s, w, r, rows, func(row *query.MessageSummary) int64 { return row.ID }, func(row *query.MessageSummary, foreign store.ForeignContactValues) {
		cleanSender(&row.FromName, &row.FromEmail, &row.FromPhone, foreign)
		for _, addresses := range [][]query.Address{row.To, row.Cc, row.Bcc} {
			cleanContactAddresses(addresses, foreign)
		}
	}) {
		return false
	}
	_, ok := withholdRows(s, w, r, rows, func(row *query.MessageSummary) int64 { return row.ID }, func(row *query.MessageSummary) {
		row.Subject, row.Snippet, row.MatchSnippet, row.ConversationTitle = verification.Masked, verification.Masked, verification.Masked, verification.Masked
		for j := range row.BodyContextSnippets {
			row.BodyContextSnippets[j] = verification.Masked
		}
		for j := range row.AttachmentNames {
			row.AttachmentNames[j] = verification.Masked
		}
	})
	if ok {
		for i := range rows {
			rows[i].ConversationTitle = sourcescope.ConversationTitle(r.Context(), rows[i].SourceID, rows[i].ConversationTitle)
		}
	}
	return ok
}

func (s *Server) maskThread(w http.ResponseWriter, r *http.Request, rows []query.ThreadMessage) bool {
	if !fillMessageMarks(s, w, r, rows, func(row *query.ThreadMessage) int64 { return row.ID }, func(row *query.ThreadMessage, m store.MessageMarks) {
		row.IsDraft, row.IsEdited, row.Reactions = m.IsDraft, m.IsEdited, m.Reactions
		row.ReplyToMessageID, row.AttachmentNames = m.ReplyToMessageID, m.AttachmentNames
	}) {
		return false
	}
	if !maskForeignContacts(s, w, r, rows, func(row *query.ThreadMessage) int64 { return row.ID }, func(row *query.ThreadMessage, foreign store.ForeignContactValues) {
		for _, addresses := range [][]query.Address{row.From, row.To, row.Cc} {
			cleanContactAddresses(addresses, foreign)
		}
	}) {
		return false
	}
	_, ok := withholdRows(s, w, r, rows, func(row *query.ThreadMessage) int64 { return row.ID }, func(row *query.ThreadMessage) {
		row.Subject = verification.Masked
		for i := range row.AttachmentNames {
			row.AttachmentNames[i] = verification.Masked
		}
	})
	return ok
}

func (s *Server) maskMessageDetail(w http.ResponseWriter, r *http.Request, msg *query.MessageDetail) bool {
	if !fillMessageMarks(s, w, r, []*query.MessageDetail{msg}, func(row **query.MessageDetail) int64 { return (*row).ID }, func(row **query.MessageDetail, m store.MessageMarks) {
		(*row).IsDraft, (*row).IsEdited, (*row).Reactions = m.IsDraft, m.IsEdited, m.Reactions
	}) {
		return false
	}
	if !maskForeignContacts(s, w, r, []*query.MessageDetail{msg}, func(msg **query.MessageDetail) int64 { return (*msg).ID }, func(msg **query.MessageDetail, foreign store.ForeignContactValues) {
		for _, addresses := range [][]query.Address{(*msg).From, (*msg).To, (*msg).Cc, (*msg).Bcc} {
			cleanContactAddresses(addresses, foreign)
		}
	}) {
		return false
	}
	if s.withholdsVerification(r) {
		content := messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML, len(msg.Attachments), func(i int) string { return msg.Attachments[i].Filename })
		if verification.Is(content) || mailrecords.WithholdsImported(content, msg.ImportedRecords) {
			msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML = verification.Masked, verification.Masked, verification.Masked, verification.Masked, ""
			msg.ImportedRecords = nil
			for i := range msg.Attachments {
				msg.Attachments[i].Filename = verification.Masked
				msg.Attachments[i].URL = ""
			}
		}
	}
	msg.ConversationTitle = sourcescope.ConversationTitle(r.Context(), msg.SourceID, msg.ConversationTitle)
	return true
}

func (s *Server) maskStoreMessage(w http.ResponseWriter, r *http.Request, msg *store.APIMessage) bool {
	if !fillMessageMarks(s, w, r, []*store.APIMessage{msg}, func(row **store.APIMessage) int64 { return (*row).ID }, func(row **store.APIMessage, m store.MessageMarks) {
		(*row).IsDraft, (*row).IsEdited, (*row).Reactions = m.IsDraft, m.IsEdited, m.Reactions
	}) {
		return false
	}
	if !maskForeignContacts(s, w, r, []*store.APIMessage{msg}, func(msg **store.APIMessage) int64 { return (*msg).ID }, removeForeignFromStoreMessage) {
		return false
	}
	if s.withholdsVerification(r) {
		content := messageVerificationContent(msg.Subject, msg.Snippet, msg.ConversationTitle, msg.BodyText, msg.BodyHTML, len(msg.Attachments), func(i int) string { return msg.Attachments[i].Filename })
		if verification.Is(content) || mailrecords.WithholdsImported(content, msg.ImportedRecords) {
			msg.Subject, msg.Snippet, msg.ConversationTitle, msg.Body, msg.BodyText, msg.BodyHTML = verification.Masked, verification.Masked, verification.Masked, verification.Masked, verification.Masked, ""
			msg.ImportedRecords = nil
			for i := range msg.Attachments {
				msg.Attachments[i].Filename = verification.Masked
				msg.Attachments[i].URL = ""
			}
		}
	}
	msg.ConversationTitle = sourcescope.ConversationTitle(r.Context(), msg.SourceID, msg.ConversationTitle)
	return true
}

func (s *Server) attachmentWithheld(w http.ResponseWriter, r *http.Request, candidates []query.AttachmentInfo) (withheld, ok bool) {
	if !s.withholdsVerification(r) {
		return false, true
	}
	ids := make([]int64, len(candidates))
	for i, att := range candidates {
		ids[i] = att.MessageID
	}
	parents, ok := s.verificationWithheld(w, r, ids)
	for _, masked := range parents {
		withheld = withheld || masked
	}
	return withheld, ok
}

var nestedEncoding = regexp.MustCompile(`(?im)^content-transfer-encoding[ \t]*:`)

// The caller owns content. Sniffing preserves the original download bytes.
// The withheld result lets callers mask download filenames with the same parent check.
// A nil reader with no error means classification already wrote the response.
func (s *Server) textAttachmentReader(w http.ResponseWriter, r *http.Request, content io.Reader, candidates []query.AttachmentInfo) (io.Reader, bool, *apiHTTPError) {
	if !s.withholdsVerification(r) {
		return content, false, nil
	}
	denied := newAPIHTTPError(403, "verification_masked", "Attachment text requires verification.read")
	text := false
	html := false
	names := make([]string, len(candidates))
	for i, att := range candidates {
		names[i] = att.Filename
		declared := strings.ToLower(att.MimeType)
		if strings.HasPrefix(declared, "message/") || strings.EqualFold(filepath.Ext(att.Filename), ".eml") {
			return nil, false, denied
		}
		text = text || strings.HasPrefix(declared, "text/")
		html = html || strings.HasPrefix(declared, "text/html")
	}
	reader := bufio.NewReaderSize(content, 512)
	prefix, err := reader.Peek(512)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false, newAPIHTTPError(500, "internal_error", "Failed to read attachment")
	}
	sniffed := http.DetectContentType(prefix)
	withheld, ok := s.attachmentWithheld(w, r, candidates)
	if !ok {
		return nil, false, nil
	}
	if !text && !strings.HasPrefix(sniffed, "text/") {
		return reader, withheld, nil
	}
	if withheld {
		return nil, true, denied
	}
	data, err := io.ReadAll(io.LimitReader(reader, verification.MaxFieldBytes))
	if err != nil {
		return nil, false, newAPIHTTPError(500, "internal_error", "Failed to read attachment")
	}
	if withholdsAttachmentText(names, html || strings.HasPrefix(sniffed, "text/html"), data) {
		return nil, false, denied
	}
	return bytes.NewReader(data), false, nil
}

func withholdsAttachmentText(names []string, html bool, data []byte) bool {
	body := string(data)
	c := verification.Content{Filenames: names, Text: body}
	if html {
		c.HTML = body
	}
	return bytes.ContainsRune(data, 0) || !utf8.Valid(data) || nestedEncoding.MatchString(body) || verification.Is(c)
}

// CheckAttachmentVerification applies the rules of attachment downloads to a file
// whose content is at hand. It adds the text of a file that passes to content, so
// that the caller can check it together with the message.
func CheckAttachmentVerification(content *verification.Content, filename, mimeType string, data []byte) (withheld bool) {
	declared, sniffed := strings.ToLower(mimeType), http.DetectContentType(data)
	if strings.HasPrefix(declared, "message/") || strings.EqualFold(filepath.Ext(filename), ".eml") {
		return true
	}
	if !strings.HasPrefix(declared, "text/") && !strings.HasPrefix(sniffed, "text/") {
		return false
	}
	html := strings.HasPrefix(declared, "text/html") || strings.HasPrefix(sniffed, "text/html")
	if withholdsAttachmentText([]string{filename}, html, data) {
		return true
	}
	if html {
		content.HTMLFiles = append(content.HTMLFiles, string(data))
	} else {
		content.Files = append(content.Files, string(data))
	}
	return false
}

func (s *Server) maskSearchResults(w http.ResponseWriter, r *http.Request, rows []query.MessageSummary, hits []query.ConversationHit) bool {
	if !s.maskQuerySummaries(w, r, rows) {
		return false
	}
	if len(hits) == 0 || !sourcescope.Restricted(r.Context()) {
		return true
	}
	type participant struct {
		messageID int64
		label     *string
	}
	var labels []participant
	for _, hit := range hits {
		for i, id := range hit.ParticipantMessageIDs {
			labels = append(labels, participant{id, &hit.Participants[i]})
		}
	}
	return maskForeignContacts(s, w, r, labels, func(p *participant) int64 { return p.messageID }, func(p *participant, foreign store.ForeignContactValues) {
		*p.label = foreign.CleanLabel(*p.label)
	})
}
