package pst

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	charsets "github.com/emersion/go-message/charset"
	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/rotisserie/eris"
	"golang.org/x/text/encoding"
)

func init() {
	// Register extended charsets so go-pst can decode non-UTF-8 encoded PST files.
	pstlib.ExtendCharsets(func(name string, enc encoding.Encoding) {
		charsets.RegisterEncoding(name, enc)
	})
}

// unixNanoToTime converts a go-pst date property to time.Time. go-pst already
// converts the stored FILETIME to Unix nanoseconds. Returns zero time for zero
// or negative input.
func unixNanoToTime(ns int64) time.Time {
	if ns <= 0 {
		return time.Time{}
	}
	return time.Unix(0, ns).UTC()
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

	to, cc, bcc []mail.Address

	// DisplayTo/Cc/Bcc are semicolon-separated display names from MAPI.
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

// ErrNotEmail reports a PST item that is not an email message (for example, a
// calendar entry, contact, or task).
var ErrNotEmail = errors.New("not an email message")

// ExtractMessage extracts email properties from a pstlib.Message.
// Returns (nil, ErrNotEmail) if the item is not an email.
// When maxBodyBytes > 0, binary HTML reads are size-checked before allocation
// and combined body bytes are bounded by maxBodyBytes. Metadata fields are
// populated before reading HTML so callers can report omissions on error.
func ExtractMessage(msg *pstlib.Message, folderPath string, maxBodyBytes int64) (*MessageEntry, error) {
	props, ok := msg.Properties.(*properties.Message)
	if !ok {
		return nil, ErrNotEmail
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

	entry := &MessageEntry{
		EntryID:           fmt.Sprintf("%d", msg.Identifier),
		FolderPath:        folderPath,
		Subject:           cleanSubject(subject),
		TransportHeaders:  props.GetTransportMessageHeaders(),
		BodyText:          props.GetBody(),
		SenderName:        props.GetSenderName(),
		SenderEmail:       senderEmail,
		SenderAddressType: props.GetSenderAddressType(),
		DisplayTo:         props.GetDisplayTo(),
		DisplayCc:         props.GetDisplayCc(),
		DisplayBcc:        props.GetDisplayBcc(),
		MessageID:         props.GetInternetMessageId(),
		InReplyTo:         props.GetInReplyToId(),
		References:        props.GetInternetReferences(),
		SentAt:            unixNanoToTime(props.GetClientSubmitTime()),
		ReceivedAt:        unixNanoToTime(props.GetMessageDeliveryTime()),
		CreationTime:      unixNanoToTime(props.GetCreationTime()),
	}

	if entry.TransportHeaders == "" {
		if err := readRecipients(msg, entry); err != nil {
			slog.Warn("using PST display names after recipient table read failed", "entry_id", entry.EntryID, "error", err)
		}
	}

	bodyHTML, err := readHTMLBody(msg, props.GetBodyHtml(), maxBodyBytes)
	if err != nil {
		return entry, err
	}
	if maxBodyBytes > 0 && int64(len(entry.BodyText))+int64(len(bodyHTML)) > maxBodyBytes {
		return entry, ErrBodyTooLarge
	}
	entry.BodyHTML = bodyHTML
	return entry, nil
}

const recipientType, displayName, smtpAddress, emailAddress = 0x0C15, 0x3001, 0x39FE, 0x3003

func readRecipients(msg *pstlib.Message, entry *MessageEntry) (err error) {
	// go-pst can panic on malformed heap offsets. Leave the display lists intact.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("read recipient table: %v", r)
		}
	}()
	descriptor, err := pstlib.FindLocalDescriptor(0x692, msg.LocalDescriptors)
	if eris.Is(err, pstlib.ErrLocalDescriptorNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("find recipient table: %w", err)
	}
	heap, err := msg.File.GetHeapOnNodeFromLocalDescriptor(descriptor)
	if err != nil {
		return fmt.Errorf("open recipient heap: %w", err)
	}
	locals, err := msg.File.GetLocalDescriptorsFromIdentifier(descriptor.LocalDescriptorsIdentifier)
	if err != nil {
		return fmt.Errorf("read recipient descriptors: %w", err)
	}
	table, err := msg.File.GetTableContext(heap, locals, recipientType, displayName, smtpAddress, emailAddress)
	if eris.Is(err, pstlib.ErrTableContextNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read recipient table: %w", err)
	}
	var lists [4][]mail.Address // MAPI recipient types: 1 To, 2 Cc, 3 Bcc.
	for _, row := range table.Properties {
		kind, addr, err := readRecipientRow(&table, row, locals)
		if err != nil {
			return err
		}
		if kind >= 1 && kind <= 3 {
			lists[kind] = append(lists[kind], addr)
		}
	}
	entry.to, entry.cc, entry.bcc = lists[1], lists[2], lists[3]
	return nil
}

func readRecipientRow(table *pstlib.TableContext, row []pstlib.Property, locals []pstlib.LocalDescriptor) (int32, mail.Address, error) {
	var kind int32
	fields := make(map[uint16]string, 3)
	for _, prop := range row {
		reader, err := table.GetPropertyReader(prop, locals...)
		if eris.Is(err, pstlib.ErrPropertyNoData) {
			continue
		}
		if err != nil {
			return 0, mail.Address{}, fmt.Errorf("open recipient property %#x: %w", prop.ID, err)
		}
		switch {
		case prop.ID == recipientType:
			kind, err = reader.GetInteger32()
		case prop.Type == pstlib.PropertyTypeString8:
			fields[prop.ID], err = reader.GetString8(65001)
		default:
			fields[prop.ID], err = reader.GetString()
		}
		if err != nil && !eris.Is(err, pstlib.ErrPropertyTypeMismatch) {
			return 0, mail.Address{}, fmt.Errorf("read recipient property %#x: %w", prop.ID, err)
		}
	}
	kind &= 0x0FFFFFFF // Ignore resend flags in the high bits.
	return kind, mail.Address{Name: strings.TrimSpace(fields[displayName]), Address: recipientAddress(fields[smtpAddress], fields[emailAddress])}, nil
}

func recipientAddress(smtp, other string) string {
	for _, value := range []string{smtp, other} {
		value = unquoteBareAddress(strings.TrimSpace(value))
		if addr, err := mail.ParseAddress(value); err == nil && !isExchangeDN(addr.Address) {
			return addr.Address
		}
	}
	return ""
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

func noAttachments(err error) bool {
	return eris.Is(err, pstlib.ErrTableContextNoRows)
}

// ErrAttachmentsOverLimit reports attachments left out because they would exceed the size limit.
var ErrAttachmentsOverLimit = errors.New("attachments exceed the size limit")

// ReadAttachments reads all attachments from a pstlib.Message into memory.
// Returns an empty slice (not an error) when there are no attachments,
// including a message flagged with attachments whose table has no rows.
// Individual attachment read errors are returned as a non-nil error.
// Attachments past maxBytes are left out, with the ones read and ErrAttachmentsOverLimit.
func ReadAttachments(msg *pstlib.Message, maxBytes int64) ([]AttachmentEntry, error) {
	count, err := msg.GetAttachmentCount()
	if noAttachments(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get attachment count: %w", err)
	}
	return collectAttachments(count, func(i int) (*properties.Attachment, io.WriterTo, error) {
		att, err := msg.GetAttachment(i)
		if err != nil {
			return nil, nil, err //nolint:wrapcheck // collectAttachments wraps the error with the attachment index.
		}
		return &att.Attachment, att, nil
	}, maxBytes)
}

func collectAttachments(count int, get func(int) (*properties.Attachment, io.WriterTo, error), maxBytes int64) ([]AttachmentEntry, error) {
	var failures []error
	var attachments []AttachmentEntry
	var totalBytes int64
	for i := range count {
		att, data, err := get(i)
		if err != nil {
			failures = append(failures, fmt.Errorf("get attachment %d: %w", i, err))
			continue
		}
		filename := att.GetAttachLongFilename()
		if filename == "" {
			filename = att.GetAttachFilename()
		}

		switch att.GetAttachMethod() {
		case 2, 4, 7: // By reference, by reference only, or web reference.
			path := att.GetAttachLongPathname()
			if path == "" {
				path = att.GetAttachPathname()
			}
			if filename == "" {
				filename = "attachment"
			}
			if path == "" {
				path = "No address was stored for this attachment.\n"
			}
			totalBytes += int64(len(path))
			if maxBytes > 0 && totalBytes > maxBytes {
				return attachments, errors.Join(append(failures, ErrAttachmentsOverLimit)...)
			}
			attachments = append(attachments, AttachmentEntry{
				Filename: filename + ".link.txt",
				MIMEType: "text/plain",
				Content:  []byte(path),
				Size:     int32(len(path)), // #nosec G115 -- Match PST's int32 size metadata; the limit uses the full byte count above.
			})
			continue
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
				return attachments, errors.Join(append(failures, ErrAttachmentsOverLimit)...)
			}
		}

		// Stream attachment content through a bounded writer so a corrupted or
		// malicious PST reporting size 0 cannot exhaust memory.
		var buf bytes.Buffer
		w := io.Writer(&buf)
		if maxBytes > 0 {
			w = &limitWriter{w: &buf, remaining: maxBytes - totalBytes}
		}
		written, err := data.WriteTo(w)
		if err != nil {
			// ErrAttachmentTooLarge means we hit the cap; stop reading further attachments.
			if errors.Is(err, errAttachmentTooLarge) {
				return attachments, errors.Join(append(failures, ErrAttachmentsOverLimit)...)
			}
			failures = append(failures, fmt.Errorf("read attachment %q: %w", filename, err))
			continue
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

	return attachments, errors.Join(failures...)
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

// Outlook prefixes some subjects with U+0001 and the reply prefix length.
func cleanSubject(subject string) string {
	if rest, ok := strings.CutPrefix(subject, "\x01"); ok {
		_, size := utf8.DecodeRuneInString(rest)
		return rest[size:]
	}
	return subject
}
