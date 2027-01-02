package signalexport

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/fileutil"
)

const (
	maxRecord      = 16 << 20
	maxMetadata    = 64 << 10
	ambiguousMedia = "\x00"
)

type peer struct {
	key, name, kind, phone, aci, pni string
	fallbacks                        []string
	ambiguousFallbacks               []string
	directFallbacks                  []string
	ambiguousDirectFallbacks         []string
	ambiguous                        bool
}

func (p peer) equalDefinition(o peer) bool {
	if p.name != o.name || p.kind != o.kind || p.phone != o.phone || p.aci != o.aci || p.pni != o.pni {
		return false
	}
	if p.kind == "group_chat" || (p.phone == "" && p.aci == "" && p.pni == "") {
		return p.key == o.key
	}
	return true
}

type reader struct {
	media                  map[string]map[string]string
	omitted                map[string]int64
	root                   *os.Root
	file                   *os.File
	lines                  *bufio.Scanner
	line                   int
	header                 backupInfo
	peers                  map[decimal]peer
	peersByACI             map[string]peer
	tokenClaims            map[string]int
	chats                  map[decimal]decimal
	self                   decimal
	strings                int
	maxEntries, maxStrings int
	empty, unknown         int64
	sawChatItem            bool
	recipientAfterChat     bool
}

func openReader(ctx context.Context, path string) (r *reader, retErr error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, fmt.Errorf("signal export directory: %w", err)
	}
	r = &reader{
		media:       map[string]map[string]string{},
		omitted:     map[string]int64{},
		root:        root,
		peers:       map[decimal]peer{},
		peersByACI:  map[string]peer{},
		tokenClaims: map[string]int{},
		chats:       map[decimal]decimal{},
		maxEntries:  100000,
		maxStrings:  64 << 20,
	}
	resource := r
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, resource.Close())
		}
	}()
	f, err := openRegular(root, "metadata.json")
	if err != nil {
		return nil, err
	}
	b, err := io.ReadAll(io.LimitReader(&export.ContextReader{Context: ctx, Reader: f}, maxMetadata+1))
	err = errors.Join(err, f.Close())
	if err != nil {
		return nil, err
	}
	if len(b) > maxMetadata {
		return nil, errors.New("signal export: metadata limit (64 KiB)")
	}
	var metadata struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &metadata); err != nil {
		return nil, fmt.Errorf("metadata.json: %w", err)
	}
	if metadata.Version != 1 {
		return nil, fmt.Errorf("metadata.json: unsupported version %d; expected 1", metadata.Version)
	}
	r.file, err = openRegular(root, "main.jsonl")
	if err != nil {
		return nil, err
	}
	r.lines = bufio.NewScanner(&export.ContextReader{Context: ctx, Reader: r.file})
	r.lines.Buffer(make([]byte, 0, 64<<10), maxRecord)
	b, err = r.next()
	if err != nil {
		return nil, fmt.Errorf("signal header: %w", err)
	}
	if err = json.Unmarshal(b, &r.header); err != nil {
		return nil, fmt.Errorf("signal header version: %w", err)
	}
	if r.header.Version != "1" {
		return nil, errors.New("signal header: unsupported version; expected string \"1\"")
	}
	b, err = r.next()
	if err != nil {
		return nil, fmt.Errorf("signal account frame: %w", err)
	}
	frame, err := decodeObject(b)
	if err != nil || len(frame) != 1 || frame["account"] == nil {
		return nil, errors.New("signal line 2: expected one account frame")
	}
	if _, err := decodeObject(frame["account"]); err != nil {
		return nil, fmt.Errorf("signal account: %w", err)
	}
	return r, nil
}

// openRegular rejects nonregular inputs before an open can block on a FIFO,
// and re-checks the opened descriptor to close TOCTOU swaps.
func openRegular(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("signal %s: expected regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	info, err = f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("signal %s: expected regular file", name)
	}
	return f, nil
}

func (r *reader) Close() error {
	var err error
	if r.file != nil {
		err = r.file.Close()
	}
	return errors.Join(err, r.root.Close())
}

func decodeObject(b []byte) (map[string]jsontext.Value, error) {
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(b, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("expected JSON object")
	}
	return obj, nil
}

func (r *reader) next() ([]byte, error) {
	if !r.lines.Scan() {
		if err := r.lines.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				return nil, fmt.Errorf("signal line %d: record limit (16 MiB)", r.line+1)
			}
			return nil, fmt.Errorf("read Signal input: %w", err)
		}
		return nil, io.EOF
	}
	r.line++
	return r.lines.Bytes(), nil
}

func (r *reader) budget(n int) error {
	if len(r.peers)+len(r.chats) >= r.maxEntries {
		return errors.New("lookup entries limit (100000)")
	}
	if r.strings+n > r.maxStrings {
		return errors.New("lookup strings limit (64 MiB)")
	}
	r.strings += n
	return nil
}

func (r *reader) frames(ctx context.Context, visit func(*chatItem, []byte, int) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := r.next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err = r.frame(b, visit); err != nil {
			return fmt.Errorf("signal line %d: %w", r.line, err)
		}
	}
}

func (r *reader) frame(b []byte, visit func(*chatItem, []byte, int) error) error {
	frame, err := decodeObject(b)
	if err != nil {
		return err
	}
	if len(frame) == 0 {
		r.empty++
		return nil
	}
	if len(frame) != 1 {
		return errors.New("expected one flat Frame kind")
	}
	for kind, raw := range frame {
		switch kind {
		case "account":
			return errors.New("duplicate account frame")
		case "recipient":
			if r.sawChatItem {
				r.recipientAfterChat = true
			}
			var rec recipient
			if err := json.Unmarshal(raw, &rec); err != nil {
				return err
			}
			if rec.ID == "" || rec.ID == "0" {
				return errors.New("recipient id required")
			}
			p := recipientPeer(rec)
			if old, ok := r.peers[rec.ID]; ok {
				if !old.equalDefinition(p) {
					return errors.New("conflicting recipient definition")
				}
				return nil
			}
			if rec.Self != nil {
				if p.key != "self" {
					return errors.New("self recipient has conflicting destinations")
				}
				if r.self != "" && r.self != rec.ID {
					return errors.New("multiple Self recipients")
				}
				r.self = rec.ID
			}
			if err := r.budget(len(p.key) + len(p.name) + len(p.kind) + len(rec.ID)); err != nil {
				return err
			}
			r.peers[rec.ID] = p
			if p.aci != "" {
				r.peersByACI[p.aci] = p
			}
			if p.key != "" {
				r.tokenClaims[p.key]++
			}
			for _, fb := range p.fallbacks {
				r.tokenClaims[fb]++
			}
		case "chat":
			var c chat
			if err := json.Unmarshal(raw, &c); err != nil {
				return err
			}
			if c.ID == "" || c.ID == "0" || c.RecipientID == "" {
				return errors.New("chat id and recipientId required")
			}
			ref := c.RecipientID
			if old, ok := r.chats[c.ID]; ok {
				if old != ref {
					return errors.New("conflicting chat definition")
				}
				return nil
			}
			if _, ok := r.peers[c.RecipientID]; !ok {
				return errors.New("chat recipient must precede chat")
			}
			if err := r.budget(len(c.ID) + len(c.RecipientID)); err != nil {
				return err
			}
			r.chats[c.ID] = ref
		case "chatItem":
			r.sawChatItem = true
			var m chatItem
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			return visit(&m, raw, r.line)
		case "adHocCall", "installedStickerPack", "hiddenStickerPack", "favoriteStickerList", "notificationProfile", "chatFolder":
			r.omitted[kind]++
		default:
			r.unknown++
		}
	}
	return nil
}

// mediaName resolves files/<prefix>/<hash>[.<ext>] under the export root.
func (r *reader) mediaName(hash string) (string, string) {
	prefix := hash[:2]
	m, ok := r.media[prefix]
	if !ok {
		name := "files/" + prefix
		var d *os.File
		_, err := fileutil.StatInRoot(r.root, name)
		if err == nil {
			d, err = r.root.Open(name)
		}
		if errors.Is(err, os.ErrNotExist) {
			r.media[prefix] = map[string]string{}
			return "", "missing"
		}
		if err != nil {
			return "", "missing_or_unsafe"
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return "", "unreadable_directory"
		}
		m = make(map[string]string, len(entries))
		for _, entry := range entries {
			name := entry.Name()
			if len(name) < 64 || (len(name) > 64 && name[64] != '.') {
				continue
			}
			stem := name[:64]
			if stem[:2] != prefix || strings.Trim(stem, "0123456789abcdef") != "" {
				continue
			}
			if _, dup := m[stem]; dup {
				m[stem] = ambiguousMedia
			} else {
				m[stem] = name[64:]
			}
		}
		r.media[prefix] = m
	}
	suffix, found := m[hash]
	if !found {
		return "", "missing"
	}
	if suffix == ambiguousMedia {
		return "", "ambiguous"
	}
	return hash + suffix, ""
}
