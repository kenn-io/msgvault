package importer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jhillyerd/enmime/v2"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// updateEarlierCopy gives the first earlier copy this folder label and, with
// image archiving on, its remote images, and every copy the files it lacks.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, messageIDs []int64, labelID int64, files []mime.Attachment,
	attachmentsDir string, log *slog.Logger, images *remoteimage.Fetcher,
) error {
	if labelID != 0 {
		// A cancel checkpoints past this message, so save its folder label
		// even after one.
		if err := st.AddMessageLabels(context.WithoutCancel(ctx), messageIDs[0], []int64{labelID}); err != nil {
			return fmt.Errorf("add folder label: %w", err)
		}
	}
	if attachmentsDir == "" {
		return nil
	}
	var errs []error
	for _, id := range messageIDs {
		errs = append(errs, addMissingFiles(context.WithoutCancel(ctx), st, attachmentsDir, id, files))
	}
	if images != nil {
		errs = append(errs, archiveEarlierImages(ctx, st, attachmentsDir, messageIDs[0], log, images))
	}
	return errors.Join(errs...)
}

// addMissingFiles saves the files no row holds, in place when they cover every
// row, so importing an earlier PST again doesn't add a second row.
func addMissingFiles(ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, files []mime.Attachment) error {
	rows, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return &attachmentCompletionError{fmt.Errorf("list attachments: %w", err)}
	}
	held, saved := make(map[string]bool), make(map[[3]string]bool)
	for _, r := range rows {
		held[r.SourcePartKey], saved[[3]string{r.ContentHash}], saved[[3]string{r.ContentHash, r.SourcePartKey, r.Filename}] = true, true, true
	}
	inPlace := !slices.ContainsFunc(rows, func(r store.AttachmentRef) bool {
		return !slices.ContainsFunc(files, func(f mime.Attachment) bool { return f.PartKey == r.SourcePartKey }) ||
			!slices.ContainsFunc(files, func(f mime.Attachment) bool { return f.ContentHash == r.ContentHash })
	})
	for _, f := range slices.Backward(files) { // a moved file before its old row
		if saved[[3]string{f.ContentHash, f.PartKey, f.Filename}] || !inPlace && saved[[3]string{f.ContentHash}] {
			continue
		}
		row, err := prepareAttachment(attachmentsDir, &f, true)
		if row != nil {
			for !inPlace && held[row.SourcePartKey] { // another file keeps its row
				row.SourcePartKey += ":" + row.ContentHash
			}
			err = st.UpsertAttachmentRecordWithStats(ctx, messageID, *row, true)
		}
		if err != nil {
			return &attachmentCompletionError{fmt.Errorf("add attachment: %w", err)}
		}
	}
	return nil
}

// archiveEarlierImages archives the remote images the saved message's own HTML
// names.
func archiveEarlierImages(
	ctx context.Context, st *store.Store, attachmentsDir string, messageID int64,
	log *slog.Logger, images *remoteimage.Fetcher,
) error {
	saved, err := st.GetMessageContext(ctx, messageID)
	if err != nil {
		return fmt.Errorf("read earlier copy: %w", err)
	}
	err = archiveSavedImages(ctx, st, attachmentsDir, messageID, saved.BodyHTML, log, images)
	return errors.Join(err, ctx.Err())
}

// earlierPstCopies returns raw's files and the other PSTs' messages in this source
// with its Message-ID, date, sender, and content. partial files don't count.
func earlierPstCopies(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time, partial bool,
) ([]int64, []mime.Attachment, error) {
	rfcID, _, _ := mime.ParseThreadingHeaders(raw)
	copies, err := st.PstCopiesByMessageIDContext(ctx, sourceID, rfcID, archivePrefix)
	if err != nil || len(copies) == 0 {
		return nil, nil, err
	}
	// Read the ID, date, and sender the way ingestion saves them.
	parsed, parseErr := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	sentAt, _ := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, time.Now().UTC())
	if sentAt.IsZero() || mime.NormalizeMessageID(parsed.MessageID) != rfcID {
		return nil, nil, nil
	}
	var from string
	if len(parsed.From) > 0 {
		from = parsed.From[0].Email
	}
	var matches []int64
	for _, c := range copies {
		if parseErr != nil || !c.SentAt.Valid || c.SentAt.Time.Unix() != sentAt.Unix() || c.From != from {
			continue
		}
		originals, err := st.GetMessageRawsContext(ctx, []int64{c.ID})
		rows, rowsErr := st.MessageMIMEAttachmentsContext(ctx, c.ID)
		if err := errors.Join(err, rowsErr); err != nil {
			return nil, nil, fmt.Errorf("read earlier copy: %w", err)
		}
		saved, err := mime.ParseWithRecovery(originals[c.ID], "(MIME parse error)")
		for _, r := range rows {
			saved.Attachments = append(saved.Attachments, mime.Attachment{ContentHash: r.ContentHash})
		}
		if err == nil && originals[c.ID] != nil && saved.Subject == parsed.Subject && pstBody(originals[c.ID]) == pstBody(raw) &&
			(partial || pstFilesWithin(saved.Attachments, parsed.Attachments) || pstFilesWithin(parsed.Attachments, saved.Attachments)) {
			matches = append(matches, c.ID)
		}
	}
	return matches, parsed.Attachments, nil
}

// pstBody returns raw's body part, which precedes its files. Parsing all of raw
// adds inline text and HTML files to the body, and some exports can't read them.
func pstBody(raw []byte) string {
	part, err := enmime.ReadParts(bytes.NewReader(raw))
	if err != nil {
		return string(raw)
	}
	if part.ContentType == "multipart/mixed" && part.FirstChild != nil {
		part, part.FirstChild.NextSibling = part.FirstChild, nil
	}
	var body strings.Builder
	for _, p := range part.DepthMatchAll(func(p *enmime.Part) bool { return p.FirstChild == nil }) {
		fmt.Fprintf(&body, "%s\x00%s\x00", p.ContentType, p.Content)
	}
	return body.String()
}

func pstFilesWithin(some, all []mime.Attachment) bool {
	return !slices.ContainsFunc(some, func(a mime.Attachment) bool {
		return !slices.ContainsFunc(all, func(b mime.Attachment) bool { return a.ContentHash == b.ContentHash })
	})
}
