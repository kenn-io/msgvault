package importer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// updateEarlierCopy gives the first earlier copy this folder label and, with
// image archiving on, its remote images, and every copy the files it lacks.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, messageIDs []int64, labelID int64, raw []byte,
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
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	var errs []error
	for _, id := range messageIDs {
		// A cancel checkpoints past this message, so finish its files.
		errs = append(errs, addMissingFiles(context.WithoutCancel(ctx), st, attachmentsDir, id, parsed.Attachments))
	}
	if images != nil {
		errs = append(errs, archiveEarlierImages(ctx, st, attachmentsDir, messageIDs[0], log, images))
	}
	return errors.Join(errs...)
}

// addMissingFiles saves the files with no row by name and content, never
// replacing a row: a later export may have moved or changed files.
func addMissingFiles(
	ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, files []mime.Attachment,
) error {
	rows, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return &attachmentCompletionError{fmt.Errorf("list attachments: %w", err)}
	}
	saved, partKeys := make(map[[2]string]bool), make(map[string]bool)
	for _, r := range rows {
		saved[[2]string{r.Filename, r.ContentHash}] = true
		partKeys[r.SourcePartKey] = true
	}
	var errs []error
	for i := range files {
		if saved[[2]string{files[i].Filename, files[i].ContentHash}] {
			continue
		}
		row, err := prepareAttachment(attachmentsDir, &files[i], true)
		if row != nil {
			// Another file saved at this position in the email keeps its row.
			for partKeys[row.SourcePartKey] {
				row.SourcePartKey += ":" + row.ContentHash
			}
			err = st.AddAttachmentRecordWithStats(ctx, messageID, *row, true)
		}
		if err != nil {
			errs = append(errs, &attachmentCompletionError{fmt.Errorf("add attachment: %w", err)})
		}
	}
	return errors.Join(errs...)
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

// earlierPstCopies returns the messages other PST archives saved in this source
// with raw's Message-ID, date, From address, and content. A newer export has new
// source message IDs, so only these show it's the same mail.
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
	var ids []int64
	for _, c := range copies {
		if c.SentAt.Valid && c.SentAt.Time.Unix() == sentAt.Unix() && c.From == from {
			ids = append(ids, c.ID)
		}
	}
	originals, err := st.GetMessageRawsContext(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("read earlier copies: %w", err)
	}
	return slices.DeleteFunc(ids, func(id int64) bool {
		return parseErr != nil || originals[id] == nil || !samePstContent(parsed, originals[id])
	}), nil
}

// samePstContent compares a new email with a saved original, which has all its files.
func samePstContent(incoming *mime.Message, original []byte) bool {
	saved, err := mime.ParseWithRecovery(original, "(MIME parse error)")
	return err == nil && saved.Subject == incoming.Subject &&
		saved.BodyText == incoming.BodyText && saved.BodyHTML == incoming.BodyHTML &&
		(pstFilesWithin(saved.Attachments, incoming.Attachments) || pstFilesWithin(incoming.Attachments, saved.Attachments))
}

// pstFilesWithin reports whether all has the content of every file in some.
func pstFilesWithin(some, all []mime.Attachment) bool {
	return !slices.ContainsFunc(some, func(a mime.Attachment) bool {
		return !slices.ContainsFunc(all, func(b mime.Attachment) bool { return a.ContentHash == b.ContentHash })
	})
}
