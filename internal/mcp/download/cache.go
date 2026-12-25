// Package download caches MCP snapshots for chunked reads.
package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/query"
)

const (
	MaxBytes         = 256 << 20
	maxDownloads     = 8
	downloadLifetime = 5 * time.Minute
)

var (
	ErrExpired  = errors.New("download expired or sha256 does not match; restart at offset 0 without sha256")
	ErrTooLarge = errors.New("chunk downloads are limited to 256 MiB per object")
)

type Request struct {
	Digest string
	Offset int64
	Length int64
}

type Attachment struct {
	Metadata *query.AttachmentInfo
	MIMEType string
	Data     []byte
}

type Key struct {
	Operation  string
	Identity   string
	Message    query.MessageRef
	Attachment int64
}

type Snapshot struct {
	ETag       string
	MediaType  string
	Validate   func(context.Context) error
	Data       []byte
	Digest     string
	Original   *query.OriginalMessage
	Attachment *Attachment
	expires    time.Time
	timer      *time.Timer
}

// Cache retains at most 256 MiB across eight downloads. A digest pins
// continuations to their initial bytes until a fresh read replaces the snapshot.
type Cache struct {
	mu       sync.Mutex
	entries  map[Key]*Snapshot
	loading  map[Key]chan struct{}
	bytes    int
	closed   bool
	maxBytes int // Zero uses MaxBytes.
}

func (c *Cache) Get(ctx context.Context, key Key, req Request, load func() (*Snapshot, error)) (*Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maxBytes := c.maxBytes
	if maxBytes == 0 {
		maxBytes = MaxBytes
	}
retry:
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.closed {
		return nil, ErrExpired
	}
	if entry := c.entries[key]; entry != nil && (key.Operation == "" || req.Offset != 0) {
		if time.Now().Before(entry.expires) {
			if entry.Validate != nil {
				if err := entry.Validate(ctx); err != nil {
					if !errors.Is(err, ErrExpired) {
						return nil, err
					}
					c.remove(key)
					entry = nil
				}
			}
			if entry != nil {
				if req.Digest != "" && req.Digest != entry.Digest {
					return nil, ErrExpired
				}
				return entry, nil
			}
		} else {
			c.remove(key)
		}
	}
	if req.Offset != 0 {
		return nil, ErrExpired
	}
	if key.Operation == "" {
		if pending := c.loading[key]; pending != nil {
			err := func() error {
				c.mu.Unlock()
				defer c.mu.Lock()
				select {
				case <-pending:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}()
			if err != nil {
				return nil, err
			}
			goto retry
		}
		if c.loading == nil {
			c.loading = make(map[Key]chan struct{})
		}
		pending := make(chan struct{})
		c.loading[key] = pending
		defer func() {
			delete(c.loading, key)
			close(pending)
		}()
	}
	entry, err := func() (*Snapshot, error) {
		c.mu.Unlock()
		defer c.mu.Lock()
		entry, err := load()
		if err != nil {
			return nil, err
		}
		if len(entry.Data) > maxBytes {
			return nil, ErrTooLarge
		}
		sum := sha256.Sum256(entry.Data)
		entry.Digest = hex.EncodeToString(sum[:])
		return entry, nil
	}()
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.closed {
		return nil, ErrExpired
	}
	if key.Operation == "" && c.entries[key] != nil {
		goto retry
	}
	if req.Digest != "" && req.Digest != entry.Digest {
		return nil, ErrExpired
	}
	if key.Operation != "" {
		if c.entries[key] != nil {
			c.remove(key)
		}
		if req.Offset == 0 && int64(len(entry.Data)) <= req.Length {
			return entry, nil
		}
	}
	for len(c.entries) >= maxDownloads || c.bytes+len(entry.Data) > maxBytes {
		var oldest Key
		var expires time.Time
		for key, cached := range c.entries {
			if expires.IsZero() || cached.expires.Before(expires) {
				oldest, expires = key, cached.expires
			}
		}
		c.remove(oldest)
	}
	if c.entries == nil {
		c.entries = make(map[Key]*Snapshot)
	}
	entry.expires = time.Now().Add(downloadLifetime)
	c.entries[key] = entry
	c.bytes += len(entry.Data)
	entry.timer = time.AfterFunc(downloadLifetime, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.entries[key] == entry {
			c.remove(key)
		}
	})
	return entry, nil
}

func (c *Cache) remove(key Key) {
	entry := c.entries[key]
	entry.timer.Stop()
	c.bytes -= len(entry.Data)
	delete(c.entries, key)
}

func (c *Cache) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	for key := range c.entries {
		c.remove(key)
	}
}
