package slack

import (
	"os"
	"sync"

	"go.kenn.io/msgvault/internal/export"
)

type fileRefKey struct {
	sourceID int64
	channel  string
	dir      string
	id       string
	url      string
	size     int64
}

func fileRefKeyFor(sourceID int64, channel, dir string, f *File) fileRefKey {
	ref := f.URLPrivate
	if ref == "" {
		ref = f.URLPrivateDownload
	}
	return fileRefKey{sourceID: sourceID, channel: channel, dir: dir, id: f.ID, url: ref, size: f.Size}
}

// FileRefCache holds references to completed downloads between scheduled runs.
// Its zero value is ready for use. A nil cache does not retain references.
type FileRefCache struct {
	mu   sync.Mutex
	refs map[fileRefKey]fetchedFile
}

func (c *FileRefCache) get(key fileRefKey) (fetchedFile, bool) {
	if c == nil {
		return fetchedFile{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ref, ok := c.refs[key]
	if !ok {
		return fetchedFile{}, false
	}
	path, err := export.StoragePath(key.dir, ref.contentHash)
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(path)
		if err == nil && info.Size() == int64(ref.size) {
			return ref, true
		}
	}
	delete(c.refs, key)
	return fetchedFile{}, false
}

func (c *FileRefCache) put(key fileRefKey, ref fetchedFile) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refs == nil {
		c.refs = make(map[fileRefKey]fetchedFile)
	}
	c.refs[key] = ref
}

// RetainSources drops work for sources the scheduler no longer imports.
func (c *FileRefCache) RetainSources(sourceIDs []int64) {
	if c == nil {
		return
	}
	keep := make(map[int64]struct{}, len(sourceIDs))
	for _, id := range sourceIDs {
		keep[id] = struct{}{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.refs {
		if _, ok := keep[key.sourceID]; !ok {
			delete(c.refs, key)
		}
	}
}

func (c *FileRefCache) retainPage(sourceID int64, channel, dir string, msgs []Message) {
	if c == nil {
		return
	}
	keep := make(map[fileRefKey]struct{})
	for _, msg := range msgs {
		for _, file := range msg.Files {
			keep[fileRefKeyFor(sourceID, channel, dir, &file)] = struct{}{}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.refs {
		if key.sourceID == sourceID && key.channel == channel {
			if _, ok := keep[key]; !ok {
				delete(c.refs, key)
			}
		}
	}
}

func (c *FileRefCache) retainConversations(sourceID int64, channels map[string]bool) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.refs {
		if key.sourceID == sourceID && !channels[key.channel] {
			delete(c.refs, key)
		}
	}
}

func (c *FileRefCache) remove(key fileRefKey) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.refs, key)
}
