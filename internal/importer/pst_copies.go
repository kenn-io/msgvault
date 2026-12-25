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

// addMissingFiles saves the files no row stands for, by name then content, and replaces none.
func addMissingFiles(
	ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, files []mime.Attachment,
) error {
	rows, err := st.MessageMIMEAttachmentsContext(ctx, messageID)
	if err != nil {
		return &attachmentCompletionError{fmt.Errorf("list attachments: %w", err)}
	}
	// unclaimed counts, per content, the rows that no file stands for yet.
	named, partKeys, unclaimed := make(map[[2]string]bool), make(map[string]bool), make(map[string]int)
	for _, r := range rows {
		named[[2]string{r.Filename, r.ContentHash}] = true
		partKeys[r.SourcePartKey] = true
		unclaimed[r.ContentHash]++
	}
	var errs []error
	for _, underSavedName := range []bool{true, false} {
		for i := range files {
			if named[[2]string{files[i].Filename, files[i].ContentHash}] != underSavedName {
				continue
			}
			if unclaimed[files[i].ContentHash] > 0 {
				unclaimed[files[i].ContentHash]--
				continue
			}
			row, err := prepareAttachment(attachmentsDir, &files[i], true)
			if row != nil {
				// Another file saved at this position in the email keeps its row.
				for partKeys[row.SourcePartKey] {
					row.SourcePartKey += ":" + row.ContentHash
				}
				err = st.UpsertAttachmentRecordWithStats(ctx, messageID, *row, true)
			}
			if err != nil {
				errs = append(errs, &attachmentCompletionError{fmt.Errorf("add attachment: %w", err)})
			}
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

// earlierPstCopies returns raw's attachments and the messages other PSTs saved in this
// source with its Message-ID, date, sender, and content, which alone identify it.
func earlierPstCopies(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time,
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
	var ids []int64
	for _, c := range copies {
		if c.SentAt.Valid && c.SentAt.Time.Unix() == sentAt.Unix() && c.From == from {
			ids = append(ids, c.ID)
		}
	}
	originals, err := st.GetMessageRawsContext(ctx, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("read earlier copies: %w", err)
	}
	var matches []int64
	for _, id := range ids {
		rows, err := st.MessageMIMEAttachmentsContext(ctx, id)
		if err != nil {
			return nil, nil, fmt.Errorf("list earlier attachments: %w", err)
		}
		if parseErr == nil && originals[id] != nil && samePstContent(parsed, originals[id], rows) {
			matches = append(matches, id)
		}
	}
	return matches, parsed.Attachments, nil
}

// samePstContent compares a new email with a saved original and the files since added.
func samePstContent(incoming *mime.Message, original []byte, rows []store.AttachmentRef) bool {
	saved, err := mime.ParseWithRecovery(original, "(MIME parse error)")
	for _, r := range rows {
		saved.Attachments = append(saved.Attachments, mime.Attachment{ContentHash: r.ContentHash})
	}
	return err == nil && saved.Subject == incoming.Subject &&
		saved.BodyText == incoming.BodyText && saved.BodyHTML == incoming.BodyHTML &&
		(pstFilesWithin(saved.Attachments, incoming.Attachments) || pstFilesWithin(incoming.Attachments, saved.Attachments))
}

func pstFilesWithin(some, all []mime.Attachment) bool {
	return !slices.ContainsFunc(some, func(a mime.Attachment) bool {
		return !slices.ContainsFunc(all, func(b mime.Attachment) bool { return a.ContentHash == b.ContentHash })
	})
}
