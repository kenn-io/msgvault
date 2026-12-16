package pst

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	charsets "github.com/emersion/go-message/charset"
	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/rotisserie/eris"
	"go.kenn.io/msgvault/internal/textutil"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/htmlindex"
)

func init() {
	// Register extended charsets so go-pst can decode non-UTF-8 encoded PST files.
	pstlib.ExtendCharsets(func(name string, enc encoding.Encoding) {
		charsets.RegisterEncoding(name, enc)
	})
}

// windowsFiletimeToTime converts a Windows FILETIME value (100-nanosecond
// intervals since 1601-01-01 UTC) to a time.Time. Returns zero time if ft == 0.
func windowsFiletimeToTime(ft int64) time.Time {
	if ft <= 0 {
		return time.Time{}
	}
	// 11644473600 seconds between Windows epoch (1601-01-01) and Unix epoch (1970-01-01).
	const epochDiff int64 = 11644473600
	secs := ft/10_000_000 - epochDiff
	ns := (ft % 10_000_000) * 100
	return time.Unix(secs, ns).UTC()
}

// File wraps a PST file for reading.
type File struct {
	pstFile *pstlib.File
	closer  io.Closer
}

// Open opens a PST file at path for reading.
func Open(path string) (*File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open: %w", err)
	}
	pstFile, err := pstlib.New(f)
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("parse pst: %w", err)
	}
	return &File{pstFile: pstFile, closer: f}, nil
}

// Close releases all resources held by the File.
func (f *File) Close() error {
	f.pstFile.Cleanup()
	return f.closer.Close()
}

// FolderEntry holds metadata about a PST folder.
type FolderEntry struct {
	Name     string
	Path     string // Full slash-separated path, e.g. "Personal Folders/Inbox/Archive"
	MsgCount int32
	// ID is the folder's node ID, unique within the PST even when two
	// folders share a path, such as "A/B" and "B" inside "A".
	ID int64
}

// MessageEntry holds the extracted email properties from a PST message.
type MessageEntry struct {
	// EntryID is the PST node identifier, used as part of the dedup key.
	EntryID string

	// FolderPath is the slash-separated folder path this message came from.
	FolderPath string

	// Subject is the message subject.
	Subject string

	// TransportMessageHeaders contains the original RFC 5322 headers as stored
	// by the PST, available for most internet-delivered messages. Empty for
	// drafts or messages sent via Exchange-only paths.
	TransportHeaders string

	// Body content.
	BodyText string
	BodyHTML string

	// Sender fields.
	SenderName        string
	SenderEmail       string
	SenderAddressType string // "SMTP" or "EX" (Exchange DN)

	// DisplayTo/Cc/Bcc are semicolon-separated display names from MAPI.
	// Email addresses must be parsed from TransportHeaders when available.
	DisplayTo  string
	DisplayCc  string
	DisplayBcc string

	// Threading headers.
	MessageID  string
	InReplyTo  string
	References string

	// Timestamps.
	SentAt       time.Time // ClientSubmitTime
	ReceivedAt   time.Time // MessageDeliveryTime
	CreationTime time.Time // PidTagCreationTime
}

// AttachmentEntry holds metadata and content for a PST attachment.
type AttachmentEntry struct {
	Filename  string
	MIMEType  string
	ContentID string
	Size      int32
	Content   []byte
}

// WalkFolderFunc is called for each folder during WalkFolders. The raw pstlib
// folder is provided so callers can iterate messages.
type WalkFolderFunc func(entry FolderEntry, folder *pstlib.Folder) error

// WalkFolders walks all folders in the PST file recursively, building
// slash-separated folder paths. Search folders are skipped automatically.
// Returns the first non-nil error returned by fn.
func (f *File) WalkFolders(fn WalkFolderFunc) error {
	return f.WalkFoldersReportingSkips(fn, nil)
}

// SkippedFunc is called with a folder and the index of a subfolder entry
// that can't be read, or -1 when none of its subfolders can.
type SkippedFunc func(parent FolderEntry, row int, err error)

// WalkFoldersReportingSkips walks like WalkFolders and calls skipped, when
// non-nil, for each subfolder it can't read. The walk continues through the
// readable ones.
func (f *File) WalkFoldersReportingSkips(fn WalkFolderFunc, skipped SkippedFunc) error {
	rootFolder, err := f.pstFile.GetRootFolder()
	if err != nil {
		return fmt.Errorf("get root folder: %w", err)
	}
	return walkFoldersRecursive(&rootFolder, "", fn, skipped)
}

func walkFoldersRecursive(folder *pstlib.Folder, parentPath string, fn WalkFolderFunc, skipped SkippedFunc) error {
	// Search folders are saved queries over messages stored in real folders.
	// go-pst refuses to iterate them even when their stored count is nonzero.
	if folder.Identifier.GetType() == pstlib.IdentifierTypeSearchFolder {
		return nil
	}

	path := folder.Name
	if parentPath != "" {
		path = parentPath + "/" + folder.Name
	}

	entry := FolderEntry{
		Name:     folder.Name,
		Path:     path,
		MsgCount: folder.MessageCount,
		ID:       int64(folder.Identifier),
	}

	if err := fn(entry, folder); err != nil {
		return err
	}

	if !folder.HasSubFolders {
		return nil
	}

	// Some PST variants (e.g. 32-bit) can fail to read sub-folder
	// metadata; report it and keep walking the folders that read.
	subFolders, rowErrs, err := readSubFolders(folder)
	if skipped != nil {
		if err != nil {
			skipped(entry, -1, err)
		}
		for _, row := range slices.Sorted(maps.Keys(rowErrs)) {
			skipped(entry, row, rowErrs[row])
		}
	}
	for i := range subFolders {
		if err := walkFoldersRecursive(&subFolders[i], path, fn, skipped); err != nil {
			return err
		}
	}
	return nil
}

// readSubFolders reads each subfolder entry on its own, where go-pst's
// GetSubFolders drops every entry when one fails to decode. It returns the
// entries that decode and each other entry's error by index.
func readSubFolders(folder *pstlib.Folder) ([]pstlib.Folder, map[int]error, error) {
	table, err := folder.GetSubFoldersTableContext()
	if err != nil {
		return nil, nil, fmt.Errorf("subfolder table: %w", err)
	}
	folders, rowErrs := collectSubFolders(len(table.Properties), func(i int) (pstlib.Folder, error) {
		return decodeSubFolder(folder.File, &table, table.Properties[i])
	})
	return folders, rowErrs, nil
}

// collectSubFolders returns the entries that decode, and each other entry's error by index.
func collectSubFolders(n int, decode func(i int) (pstlib.Folder, error)) ([]pstlib.Folder, map[int]error) {
	var folders []pstlib.Folder
	rowErrs := make(map[int]error)
	for i := range n {
		folder, err := decode(i)
		if err != nil {
			rowErrs[i] = err
			continue
		}
		folders = append(folders, folder)
	}
	return folders, rowErrs
}

// decodeSubFolder decodes one subfolder table row the way go-pst's
// GetSubFolders does.
func decodeSubFolder(file *pstlib.File, table *pstlib.TableContext, row []pstlib.Property) (pstlib.Folder, error) {
	folder := pstlib.Folder{File: file}
	for _, property := range row {
		reader, err := table.GetPropertyReader(property)
		if err != nil {
			return pstlib.Folder{}, fmt.Errorf("property reader: %w", err)
		}
		switch property.ID {
		case 12289:
			folder.Name, err = reader.GetString()
		case 26610:
			var id int32
			id, err = reader.GetInteger32()
			folder.Identifier = pstlib.Identifier(id)
		case 13826:
			folder.MessageCount, err = reader.GetInteger32()
		case 13834:
			folder.HasSubFolders, err = reader.GetBoolean()
		}
		if err != nil {
			return pstlib.Folder{}, fmt.Errorf("property %d: %w", property.ID, err)
		}
	}
	return folder, nil
}

// ExtractMessage extracts email properties from a pstlib.Message.
// Returns nil if the message is not an email (e.g. calendar, contact, task).
func ExtractMessage(msg *pstlib.Message, folderPath string) *MessageEntry {
	props, ok := msg.Properties.(*properties.Message)
	if !ok {
		return nil
	}

	subject := props.GetSubject()
	if subject == "" {
		subject = props.GetNormalizedSubject()
	}
	if subject == "" {
		subject = props.GetInternetSubject()
	}

	senderEmail := props.GetSenderEmailAddress()
	// Exchange Distinguished Names start with /O= — try to resolve to SMTP.
	if isExchangeDN(senderEmail) {
		if smtp := props.GetSmtpAddress(); smtp != "" {
			senderEmail = smtp
		} else {
			senderEmail = extractCN(senderEmail)
		}
	}

	return &MessageEntry{
		EntryID:           fmt.Sprintf("%d", msg.Identifier),
		FolderPath:        folderPath,
		Subject:           subject,
		TransportHeaders:  props.GetTransportMessageHeaders(),
		BodyText:          props.GetBody(),
		BodyHTML:          htmlBody(msg, props),
		SenderName:        props.GetSenderName(),
		SenderEmail:       senderEmail,
		SenderAddressType: props.GetSenderAddressType(),
		DisplayTo:         props.GetDisplayTo(),
		DisplayCc:         props.GetDisplayCc(),
		DisplayBcc:        props.GetDisplayBcc(),
		MessageID:         props.GetInternetMessageId(),
		InReplyTo:         props.GetInReplyToId(),
		References:        props.GetInternetReferences(),
		SentAt:            windowsFiletimeToTime(props.GetClientSubmitTime()),
		ReceivedAt:        windowsFiletimeToTime(props.GetMessageDeliveryTime()),
		CreationTime:      windowsFiletimeToTime(props.GetCreationTime()),
	}
}

// MAPI property IDs read outside go-pst's generated message struct.
const (
	propIDHTML             uint16 = 0x1013 // PidTagHtml
	propIDInternetCodepage uint16 = 0x3FDE // PidTagInternetCodepage
)

// htmlBody returns the message's HTML body. Outlook usually stores it as
// binary in the message's code page, which go-pst leaves out of props.
func htmlBody(msg *pstlib.Message, props *properties.Message) string {
	if body := props.GetBodyHtml(); body != "" {
		return body
	}
	if msg.PropertyContext == nil {
		return ""
	}
	reader, err := msg.PropertyContext.GetPropertyReader(propIDHTML, msg.LocalDescriptors)
	if err != nil || reader.Property.Type != pstlib.PropertyTypeBinary || reader.HeapOnNodeReader == nil {
		return ""
	}
	data := make([]byte, reader.Size())
	if _, err := reader.ReadAt(data, 0); err != nil {
		return ""
	}
	var codepage int32
	if cp, err := msg.PropertyContext.GetPropertyReader(propIDInternetCodepage, msg.LocalDescriptors); err == nil {
		codepage, _ = cp.GetInteger32()
	}
	return decodeHTMLBody(data, codepage)
}

// decodeHTMLBody converts an HTML body from a Windows code page to UTF-8.
// Bodies with no usable code page go through charset detection.
func decodeHTMLBody(data []byte, codepage int32) string {
	name := pstlib.CodePageIdentifierToEncoding[int(codepage)]
	switch codepage {
	case 932:
		name = "shift_jis" // go-pst lists it as ISO-2022-JP
	case 1200: // go-pst lists neither UTF-16 code page
		name = "utf-16le"
	case 1201:
		name = "utf-16be"
	case 20127, 65001:
		name = "" // keep valid UTF-8 as is, detect anything else
	}
	if enc, err := htmlindex.Get(name); err == nil && enc != encoding.Replacement {
		if decoded, err := enc.NewDecoder().Bytes(data); err == nil {
			// Trim after decoding: a UTF-16 character can end in a zero byte.
			return string(bytes.TrimRight(decoded, "\x00"))
		}
	}
	return textutil.EnsureUTF8(string(bytes.TrimRight(data, "\x00")))
}

var errAttachmentTooLarge = errors.New("attachment exceeds size limit")

// limitWriter wraps an io.Writer and returns errAttachmentTooLarge once the
// remaining byte budget is exhausted.
type limitWriter struct {
	w         io.Writer
	remaining int64
}

func (lw *limitWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > lw.remaining {
		return 0, errAttachmentTooLarge
	}
	n, err := lw.w.Write(p)
	lw.remaining -= int64(n)
	return n, err
}

// noAttachments reports whether err from GetAttachmentIterator means the
// message has no attachments to read: either its has-attachments flag is
// unset, or the flag is set but its attachment table has no rows.
func noAttachments(err error) bool {
	return eris.Is(err, pstlib.ErrAttachmentsNotFound) ||
		eris.Is(err, pstlib.ErrTableContextNoRows)
}

// ErrAttachmentsOverLimit reports attachments left out because they would exceed the size limit.
var ErrAttachmentsOverLimit = errors.New("attachments exceed the size limit")

// ReadAttachments reads all attachments from a pstlib.Message into memory.
// Returns an empty slice (not an error) when there are no attachments,
// including a message flagged with attachments whose table has no rows.
// Individual attachment read errors are returned as a non-nil error.
// Attachments past maxBytes are left out, with the ones read and ErrAttachmentsOverLimit.
func ReadAttachments(msg *pstlib.Message, maxBytes int64) ([]AttachmentEntry, error) {
	iter, err := msg.GetAttachmentIterator()
	if noAttachments(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get attachment iterator: %w", err)
	}

	var attachments []AttachmentEntry
	var totalBytes int64

	for iter.Next() {
		att := iter.Value()

		filename := att.GetAttachLongFilename()
		if filename == "" {
			filename = att.GetAttachFilename()
		}

		mimeType := att.GetAttachMimeTag()
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}

		// Pre-check using the reported size when available; the bounded writer below
		// enforces the limit unconditionally, covering the size==0 case.
		if maxBytes > 0 {
			estimatedSize := int64(att.GetAttachSize())
			if estimatedSize > 0 && totalBytes+estimatedSize > maxBytes {
				return attachments, ErrAttachmentsOverLimit
			}
		}

		// Stream attachment content through a bounded writer so a corrupted or
		// malicious PST reporting size 0 cannot exhaust memory.
		var buf bytes.Buffer
		w := io.Writer(&buf)
		if maxBytes > 0 {
			w = &limitWriter{w: &buf, remaining: maxBytes - totalBytes}
		}
		written, err := att.WriteTo(w)
		if err != nil {
			// ErrAttachmentTooLarge means we hit the cap; stop reading further attachments.
			if errors.Is(err, errAttachmentTooLarge) {
				return attachments, ErrAttachmentsOverLimit
			}
			return nil, fmt.Errorf("read attachment %q: %w", filename, err)
		}
		totalBytes += written

		attachments = append(attachments, AttachmentEntry{
			Filename:  filename,
			MIMEType:  mimeType,
			ContentID: att.GetAttachContentId(),
			Size:      att.GetAttachSize(),
			Content:   buf.Bytes(),
		})
	}

	if err := iter.Err(); err != nil {
		return attachments, fmt.Errorf("attachment iterator: %w", err)
	}
	return attachments, nil
}

// isExchangeDN reports whether s looks like an Exchange Distinguished Name.
func isExchangeDN(s string) bool {
	return strings.HasPrefix(s, "/O=") || strings.HasPrefix(s, "/o=")
}

// extractCN extracts the last CN= component from an Exchange DN.
// E.g. "/O=CORP/OU=EXCHANGE/CN=RECIPIENTS/CN=JSMITH" → "JSMITH".
func extractCN(dn string) string {
	parts := strings.Split(dn, "/")
	for _, v := range slices.Backward(parts) {
		p := v
		if upper := strings.ToUpper(p); strings.HasPrefix(upper, "CN=") {
			return p[3:]
		}
	}
	return dn
}
