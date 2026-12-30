// Package packcatalog stores live attachment pack metadata for Kit.
package packcatalog

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Database supplies the archive's logged queries and single-attempt writes.
type Database interface {
	Core() dbcore.Core
	WriteOnce(ctx context.Context, fn func(dbcore.BoundTx) error) error
}

// Catalog owns the live attachment pack index, verification cursor and repack transactions.
type Catalog struct {
	db             dbcore.Core
	owner          Database
	attachmentsDir string
}

func New(st Database) *Catalog { return NewMaintenance(st, "") }

// NewMaintenance can also resolve missing sizes from the loose attachment tree.
func NewMaintenance(st Database, attachmentsDir string) *Catalog {
	return &Catalog{db: st.Core(), owner: st, attachmentsDir: attachmentsDir}
}

var _ packstore.Catalog = (*Catalog)(nil)

func (c *Catalog) Resolve(ctx context.Context, hash packstore.Hash) (packstore.Location, error) {
	if err := ctx.Err(); err != nil {
		return packstore.Location{}, err
	}
	location, err := c.ResolveAttachmentBlobContext(ctx, hash.String())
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
	raw, err := c.ListReferencedBlobHashesContext(ctx)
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
	if PackVerificationSkipsLooseEnumeration(ctx) {
		return nil, nil
	}
	raw, err := c.ListUnpackedBlobsContext(ctx)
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
	if pass, ok := packVerificationFromContext(ctx); ok {
		entries, err := c.listPackVerificationWindow(ctx, pass, c.attachmentsDir)
		if err != nil {
			return nil, err
		}
		return fromStorePackEntries(entries)
	}
	raw, err := c.ListIndexedBlobEntriesContext(ctx)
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

func (c *Catalog) ListPackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := c.ListAttachmentPackEntriesContext(ctx, packID)
	if err != nil {
		return nil, err
	}
	return fromStorePackEntries(raw)
}

// RecordPack preserves an existing mapping when a concurrent writer won.
func (c *Catalog) RecordPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	return c.publish(ctx, record, adoptions, false)
}

// AdoptPack replaces missing or corrupt mappings after orphan verification.
func (c *Catalog) AdoptPack(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption) error {
	return c.publish(ctx, record, adoptions, true)
}

func (c *Catalog) publish(ctx context.Context, record packstore.PackRecord, adoptions []packstore.Adoption, replace bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries := make([]PackIndexEntry, len(adoptions))
	aliases := make([][]string, len(adoptions))
	for i, adoption := range adoptions {
		entries[i] = toStorePackEntry(adoption.Entry)
		aliases[i] = adoption.OriginalHashes
	}
	return c.recordPackedBlobs(ctx, record, entries, replace, aliases)
}

func (c *Catalog) DeleteIndexEntry(ctx context.Context, hash packstore.Hash) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return c.DeletePackIndexEntryContext(ctx, hash.String())
}

func (c *Catalog) ListLivePackEntries(ctx context.Context, packID string) ([]packstore.IndexEntry, error) {
	raw, err := c.ListReferencedPackEntries(ctx, packID)
	if err != nil {
		return nil, err
	}
	return fromStorePackEntries(raw)
}

func fromStorePackEntries(entries []PackIndexEntry) ([]packstore.IndexEntry, error) {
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

func toStorePackEntry(entry packstore.IndexEntry) PackIndexEntry {
	return PackIndexEntry{BlobHash: entry.Hash.String(), PackID: entry.PackID,
		Offset: entry.Offset, StoredLen: entry.StoredLen, RawLen: entry.RawLen,
		Flags: entry.Flags, CRC32C: entry.CRC32C}
}
