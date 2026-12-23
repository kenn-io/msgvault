// Package packcatalog adapts the live archive to Kit’s packed attachment store.
package packcatalog

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/store"
)

// Catalog adapts msgvault's attachment schema to Kit's physical packed-CAS
// engine. It contains conversions only; SQL and transaction authority remain
// on Store.
type Catalog struct {
	store          *store.Store
	attachmentsDir string
}

// New constructs a Kit catalog adapter over st.
func New(st *store.Store) *Catalog { return &Catalog{store: st} }

// NewMaintenance constructs a catalog that can resolve missing
// logical sizes from msgvault's canonical loose attachment tree.
func NewMaintenance(st *store.Store, attachmentsDir string) *Catalog {
	return &Catalog{store: st, attachmentsDir: attachmentsDir}
}

var _ packstore.Catalog = (*Catalog)(nil)

func (c *Catalog) Resolve(ctx context.Context, hash packstore.Hash) (packstore.Location, error) {
	if err := ctx.Err(); err != nil {
		return packstore.Location{}, err
	}
	location, err := c.store.ResolveAttachmentBlobContext(ctx, hash.String())
	if err != nil {
		return packstore.Location{}, err
	}
	result := packstore.Location{Member: location.Referenced}
	if location.Pack != nil {
		entry, err := location.Pack.IndexEntry()
		if err != nil {
			return packstore.Location{}, err
		}
		result.Pack = &entry
	}
	return result, nil
}

func (c *Catalog) ListReferences(ctx context.Context) (packstore.ReferenceInventory, error) {
	if err := ctx.Err(); err != nil {
		return packstore.ReferenceInventory{}, err
	}
	raw, err := c.store.ListReferencedBlobHashesContext(ctx)
	if err != nil {
		return packstore.ReferenceInventory{}, err
	}
	byHash := make(map[packstore.Hash][]string)
	complete := true
	for original := range raw {
		if err := ctx.Err(); err != nil {
			return packstore.ReferenceInventory{}, err
		}
		hash, err := packstore.ParseHash(strings.ToLower(original))
		if err != nil {
			complete = false
			slog.Error("malformed referenced attachment hash; suppressing loose orphan deletion",
				"original_hash", original, "error", err)
			continue
		}
		byHash[hash] = append(byHash[hash], original)
	}
	result := make([]packstore.Reference, 0, len(byHash))
	for hash, aliases := range byHash {
		sort.Strings(aliases)
		result = append(result, packstore.Reference{Hash: hash, OriginalHashes: aliases})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Hash < result[j].Hash })
	return packstore.ReferenceInventory{References: result, Complete: complete}, nil
}

func (c *Catalog) ListUnpacked(ctx context.Context) ([]packstore.Candidate, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if store.PackVerificationSkipsLooseEnumeration(ctx) {
		return nil, nil
	}
	raw, err := c.store.ListUnpackedBlobsContext(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]packstore.Candidate, 0, len(raw))
	for _, blob := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hash, err := packstore.ParseHash(strings.ToLower(blob.Hash))
		if err != nil {
			slog.Error("malformed unpacked attachment hash; preserving recorded candidates",
				"original_hash", blob.Hash, "error", err)
			continue
		}
		size := blob.Size
		if size < 0 && c.attachmentsDir != "" {
			paths := append([]string(nil), blob.Paths...)
			paths = append(paths, filepath.Join(hash.String()[:2], hash.String()))
			for _, candidatePath := range paths {
				path := filepath.FromSlash(candidatePath)
				if !filepath.IsAbs(path) {
					path = filepath.Join(c.attachmentsDir, path)
				}
				if info, statErr := os.Lstat(filepath.Clean(path)); statErr == nil && info.Mode().IsRegular() {
					size = info.Size()
					break
				}
			}
		}
		result = append(result, packstore.Candidate{Hash: hash,
			OriginalHashes: blob.OriginalHashes, Paths: blob.Paths, Size: size})
	}
	return result, nil
}

func (c *Catalog) ListIndexed(ctx context.Context) ([]packstore.IndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if pass, ok := store.PackVerificationFromContext(ctx); ok {
		entries, err := c.store.ListPackVerificationWindow(ctx, pass, c.attachmentsDir)
		if err != nil {
			return nil, err
		}
		return fromStorePackEntries(entries)
	}
	raw, err := c.store.ListIndexedBlobEntriesContext(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]packstore.IndexEntry, 0, len(raw))
	for _, entry := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		converted, err := entry.IndexEntry()
		if err != nil {
			return nil, err
		}
		result = append(result, converted)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Hash < result[j].Hash })
	return result, nil
}

func (c *Catalog) ListPackRecords(ctx context.Context) ([]packstore.PackRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.store.ListPackRecordsContext(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]packstore.PackRecord, len(raw))
	for i, record := range raw {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result[i] = fromStorePackRecord(record)
	}
	return result, nil
}

func (c *Catalog) ListPackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.store.ListAttachmentPackEntriesContext(ctx, packID)
	if err != nil {
		return nil, err
	}
	return fromStorePackEntries(raw)
}

func (c *Catalog) HasPackRecord(ctx context.Context, packID string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return c.store.HasPackRecordContext(ctx, packID)
}

func (c *Catalog) PruneUnreferenced(ctx context.Context) (int64, error) {
	return c.store.PruneUnreferencedPackIndex(ctx)
}

func (c *Catalog) RecordPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.store.RecordPackedBlobsWithAliasesContext(
		ctx, toStorePackRecord(record), toStoreAdoptions(adoptions))
}

func (c *Catalog) AdoptPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.store.AdoptPackedBlobsWithAliasesContext(
		ctx, toStorePackRecord(record), toStoreAdoptions(adoptions))
}

func (c *Catalog) DeletePackRecord(ctx context.Context, packID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.store.DeletePackRecordContext(ctx, packID)
}

func (c *Catalog) DeleteIndexEntry(ctx context.Context, hash packstore.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.store.DeletePackIndexEntryContext(ctx, hash.String())
}

func (c *Catalog) ListPackUsage(ctx context.Context) ([]packstore.PackUsage, error) {
	raw, err := c.store.ListPackUsage(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]packstore.PackUsage, len(raw))
	for i, usage := range raw {
		result[i] = packstore.PackUsage{PackRecord: fromStorePackRecord(usage.PackRecord),
			LiveEntries: usage.LiveEntries, LiveStoredBytes: usage.LiveStoredBytes,
			LiveRawBytes: usage.LiveRawBytes, MaxLiveStoredLen: usage.MaxLiveStoredLen,
			MaxLiveRawLen: usage.MaxLiveRawLen}
	}
	return result, nil
}

func (c *Catalog) ListLivePackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	raw, err := c.store.ListReferencedPackEntries(ctx, packID)
	if err != nil {
		return nil, err
	}
	return fromStorePackEntries(raw)
}

func (c *Catalog) CommitRepack(ctx context.Context, sourceIDs []string, records []packstore.PackRecord, moves []packstore.RepackMove) error {
	storeRecords := make([]store.PackRecord, len(records))
	for i, record := range records {
		storeRecords[i] = toStorePackRecord(record)
	}
	storeMoves := make([]store.RepackMove, len(moves))
	for i, move := range moves {
		storeMoves[i] = store.RepackMove{OldPackID: move.OldPackID, NewEntry: toStorePackEntry(move.NewEntry)}
	}
	return c.store.CommitRepack(ctx, sourceIDs, storeRecords, storeMoves)
}

func (c *Catalog) DeleteEmptyPackRecord(ctx context.Context, packID string) (bool, error) {
	return c.store.DeleteEmptyPackRecord(ctx, packID)
}

func (c *Catalog) ClearPackMetadata(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.store.ClearAttachmentPackMetadataContext(ctx)
}

func fromStorePackEntries(entries []store.PackIndexEntry) ([]packstore.IndexEntry, error) {
	result := make([]packstore.IndexEntry, len(entries))
	for i, entry := range entries {
		converted, err := entry.IndexEntry()
		if err != nil {
			return nil, err
		}
		result[i] = converted
	}
	return result, nil
}

func toStorePackEntry(entry packstore.IndexEntry) store.PackIndexEntry {
	return store.PackIndexEntry{BlobHash: entry.Hash.String(), PackID: entry.PackID,
		Offset: entry.Offset, StoredLen: entry.StoredLen, RawLen: entry.RawLen,
		Flags: entry.Flags, CRC32C: entry.CRC32C}
}

func toStoreAdoptions(adoptions []packstore.Adoption) []store.PackIndexAdoption {
	result := make([]store.PackIndexAdoption, len(adoptions))
	for i, adoption := range adoptions {
		result[i] = store.PackIndexAdoption{Entry: toStorePackEntry(adoption.Entry),
			OriginalHashes: adoption.OriginalHashes}
	}
	return result
}

func fromStorePackRecord(record store.PackRecord) packstore.PackRecord {
	return packstore.PackRecord{PackID: record.PackID, EntryCount: record.EntryCount,
		StoredBytes: record.StoredBytes, CreatedAt: record.CreatedAt}
}

func toStorePackRecord(record packstore.PackRecord) store.PackRecord {
	return store.PackRecord{PackID: record.PackID, EntryCount: record.EntryCount,
		StoredBytes: record.StoredBytes, CreatedAt: record.CreatedAt}
}
