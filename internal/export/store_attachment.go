package export

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"go.kenn.io/kit/packstore"

	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/mime"
)

var attachmentLooseStores sync.Map

// ErrAttachmentSourceChanged reports that a source no longer matches the
// identity observed before it was staged.
var ErrAttachmentSourceChanged = errors.New("attachment source changed")

type attachmentLooseStoreKey struct {
	baseDir string
	staging packstore.StagingMode
}

// prepareStorageDir ensures the base attachments directory exists, resolves
// symlinks, and returns the resolved absolute path.
func prepareStorageDir(attachmentsDir string) (string, error) {
	baseDir, err := filepath.Abs(attachmentsDir)
	if err != nil {
		return "", fmt.Errorf("abs attachments dir %q: %w", attachmentsDir, err)
	}
	if err := fileutil.SecureMkdirAll(baseDir, 0700); err != nil {
		return "", fmt.Errorf("create attachments dir: %w", err)
	}
	if err := fileutil.SecureChmod(baseDir, 0700); err != nil {
		return "", fmt.Errorf("chmod attachments dir: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		return "", fmt.Errorf("resolve attachments dir %q: %w", attachmentsDir, err)
	}
	st, err := os.Lstat(resolved)
	if err != nil {
		return "", fmt.Errorf("lstat attachments dir: %w", err)
	}
	if !st.IsDir() {
		return "", fmt.Errorf("attachments dir %q is not a directory", resolved)
	}
	return resolved, nil
}

// StoreAttachmentFile stores att.Content on disk under attachmentsDir using
// content-addressed storage (hash[:2]/hash). It validates existing files when
// de-duping. If attachmentsDir is a symlink, it is resolved before writing.
//
// Empty content is skipped. Returns the storage path relative to attachmentsDir
// (e.g. "ab/<hash>"), or empty string if nothing was stored.
func StoreAttachmentFile(attachmentsDir string, att *mime.Attachment) (string, error) {
	return storeAttachmentFile(attachmentsDir, att, false)
}

// StoreAttachmentFileIncludingEmpty stores loaded attachment content even
// when it is a present zero-length slice. A nil Content slice still means the
// bytes were not loaded and is skipped.
func StoreAttachmentFileIncludingEmpty(attachmentsDir string, att *mime.Attachment) (string, error) {
	return storeAttachmentFile(attachmentsDir, att, true)
}

func storeAttachmentFile(attachmentsDir string, att *mime.Attachment, includeEmpty bool) (string, error) {
	if attachmentsDir == "" || att.Content == nil || (!includeEmpty && len(att.Content) == 0) {
		return "", nil
	}

	var expectedHash packstore.Hash
	var err error
	if att.ContentHash != "" {
		normalized := strings.ToLower(att.ContentHash)
		if err := ValidateContentHash(normalized); err != nil {
			return "", fmt.Errorf("invalid attachment content hash %q: %w", normalized, err)
		}
		expectedHash, err = packstore.ParseHash(normalized)
		if err != nil {
			return "", fmt.Errorf("parse attachment content hash: %w", err)
		}
	}
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return "", err
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingSameDirectory)
	if err != nil {
		return "", err
	}

	result, writeErr := loose.WriteBytes(context.Background(), att.Content, packstore.WriteOptions{
		Durability:   packstore.AtomicPublication,
		Dedup:        packstore.VerifyFullHash,
		ExpectedHash: expectedHash,
		ExpectedSize: int64(len(att.Content)),
		SizeKnown:    true,
	})
	if result.Hash != "" && (expectedHash == "" || result.Hash == expectedHash) {
		att.ContentHash = result.Hash.String()
	}
	if writeErr != nil {
		return "", fmt.Errorf("store loose attachment: %w", writeErr)
	}
	recordLooseBlobCreated(baseDir, result.Created)
	contentHash := result.Hash.String()
	return path.Join(contentHash[:2], contentHash), nil
}

func attachmentLooseStore(baseDir string, staging packstore.StagingMode) (*packstore.LooseStore, error) {
	key := attachmentLooseStoreKey{baseDir: baseDir, staging: staging}
	if existing, ok := attachmentLooseStores.Load(key); ok {
		store, ok := existing.(*packstore.LooseStore)
		if !ok {
			return nil, errors.New("attachment loose store cache contains an invalid value")
		}
		return store, nil
	}
	options := packstore.LayoutOptions{Staging: staging}
	if staging == packstore.StagingStoreDirectory {
		options.StagingDir = "."
	}
	layout, err := packstore.NewLayout(baseDir, options)
	if err != nil {
		return nil, fmt.Errorf("create attachment layout: %w", err)
	}
	loose, err := packstore.NewLooseStore(layout)
	if err != nil {
		return nil, fmt.Errorf("create loose attachment store: %w", err)
	}
	actual, _ := attachmentLooseStores.LoadOrStore(key, loose)
	store, ok := actual.(*packstore.LooseStore)
	if !ok {
		return nil, errors.New("attachment loose store cache contains an invalid value")
	}
	return store, nil
}

// DurableAttachmentReceipt describes a loose publication attempt. Created
// distinguishes a blob introduced by this call from a verified deduplication.
// A receipt returned with an error does not certify completed durability.
type DurableAttachmentReceipt struct {
	StoragePath string
	ContentHash string
	Created     bool
}

// StoreAttachmentFileDurable publishes attachment content, including an empty
// blob, with packstore.DurablePublication when attachmentsDir is configured.
// It verifies deduplicated bytes and syncs file content and directory entries
// before success. Gmail sync, remote-image archival, and maintenance use this
// path when a stored reference or follow-up action requires durable bytes.
//
// A receipt can accompany an error after publication but before durability
// completes. Callers must check the error before recording success; Created
// identifies a new blob eligible for cleanup after checking its references.
func StoreAttachmentFileDurable(ctx context.Context, attachmentsDir string, att *mime.Attachment) (DurableAttachmentReceipt, error) {
	if attachmentsDir == "" {
		return DurableAttachmentReceipt{}, nil
	}
	var expectedHash packstore.Hash
	var err error
	if att.ContentHash != "" {
		normalized := strings.ToLower(att.ContentHash)
		if err := ValidateContentHash(normalized); err != nil {
			return DurableAttachmentReceipt{}, fmt.Errorf("invalid attachment content hash %q: %w", normalized, err)
		}
		expectedHash, err = packstore.ParseHash(normalized)
		if err != nil {
			return DurableAttachmentReceipt{}, fmt.Errorf("parse attachment content hash: %w", err)
		}
	}
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return DurableAttachmentReceipt{}, err
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingSameDirectory)
	if err != nil {
		return DurableAttachmentReceipt{}, err
	}
	result, writeErr := loose.WriteBytes(ctx, att.Content, packstore.WriteOptions{
		Durability:   packstore.DurablePublication,
		Dedup:        packstore.VerifyFullHash,
		ExpectedHash: expectedHash,
		ExpectedSize: int64(len(att.Content)),
		SizeKnown:    true,
	})
	if result.Hash != "" && (expectedHash == "" || result.Hash == expectedHash) {
		att.ContentHash = result.Hash.String()
	}
	receipt := DurableAttachmentReceipt{Created: result.Created}
	if result.Hash != "" {
		receipt.ContentHash = result.Hash.String()
		receipt.StoragePath = path.Join(receipt.ContentHash[:2], receipt.ContentHash)
	}
	if writeErr != nil {
		return receipt, fmt.Errorf("store durable loose attachment: %w", writeErr)
	}
	recordLooseBlobCreated(baseDir, result.Created)
	return receipt, nil
}

// RemoveAttachmentFileDurable removes a blob only when receipt proves the
// corresponding publication created it. Callers remain responsible for
// checking that no committed attachment row references StoragePath.
func RemoveAttachmentFileDurable(attachmentsDir string, receipt DurableAttachmentReceipt) error {
	if !receipt.Created {
		return nil
	}
	if attachmentsDir == "" {
		return errors.New("attachments directory is required")
	}
	if err := ValidateContentHash(receipt.ContentHash); err != nil {
		return fmt.Errorf("invalid attachment content hash %q: %w", receipt.ContentHash, err)
	}
	expectedPath := path.Join(receipt.ContentHash[:2], receipt.ContentHash)
	if receipt.StoragePath != expectedPath {
		return fmt.Errorf("attachment storage path %q does not match content hash", receipt.StoragePath)
	}
	hash, err := packstore.ParseHash(receipt.ContentHash)
	if err != nil {
		return fmt.Errorf("parse attachment content hash: %w", err)
	}
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return err
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingSameDirectory)
	if err != nil {
		return err
	}
	if err := loose.Remove(hash, packstore.DurableRemoval); err != nil {
		return fmt.Errorf("remove durable loose attachment: %w", err)
	}
	return nil
}

// hashSourceFile hashes f without staging any bytes, enforcing maxSize on
// the bytes actually read.
func hashSourceFile(f *os.File, srcPath string, maxSize int64) (string, int64, error) {
	src := io.Reader(f)
	if maxSize > 0 {
		src = io.LimitReader(f, maxSize+1)
	}
	h := sha256.New()
	size, err := io.Copy(h, src)
	if err != nil {
		return "", 0, fmt.Errorf("hash attachment source: %w", err)
	}
	if maxSize > 0 && size > maxSize {
		return "", 0, fmt.Errorf("attachment source %q exceeds %d bytes", srcPath, maxSize)
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// StoreAttachmentFromPathVerified stores a regular source file under its
// verified content hash. It hashes the source before staging, verifies an
// existing blob before returning it, and checks the same identity again while
// staging a new blob. expectedHash and expectedSize must come from a prior
// trusted snapshot; maxSize bounds both reads when positive.
func StoreAttachmentFromPathVerified(ctx context.Context, attachmentsDir, srcPath, expectedHash string, expectedSize, maxSize int64) (string, string, int64, error) {
	if attachmentsDir == "" || srcPath == "" || expectedHash == "" || expectedSize < 0 {
		return "", "", 0, errors.New("attachments dir, source path, and expected identity are required")
	}
	expectedHash = strings.ToLower(expectedHash)
	hash, err := packstore.ParseHash(expectedHash)
	if err != nil {
		return "", "", 0, fmt.Errorf("parse attachment content hash: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", "", 0, err
	}
	linfo, err := os.Lstat(srcPath)
	if err != nil {
		return "", "", 0, fmt.Errorf("lstat attachment source: %w", err)
	}
	if !linfo.Mode().IsRegular() {
		return "", "", 0, fmt.Errorf("attachment source %q is not a regular file", srcPath)
	}
	if linfo.Size() != expectedSize {
		return "", "", linfo.Size(), ErrAttachmentSourceChanged
	}
	if maxSize > 0 && linfo.Size() > maxSize {
		return "", "", 0, fmt.Errorf("attachment source %q is %d bytes (max %d)", srcPath, linfo.Size(), maxSize)
	}
	f, err := os.Open(srcPath)
	if err != nil {
		return "", "", 0, fmt.Errorf("open attachment source: %w", err)
	}
	defer func() { _ = f.Close() }()
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return "", "", 0, err
	}
	contentHash, size, err := hashSourceFileContext(ctx, f, srcPath, maxSize)
	if err != nil {
		return "", "", 0, err
	}
	if contentHash != expectedHash || size != expectedSize {
		return "", contentHash, size, ErrAttachmentSourceChanged
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingStoreDirectory)
	if err != nil {
		return "", contentHash, size, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", contentHash, size, fmt.Errorf("rewind attachment source: %w", err)
	}
	result, writeErr := loose.Write(ctx, &ContextReader{Context: ctx, Reader: f}, packstore.WriteOptions{
		Durability:   packstore.AtomicPublication,
		Dedup:        packstore.VerifyFullHash,
		ExpectedHash: hash,
		ExpectedSize: size,
		SizeKnown:    true,
		MaxBytes:     maxSize,
	})
	if writeErr != nil {
		return "", contentHash, size, fmt.Errorf("store attachment source %q: %w", srcPath, writeErr)
	}
	recordLooseBlobCreated(baseDir, result.Created)
	return path.Join(expectedHash[:2], expectedHash), expectedHash, size, nil
}

// HashAttachmentSource hashes a regular source file without staging a loose copy.
func HashAttachmentSource(ctx context.Context, srcPath string, maxSize int64) (string, int64, error) {
	f, err := OpenAttachmentSource(srcPath, maxSize)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	return hashSourceFileContext(ctx, f, srcPath, maxSize)
}

func hashSourceFileContext(ctx context.Context, f *os.File, srcPath string, maxSize int64) (string, int64, error) {
	src := io.Reader(&ContextReader{Context: ctx, Reader: f})
	if maxSize > 0 {
		src = io.LimitReader(src, maxSize+1)
	}
	h := sha256.New()
	size, err := io.Copy(h, src)
	if err != nil {
		return "", 0, fmt.Errorf("hash attachment source %q: %w", srcPath, err)
	}
	if maxSize > 0 && size > maxSize {
		return "", 0, ErrAttachmentSourceChanged
	}
	return hex.EncodeToString(h.Sum(nil)), size, nil
}

// ContextReader stops reading when its context is canceled.
type ContextReader struct {
	Context context.Context
	Reader  io.Reader
}

func (r *ContextReader) Read(p []byte) (int, error) {
	if err := r.Context.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

// OpenAttachmentSource opens a regular file and checks its size when maxSize > 0.
func OpenAttachmentSource(srcPath string, maxSize int64) (*os.File, error) {
	linfo, err := os.Lstat(srcPath)
	if err != nil {
		return nil, fmt.Errorf("lstat attachment source: %w", err)
	}
	if !linfo.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open attachment source", Path: srcPath, Err: errors.New("not a regular file")}
	}
	if maxSize > 0 && linfo.Size() > maxSize {
		return nil, &os.PathError{Op: "open attachment source", Path: srcPath, Err: fmt.Errorf("%d bytes (max %d)", linfo.Size(), maxSize)}
	}

	return os.Open(srcPath)
}

// StoreAttachmentFromPath streams the regular file at srcPath into
// content-addressed storage under attachmentsDir (hash[:2]/hash), hashing
// without loading the file into memory. maxSize > 0 rejects larger sources.
//
// The source is hashed before any bytes are staged, so importing content
// that is already stored needs no temp-file writes and no free disk space.
// When the blob is new, the source is re-read and staged with the hash
// recomputed in the same read, so the stored bytes always match the returned
// hash and size even if the source file changes between the two reads;
// maxSize is enforced on the bytes actually read, not just the pre-read stat.
//
// Returns the storage path relative to attachmentsDir, the content hash, and
// the stored size. On failures after the source was hashed, contentHash and
// size are still returned (with an empty storage path) so callers can record
// metadata for content they could not store.
func StoreAttachmentFromPath(ctx context.Context, attachmentsDir, srcPath string, maxSize int64) (string, string, int64, error) {
	if attachmentsDir == "" || srcPath == "" {
		return "", "", 0, errors.New("attachments dir and source path are required")
	}
	f, err := OpenAttachmentSource(srcPath, maxSize)
	if err != nil {
		return "", "", 0, err
	}
	defer func() { _ = f.Close() }()
	return StoreAttachmentFromFile(ctx, attachmentsDir, f, maxSize)
}

// StoreAttachmentFromFile is StoreAttachmentFromPath for a source that is open.
func StoreAttachmentFromFile(ctx context.Context, attachmentsDir string, f *os.File, maxSize int64) (string, string, int64, error) {
	srcPath := f.Name()
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return "", "", 0, err
	}

	contentHash, size, err := hashSourceFile(f, srcPath, maxSize)
	if err != nil {
		return "", "", 0, err
	}
	hash, err := packstore.ParseHash(contentHash)
	if err != nil {
		return "", contentHash, size, fmt.Errorf("parse attachment content hash: %w", err)
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingStoreDirectory)
	if err != nil {
		return "", contentHash, size, err
	}
	if _, exists, err := loose.Verify(hash, size, packstore.VerifyFullHash, packstore.AtomicPublication); err != nil {
		return "", contentHash, size, fmt.Errorf("verify loose attachment: %w", err)
	} else if exists {
		return path.Join(contentHash[:2], contentHash), contentHash, size, nil
	}

	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", contentHash, size, fmt.Errorf("rewind attachment source: %w", err)
	}
	result, writeErr := loose.Write(ctx, f, packstore.WriteOptions{
		Durability: packstore.AtomicPublication,
		Dedup:      packstore.VerifyFullHash,
		MaxBytes:   maxSize,
	})
	if result.Hash != "" {
		contentHash = result.Hash.String()
		size = result.Size
	}
	if writeErr != nil {
		return "", contentHash, size, fmt.Errorf("store attachment source %q: %w", srcPath, writeErr)
	}
	recordLooseBlobCreated(baseDir, result.Created)
	return path.Join(contentHash[:2], contentHash), contentHash, size, nil
}

// SourceReader remembers a failed read from the source, so a caller of
// StoreAttachmentStream can tell a dropped download from a local write failure.
type SourceReader struct {
	R   io.Reader
	Err error
}

func (s *SourceReader) Read(p []byte) (int, error) {
	n, err := s.R.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		s.Err = err
	}
	return n, err
}

// ErrAttachmentTooLarge reports a stream that exceeded its size cap; nothing was published.
var ErrAttachmentTooLarge = errors.New("attachment exceeds size limit")

// StoreAttachmentStream streams r into content-addressed storage under
// attachmentsDir without buffering it in memory. maxSize > 0 caps the stream.
// Returns the storage path relative to attachmentsDir, the content hash, and the size.
func StoreAttachmentStream(ctx context.Context, attachmentsDir string, r io.Reader, maxSize int64) (string, string, int64, error) {
	if attachmentsDir == "" || r == nil {
		return "", "", 0, errors.New("attachments dir and reader are required")
	}
	baseDir, err := prepareStorageDir(attachmentsDir)
	if err != nil {
		return "", "", 0, err
	}
	loose, err := attachmentLooseStore(baseDir, packstore.StagingStoreDirectory)
	if err != nil {
		return "", "", 0, err
	}
	counted := &countingReader{r: r}
	result, err := loose.Write(ctx, counted, packstore.WriteOptions{
		Durability: packstore.AtomicPublication,
		Dedup:      packstore.VerifyFullHash,
		MaxBytes:   maxSize,
	})
	if err != nil {
		// packstore reports the cap and a corrupt existing blob alike, so the
		// bytes read decide: only a stream past the cap is too large.
		if maxSize > 0 && counted.n > maxSize && errors.Is(err, packstore.ErrContentMismatch) {
			return "", "", 0, ErrAttachmentTooLarge
		}
		return "", "", 0, fmt.Errorf("store attachment stream: %w", err)
	}
	recordLooseBlobCreated(baseDir, result.Created)
	contentHash := result.Hash.String()
	return path.Join(contentHash[:2], contentHash), contentHash, result.Size, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
