package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// updateEarlierCopy gives every earlier copy the files it lacks, and the first one this folder label and its remote images.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, messageIDs []int64, labelID int64, raw []byte, exported bool,
	attachmentsDir string, log *slog.Logger, images *remoteimage.Fetcher,
) error {
	if labelID != 0 {
		// A cancel checkpoints past this message, so save its folder label
		// even after one.
		if err := st.AddMessageLabels(context.WithoutCancel(ctx), messageIDs[0], []int64{labelID}); err != nil {
			return fmt.Errorf("add folder label: %w", err)
		}
	}
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	var errs []error
	for _, id := range messageIDs {
		errs = append(errs, addMissingFiles(context.WithoutCancel(ctx), st, attachmentsDir, id, parsed.Attachments, exported))
	}
	if images == nil || attachmentsDir == "" {
		return errors.Join(errs...)
	}
	return errors.Join(append(errs, archiveEarlierImages(ctx, st, attachmentsDir, messageIDs[0], log, images))...)
}

// addMissingFiles saves the files no row holds, and never rewrites a saved row.
func addMissingFiles(ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, files []mime.Attachment, exported bool) (errs error) {
	rows, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return &attachmentCompletionError{fmt.Errorf("list attachments: %w", err)}
	}
	saved, files := slices.Clone(rows), slices.Clone(files)
	for _, sameName := range []bool{true, false} {
		files = slices.DeleteFunc(files, func(f mime.Attachment) bool {
			i := slices.IndexFunc(rows, func(r store.AttachmentRef) bool {
				return r.ContentHash == f.ContentHash && (!sameName || r.Filename == f.Filename)
			})
			rows = slices.Delete(rows, max(i, 0), i+1) // each row stands for one file
			return i >= 0
		})
	}
	for _, f := range files {
		row, err := prepareAttachment(attachmentsDir, &f, true)
		if row != nil {
			for slices.ContainsFunc(saved, func(r store.AttachmentRef) bool { return r.SourcePartKey == row.SourcePartKey }) {
				row.SourcePartKey += ":" + row.ContentHash
			}
			row.KeepUnkeyed = true
			err = st.UpsertAttachmentRecordWithStats(ctx, messageID, *row, exported)
		}
		if err != nil {
			errs = errors.Join(errs, &attachmentCompletionError{fmt.Errorf("add attachment %q: %w", f.Filename, err)})
		}
	}
	return errs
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

// earlierPstCopies returns other PSTs' copies of raw: those with its exact files or, with none, those with more or fewer.
func earlierPstCopies(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time,
) ([]int64, error) {
	rfcID, _, _ := mime.ParseThreadingHeaders(raw)
	copies, err := st.PstCopiesByMessageIDContext(ctx, sourceID, rfcID, archivePrefix)
	if err != nil || len(copies) == 0 {
		return nil, err
	}
	// Read the ID, date, and sender the way ingestion saves them.
	parsed, parseErr := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	sentAt, _ := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, time.Now().UTC())
	if sentAt.IsZero() || mime.NormalizeMessageID(parsed.MessageID) != rfcID {
		return nil, nil
	}
	var from string
	if len(parsed.From) > 0 {
		from = parsed.From[0].Email
	}
	var ids, exact []int64
	var files [][]mime.Attachment
	mixed := false // two copies hold files the other lacks, so they're different emails
	for _, c := range copies {
		if parseErr != nil || !c.SentAt.Valid || c.SentAt.Time.Unix() != sentAt.Unix() || c.From != from {
			continue
		}
		originals, err := st.GetMessageRawsContext(ctx, []int64{c.ID})
		rows, rowsErr := st.MessageMIMEAttachmentsContext(ctx, c.ID)
		if err := errors.Join(err, rowsErr); err != nil {
			return nil, fmt.Errorf("read earlier copy: %w", err)
		}
		saved, err := mime.ParseWithRecovery(originals[c.ID], "(MIME parse error)")
		for _, r := range rows {
			saved.Attachments = append(saved.Attachments, mime.Attachment{ContentHash: r.ContentHash})
		}
		headers, _, _ := strings.Cut("\n"+string(originals[c.ID]), "\r\n\r\n")
		sameSubject := saved.Subject == parsed.Subject || !strings.Contains(strings.ToLower(headers), "\nsubject:") // older versions could leave it out
		if err == nil && originals[c.ID] != nil && sameSubject && saved.BodyText == parsed.BodyText && saved.BodyHTML == parsed.BodyHTML && pstFilesNest(saved.Attachments, parsed.Attachments) {
			mixed = mixed || slices.ContainsFunc(files, func(f []mime.Attachment) bool { return !pstFilesNest(f, saved.Attachments) })
			ids, files = append(ids, c.ID), append(files, saved.Attachments)
			if pstFilesWithin(saved.Attachments, parsed.Attachments) && pstFilesWithin(parsed.Attachments, saved.Attachments) {
				exact = append(exact, c.ID)
			}
		}
	}
	if mixed || len(exact) > 0 {
		return exact, nil
	}
	return ids, nil
}

func pstFilesNest(a, b []mime.Attachment) bool { return pstFilesWithin(a, b) || pstFilesWithin(b, a) }

func pstFilesWithin(some, all []mime.Attachment) bool {
	return !slices.ContainsFunc(some, func(a mime.Attachment) bool {
		return !slices.ContainsFunc(all, func(b mime.Attachment) bool { return a.ContentHash == b.ContentHash })
	})
}
