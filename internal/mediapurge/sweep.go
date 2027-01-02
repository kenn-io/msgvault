package mediapurge

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

type attachmentFileCandidate struct {
	path string
	hash string
}

type attachmentSweepCounts struct {
	removed, missing, preserved int
}

func sweepAttachmentCandidates(ctx context.Context, st *store.Store, attachmentsDir string, candidates []attachmentFileCandidate, removeFile func(string) error) (counts attachmentSweepCounts, err error) {
	cleanDir, err := filepath.Abs(attachmentsDir)
	if err != nil {
		return counts, fmt.Errorf("resolve attachments directory: %w", err)
	}
	var cleanupErrors []error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return counts, errors.Join(append(cleanupErrors, err)...)
		}
		absPath := filepath.Join(cleanDir, candidate.path)
		rel, err := filepath.Rel(cleanDir, absPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("attachment path %q escapes attachments directory", candidate.path))
			continue
		}
		referenced, err := st.AttachmentBlobReferenced(ctx, candidate.hash, candidate.path)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("check attachment %s: %w", candidate.path, err))
			continue
		}
		if referenced {
			counts.preserved++
			continue
		}
		switch err := removeFile(absPath); {
		case err == nil:
			counts.removed++
		case errors.Is(err, os.ErrNotExist):
			counts.missing++
		default:
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove unreferenced attachment %s: %w", candidate.path, err))
		}
	}
	return counts, errors.Join(cleanupErrors...)
}

// SweepLoose removes only canonical loose blobs with no remaining archive reference.
func SweepLoose(
	ctx context.Context, st *store.Store, attachmentsDir string, removeFile func(string) error,
) (int, error) {
	topEntries, err := os.ReadDir(attachmentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("scan loose attachments: %w", err)
	}
	removed := 0
	var cleanupErrors []error
	for _, topEntry := range topEntries {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(cleanupErrors, err)...)
		}
		prefix := topEntry.Name()
		if !topEntry.IsDir() || !isLowerHex(prefix, 2) {
			continue
		}
		dirPath := filepath.Join(attachmentsDir, prefix)
		blobEntries, err := os.ReadDir(dirPath)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("scan attachment directory %s: %w", prefix, err))
			continue
		}
		var candidates []attachmentFileCandidate
		for _, blobEntry := range blobEntries {
			hash := blobEntry.Name()
			storagePath := prefix + "/" + hash
			if !blobEntry.Type().IsRegular() || !isCanonicalAttachmentPath(storagePath, hash) {
				continue
			}
			candidates = append(candidates, attachmentFileCandidate{path: storagePath, hash: hash})
		}
		counts, err := sweepAttachmentCandidates(ctx, st, attachmentsDir, candidates, removeFile)
		removed += counts.removed
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return removed, errors.Join(cleanupErrors...)
		}
	}
	return removed, errors.Join(cleanupErrors...)
}

func isCanonicalAttachmentPath(storagePath, hash string) bool {
	if !isLowerHex(hash, 64) || storagePath != hash[:2]+"/"+hash {
		return false
	}
	decoded, err := hex.DecodeString(hash)
	return err == nil && len(decoded) == 32
}

func isLowerHex(value string, length int) bool {
	if len(value) != length || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

// AfterAccountRemoval holds the write lock so a sync cannot reference a candidate during removal.
func AfterAccountRemoval(
	ctx context.Context,
	s *store.Store,
	paths []string,
	attachmentsDir string,
) (deleted, preserved int, warning string) {
	if len(paths) == 0 {
		return 0, 0, ""
	}

	lockErr := s.WithExclusiveLock(ctx, func() error {
		// Catch a sync started after source deletion released its lock.
		running, err := s.HasAnyActiveSync(ctx)
		if err != nil {
			warning = fmt.Sprintf(
				"Warning: could not check for active syncs: %v; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				err, attachmentsDir,
			)
			return nil
		}
		if running {
			warning = fmt.Sprintf(
				"Warning: a sync is in progress; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				attachmentsDir,
			)
			return nil
		}

		candidates := make([]attachmentFileCandidate, 0, len(paths))
		for _, path := range paths {
			candidates = append(candidates, attachmentFileCandidate{path: path})
		}
		counts, cleanupErr := sweepAttachmentCandidates(context.WithoutCancel(ctx), s, attachmentsDir, candidates, os.Remove)
		deleted, preserved = counts.removed+counts.missing, counts.preserved
		if cleanupErr != nil {
			warning = fmt.Sprintf("Warning: could not remove %d attachment file(s) from disk: %v\n",
				len(paths)-deleted-preserved, cleanupErr)
		}
		return nil
	})
	if lockErr != nil {
		warning += fmt.Sprintf(
			"Warning: could not acquire exclusive lock; "+
				"skipping file deletion: %v\n"+
				"Orphaned files may remain in %s\n",
			lockErr, attachmentsDir,
		)
	}
	return deleted, preserved, warning
}
