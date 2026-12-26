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

// updateEarlierCopy adds missing files, the folder label, and remote images to the matched email.
func updateEarlierCopy(
	ctx context.Context, st *store.Store, messageID, labelID int64, raw []byte, exported bool,
	attachmentsDir string, log *slog.Logger, images *remoteimage.Fetcher,
) error {
	if labelID != 0 {
		// A cancel checkpoints past this message, so save its folder label
		// even after one.
		if err := st.AddMessageLabels(context.WithoutCancel(ctx), messageID, []int64{labelID}); err != nil {
			return fmt.Errorf("add folder label: %w", err)
		}
	}
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	err := errors.Join(addMissingFiles(context.WithoutCancel(ctx), st, attachmentsDir, messageID, parsed.Attachments, exported), st.RefreshSavedEmailCalendarContext(context.WithoutCancel(ctx), messageID, parsed))
	if images == nil || attachmentsDir == "" {
		return err
	}
	return errors.Join(err, archiveEarlierImages(ctx, st, attachmentsDir, messageID, log, images))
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
			for slices.ContainsFunc(saved, func(r store.AttachmentRef) bool { return partKeyTaken(r, row) }) {
				row.SourcePartKey += ":" + row.ContentHash
			}
			row.KeepUnkeyed = true
			err = st.UpsertAttachmentRecordWithStats(ctx, messageID, *row, exported)
		}
		if err != nil {
			errs = errors.Join(errs, &attachmentCompletionError{fmt.Errorf("add attachment %q: %w", f.Filename, err)}, st.RecomputeMessageAttachmentStatsContext(ctx, messageID))
		}
	}
	return errs
}

// partKeyTaken also reserves an unkeyed row's bytes, or role repair would give
// that row the new row's key and merge the two.
func partKeyTaken(saved store.AttachmentRef, row *store.AttachmentWrite) bool {
	return saved.SourcePartKey == row.SourcePartKey ||
		saved.SourcePartKey == "" && saved.ContentHash == row.ContentHash && !strings.HasSuffix(row.SourcePartKey, ":"+row.ContentHash)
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

// earlierPstCopy returns every copy of raw other PSTs saved: those with its exact files or else those with more or fewer.
func earlierPstCopy(
	ctx context.Context, st *store.Store, sourceID int64, archivePrefix string,
	raw []byte, fallbackDate time.Time,
) ([]int64, error) {
	rfcID, _, _ := mime.ParseThreadingHeaders(raw)
	copies, err := st.PstCopiesByMessageIDContext(ctx, sourceID, rfcID, archivePrefix)
	if err != nil || len(copies) == 0 {
		return nil, err
	}
	// Read the ID, date, and sender the way ingestion saves them.
	parsed, _ := mime.ParseWithRecovery(raw, "(MIME parse error)")
	parsed.OmitNULIdentities()
	sanitizeMessageAddresses(parsed)
	sentAt, _ := mime.ResolveMessageDate(parsed.Date, parsed.ReceivedDates, fallbackDate, time.Now().UTC())
	if sentAt.IsZero() || mime.NormalizeMessageID(parsed.MessageID) != rfcID {
		return nil, nil
	}
	from := parsed.GetFirstFrom().Email
	ids, exact, files, mixed := []int64{}, []int64{}, [][]mime.Attachment{}, false
	copies = slices.DeleteFunc(copies, func(c store.PstCopy) bool { return c.SentAt.Time.Unix() != sentAt.Unix() || c.From != from })
	for _, c := range copies {
		originals, err := st.GetMessageRawsContext(ctx, []int64{c.ID})
		rows, rowsErr := st.MessageMIMEAttachmentsContext(ctx, c.ID)
		if err := errors.Join(err, rowsErr); err != nil {
			return nil, fmt.Errorf("read earlier copy: %w", err)
		}
		saved, err := mime.ParseWithRecovery(originals[c.ID], "(MIME parse error)")
		n, headers := len(saved.TextParts), strings.ToLower(strings.SplitN("\n"+string(originals[c.ID]), "\r\n\r\n", 2)[0]) // older versions could leave out the subject
		for n > 1 && saved.TextParts[n-1].IsInline {                                                                        // older versions left inline text files unnamed, after the body
			n--
		}
		have := pstFilesHeld(slices.Concat(saved.Attachments, saved.TextParts[n:]), rows)
		hasAll, hasOnly := pstFilesWithin(parsed.Attachments, have), pstFilesWithin(have, parsed.Attachments)
		if (saved.Subject == parsed.Subject || !strings.Contains(headers, "\nsubject:")) && err == nil && originals[c.ID] != nil && slices.EqualFunc(saved.TextParts[:n], parsed.TextParts, func(a, b mime.Attachment) bool { return a.ContentType+a.ContentHash == b.ContentType+b.ContentHash }) && (hasAll || hasOnly) {
			if hasAll && hasOnly {
				exact = append(exact, c.ID)
			}
			mixed = mixed || slices.ContainsFunc(files, func(f []mime.Attachment) bool { return !pstFilesWithin(f, have) && !pstFilesWithin(have, f) })
			ids, files = append(ids, c.ID), append(files, have)
		}
	}
	if mixed || len(exact) > 0 { // mixed copies each hold a file the other lacks, so they're different emails
		return exact, nil
	}
	return ids, nil
}

// pstFilesHeld adds to the original's files each row it has no copy left for.
func pstFilesHeld(original []mime.Attachment, rows []store.AttachmentRef) []mime.Attachment {
	left, held := pstFileCounts(original), original
	for _, r := range rows {
		if left[r.ContentHash]--; left[r.ContentHash] < 0 {
			held = append(held, mime.Attachment{ContentHash: r.ContentHash})
		}
	}
	return held
}

func pstFilesWithin(some, all []mime.Attachment) bool {
	left := pstFileCounts(all)
	return !slices.ContainsFunc(some, func(a mime.Attachment) bool {
		left[a.ContentHash]--
		return left[a.ContentHash] < 0
	})
}

func pstFileCounts(files []mime.Attachment) map[string]int {
	counts := map[string]int{}
	for _, f := range files {
		counts[f.ContentHash]++
	}
	return counts
}
