package packcatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const packVerificationCursorKey = "attachment_pack_verification_cursor"

type packVerificationKey struct{}

// PackVerificationPass limits physical verification during one automatic Pack
// call. All resolver, reference, and unpack inventories remain authoritative.
// Kit's two ListIndexed calls (repair and loose sweeping) use the same candidate
// hashes; omitted entries are deferred, never treated as absent from the
// catalog. Rows are read when Kit lists them, while it holds the maintenance
// lease, so a repack that finished earlier cannot leave a stale pack location
// for repair to delete.
type PackVerificationPass struct {
	// LookupBatchSize limits candidate hashes per index query, independently
	// of the verification window. Nonpositive values use 256.
	LookupBatchSize      int
	skipLooseEnumeration bool
	start                string
	maxEntries           int
	maxBytes             int64
	// selected is set by the first ListIndexed call, which fixes hashes.
	selected bool
	hashes   []string
	more     bool
}

// SkipLooseEnumeration empties Pack's candidate list for a pass that only advances
// verification and has no new loose blob to find. Reference inventory, orphan
// reconciliation, and loose sweeping are untouched.
func (p *PackVerificationPass) SkipLooseEnumeration() {
	p.skipLooseEnumeration = true
}

// packVerificationFromContext returns the verification pass started by BeginPackVerification.
func packVerificationFromContext(ctx context.Context) (*PackVerificationPass, bool) {
	pass, ok := ctx.Value(packVerificationKey{}).(*PackVerificationPass)
	return pass, ok
}

// PackVerificationSkipsLooseEnumeration reports whether this pass skipped
// discovery of loose blobs that need packing.
func PackVerificationSkipsLooseEnumeration(ctx context.Context) bool {
	pass, ok := packVerificationFromContext(ctx)
	return ok && pass.skipLooseEnumeration
}

// BeginPackVerification starts a bounded verification window after the
// durable cursor. It is only for Pack, never Unpack, which must enumerate
// every indexed blob.
func (c *Catalog) BeginPackVerification(
	ctx context.Context, maxEntries int, maxBytes int64,
) (context.Context, *PackVerificationPass, error) {
	if maxEntries <= 0 || maxBytes <= 0 {
		return ctx, nil, errors.New("pack verification limits must be positive")
	}
	var start string
	err := c.db.QueryRowContext(ctx, c.db.Rebind(`SELECT value FROM archive_metadata WHERE key = ?`),
		packVerificationCursorKey).Scan(&start)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ctx, nil, fmt.Errorf("read pack verification cursor: %w", err)
	}
	pass := &PackVerificationPass{start: start, maxEntries: maxEntries, maxBytes: maxBytes}
	return context.WithValue(ctx, packVerificationKey{}, pass), pass, nil
}

// listPackVerificationWindow fixes candidate hashes on the first listing and
// rereads their current mappings on the second, under the maintenance lease.
func (c *Catalog) listPackVerificationWindow(ctx context.Context, pass *PackVerificationPass, root string) ([]PackIndexEntry, error) {
	if pass.selected {
		if len(pass.hashes) == 0 {
			return nil, nil
		}
		return c.listPackVerificationCandidates(ctx, pass.hashes)
	}
	hashes, err := c.packVerificationCandidates(ctx, root, pass.start, pass.maxEntries+1)
	if err != nil {
		return nil, err
	}
	var entries []PackIndexEntry
	var bytes int64
	batchSize := pass.LookupBatchSize
	if batchSize <= 0 {
		batchSize = 256
	}
	for start := 0; start < len(hashes) && !pass.more; start += batchSize {
		batch, err := c.listPackVerificationCandidates(ctx, hashes[start:min(start+batchSize, len(hashes))])
		if err != nil {
			return nil, err
		}
		for _, entry := range batch {
			if len(entries) >= pass.maxEntries || (len(entries) > 0 && entry.RawLen > pass.maxBytes-bytes) {
				pass.more = true
				break
			}
			entries = append(entries, entry)
			pass.hashes = append(pass.hashes, entry.BlobHash)
			bytes += entry.RawLen
		}
	}
	pass.selected = true
	return entries, nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// listPackVerificationCandidates returns the current mappings for hashes,
// omitting hashes that have none.
func (c *Catalog) listPackVerificationCandidates(ctx context.Context, hashes []string) ([]PackIndexEntry, error) {
	args := make([]any, len(hashes))
	for i, hash := range hashes {
		args[i] = hash
	}
	query := `SELECT blob_hash, pack_id, pack_offset, stored_len, raw_len, flags, crc32c
		FROM attachment_pack_index WHERE blob_hash IN (` + placeholders(len(hashes)) + `) ORDER BY blob_hash`
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list pack verification candidates: %w", err)
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	return scanPackIndexEntries(rows, "pack verification candidates", "")
}

// packVerificationCandidates finds hashes after the cursor with canonical
// loose sources or mappings whose physical pack is missing, including
// mappings without a pack record. Each batch of missing packs contributes at
// most limit hashes: a window that reaches the last of them already holds
// limit indexed candidates, so it never needs a later one.
func (c *Catalog) packVerificationCandidates(ctx context.Context, root, after string, limit int) ([]string, error) {
	layout, err := packstore.NewLayout(root, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
	if err != nil {
		return nil, fmt.Errorf("open attachment layout: %w", err)
	}
	backend, err := packstore.NewFilesystemBackend(layout, packstore.FilesystemBackendOptions{})
	if err != nil {
		return nil, fmt.Errorf("open attachment backend: %w", err)
	}
	defer backend.Close() //nolint:errcheck // inventory opens no pack readers
	inventory, err := backend.Inventory(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("inventory attachment files: %w", err)
	}
	candidates := make(map[string]struct{})
	present := make(map[string]struct{})
	for _, object := range inventory.Objects {
		if object.Ref.LooseHash == "" {
			present[object.Ref.PackID] = struct{}{}
		} else if hash := object.Ref.LooseHash.String(); hash > after {
			candidates[hash] = struct{}{}
		}
	}
	missing, err := c.listMissingIndexedPacks(ctx, present)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(missing); start += 256 {
		batch := missing[start:min(start+256, len(missing))]
		args := make([]any, 0, len(batch)+2)
		args = append(args, after)
		for _, id := range batch {
			args = append(args, id)
		}
		args = append(args, limit)
		rows, err := c.db.QueryContext(ctx, `SELECT blob_hash FROM attachment_pack_index
			WHERE blob_hash > ? AND pack_id IN (`+placeholders(len(batch))+`)
			ORDER BY blob_hash LIMIT ?`, args...)
		if err != nil {
			return nil, fmt.Errorf("list missing pack mappings: %w", err)
		}
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				return nil, errors.Join(fmt.Errorf("scan missing pack mapping: %w", err), rows.Close())
			}
			candidates[hash] = struct{}{}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			return nil, fmt.Errorf("list missing pack mappings: %w", err)
		}
	}
	return slices.Sorted(maps.Keys(candidates)), nil
}

// listMissingIndexedPacks returns indexed pack IDs absent from present.
func (c *Catalog) listMissingIndexedPacks(ctx context.Context, present map[string]struct{}) ([]string, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT DISTINCT pack_id FROM attachment_pack_index`)
	if err != nil {
		return nil, fmt.Errorf("list indexed packs: %w", err)
	}
	var missing []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errors.Join(fmt.Errorf("scan indexed pack: %w", err), rows.Close())
		}
		if _, ok := present[id]; !ok {
			missing = append(missing, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("list indexed packs: %w", err)
	}
	return missing, nil
}

// FinishPackVerification advances only after Pack successfully verified its
// entire window. A cancelled pass replays the window. Completing a cycle
// resets the cursor so the next maintenance request starts a fresh check.
func (c *Catalog) FinishPackVerification(ctx context.Context, pass *PackVerificationPass) (bool, error) {
	if !pass.selected {
		return false, nil
	}
	after := ""
	if pass.more {
		after = pass.hashes[len(pass.hashes)-1]
	}
	err := c.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		return dbcore.SetArchiveMetadataValue(ctx, tx, packVerificationCursorKey, after)
	})
	if err != nil {
		return false, fmt.Errorf("checkpoint pack verification: %w", err)
	}
	return pass.more, nil
}

// IndexEntry validates and converts a stored mapping for the pack engine.
func (entry PackIndexEntry) IndexEntry() (packstore.IndexEntry, error) {
	hash, err := packstore.ParseHash(entry.BlobHash)
	if err != nil {
		return packstore.IndexEntry{}, fmt.Errorf("parse pack index hash %q: %w", entry.BlobHash, err)
	}
	result := packstore.IndexEntry{Hash: hash, PackID: entry.PackID, Offset: entry.Offset,
		StoredLen: entry.StoredLen, RawLen: entry.RawLen, Flags: entry.Flags, CRC32C: entry.CRC32C}
	if err := result.Validate(); err != nil {
		return packstore.IndexEntry{}, fmt.Errorf("validate converted pack index entry %s: %w", entry.BlobHash, err)
	}
	return result, nil
}
