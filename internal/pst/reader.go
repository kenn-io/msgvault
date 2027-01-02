package pst

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/mail"
	"os"
	"path/filepath"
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

// decodeSubFolder decodes one subfolder table row, handling both Unicode
// (PtypString) and 32-bit ANSI (PtypString8) folder display names.
func decodeSubFolder(file *pstlib.File, table *pstlib.TableContext, row []pstlib.Property) (pstlib.Folder, error) {
	folder := pstlib.Folder{File: file}
	for _, property := range row {
		reader, err := table.GetPropertyReader(property)
		if eris.Is(err, pstlib.ErrPropertyNoData) {
			continue
		}
		if err != nil {
			return pstlib.Folder{}, fmt.Errorf("property reader: %w", err)
		}
		switch property.ID {
		case propIDDisplayName:
			folder.Name, err = readPropertyString(reader, 0)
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

// MessageIterator iterates messages in a PST folder while supporting both
// Unicode and 32-bit ANSI PST message class properties without go-pst's
// stdout logging on String8 properties.
type MessageIterator struct {
	file    *pstlib.File
	table   pstlib.TableContext
	index   int
	current *pstlib.Message
	err     error
}

// NewMessageIterator opens a message iterator for folder.
func NewMessageIterator(folder *pstlib.Folder) (*MessageIterator, error) {
	if folder.MessageCount == 0 || folder.Identifier.GetType() == pstlib.IdentifierTypeSearchFolder {
		return nil, pstlib.ErrMessagesNotFound
	}
	table, err := folder.GetMessageTableContext()
	if err != nil {
		return nil, fmt.Errorf("message table context: %w", err)
	}
	return &MessageIterator{file: folder.File, table: table}, nil
}

// Err returns the iteration error, if any.
func (it *MessageIterator) Err() error { return it.err }

// Value returns the current message.
func (it *MessageIterator) Value() *pstlib.Message { return it.current }

// Next advances to the next message in the folder.
func (it *MessageIterator) Next() bool {
	if it.index >= len(it.table.Properties) {
		return false
	}
	var current *pstlib.Message
	for _, prop := range it.table.Properties[it.index] {
		reader, err := it.table.GetPropertyReader(prop)
		if err != nil {
			it.err = fmt.Errorf("message table property reader: %w", err)
			return false
		}
		id, err := reader.GetInteger32()
		if err != nil {
			it.err = fmt.Errorf("message identifier: %w", err)
			return false
		}
		msg, err := openMessage(it.file, pstlib.Identifier(id))
		if err != nil {
			it.err = fmt.Errorf("open message %d: %w", id, err)
			return false
		}
		current = msg
	}
	it.index++
	it.current = current
	return true
}

func openMessage(file *pstlib.File, id pstlib.Identifier) (*pstlib.Message, error) {
	if id.GetType() != pstlib.IdentifierTypeNormalMessage {
		return nil, pstlib.ErrMessageIdentifierTypeInvalid
	}
	node, err := file.GetNodeBTreeNode(id)
	if err != nil {
		return nil, fmt.Errorf("node b-tree: %w", err)
	}
	dataNode, err := file.GetBlockBTreeNode(node.DataIdentifier)
	if err != nil {
		return nil, fmt.Errorf("block b-tree: %w", err)
	}
	heap, err := file.GetHeapOnNode(dataNode)
	if err != nil {
		return nil, fmt.Errorf("heap-on-node: %w", err)
	}
	locals, err := file.GetLocalDescriptors(node)
	if err != nil {
		return nil, fmt.Errorf("local descriptors: %w", err)
	}
	pc, err := file.GetPropertyContext(heap)
	if err != nil {
		return nil, fmt.Errorf("property context: %w", err)
	}
	return buildMessageFromPropertyContext(file, id, pc, locals)
}

func buildMessageFromPropertyContext(file *pstlib.File, id pstlib.Identifier, pc *pstlib.PropertyContext, locals []pstlib.LocalDescriptor) (*pstlib.Message, error) {
	class := readContextString(pc, locals, propIDMessageClass, codepageFromPC(pc, locals))
	if isNonEmailMessageClass(class) {
		return &pstlib.Message{
			File:             file,
			Identifier:       id,
			PropertyContext:  pc,
			LocalDescriptors: locals,
			Properties:       &properties.Appointment{},
		}, nil
	}
	props := &properties.Message{}
	if err := pc.Populate(props, locals); err != nil {
		return nil, fmt.Errorf("populate message properties: %w", err)
	}
	return &pstlib.Message{
		File:             file,
		Identifier:       id,
		PropertyContext:  pc,
		LocalDescriptors: locals,
		Properties:       props,
	}, nil
}

func isNonEmailMessageClass(class string) bool {
	lower := strings.ToLower(strings.TrimSpace(class))
	switch lower {
	case "ipm.appointment",
		"ipm.schedule.meeting",
		"ipm.schedule.meeting.request",
		"ipm.ole.class.{00061055-0000-0000-c000-000000000046}",
		"ipm.contact",
		"ipm.abchperson",
		"ipm.task",
		"ipm.activity",
		"ipm.post.rss",
		"ipm.distlist",
		"ipm.stickynote":
		return true
	}
	for _, prefix := range []string{
		"ipm.appointment.",
		"ipm.contact.",
		"ipm.task.",
		"ipm.activity.",
		"ipm.distlist.",
		"ipm.stickynote.",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// ErrNotEmail reports a PST item that is not an email message (for example, a
// calendar entry, contact, or task).
var ErrNotEmail = errors.New("not an email message")

// ExtractMessage extracts email properties from a pstlib.Message.
// Returns (nil, ErrNotEmail) if the item is not an email.
// When maxBodyBytes > 0, binary and ANSI body reads are size-checked before
// allocation and combined body bytes are bounded by maxBodyBytes. Metadata
// fields are populated before reading bodies so callers can report omissions
// on error.
func ExtractMessage(msg *pstlib.Message, folderPath string, maxBodyBytes int64) (*MessageEntry, error) {
	props, ok := msg.Properties.(*properties.Message)
	if !ok {
		return nil, ErrNotEmail
	}

	cp := messageCodepage(msg)
	if msg.PropertyContext != nil {
		if class := readContextString(msg.PropertyContext, msg.LocalDescriptors, propIDMessageClass, cp); isNonEmailMessageClass(class) {
			return nil, ErrNotEmail
		}
	}

	strProp := func(hydrated string, propID uint16) string {
		if hydrated != "" {
			return hydrated
		}
		return readContextString8(msg.PropertyContext, msg.LocalDescriptors, propID, cp)
	}

	subject := strProp(props.GetSubject(), propIDSubject)
	if subject == "" {
		subject = strProp(props.GetNormalizedSubject(), propIDNormalizedSubject)
	}
	if subject == "" {
		subject = props.GetInternetSubject()
	}

	senderEmail := strProp(props.GetSenderEmailAddress(), propIDSenderEmailAddress)
	// Exchange Distinguished Names start with /O= — try to resolve to SMTP.
	if isExchangeDN(senderEmail) {
		if smtp := strProp(props.GetSmtpAddress(), propIDSmtpAddress); smtp != "" {
			senderEmail = smtp
		} else {
			senderEmail = extractCN(senderEmail)
		}
	}

	entry := &MessageEntry{
		EntryID:           fmt.Sprintf("%d", msg.Identifier),
		FolderPath:        folderPath,
		Subject:           cleanSubject(subject),
		TransportHeaders:  strProp(props.GetTransportMessageHeaders(), propIDTransportMessageHeaders),
		SenderName:        strProp(props.GetSenderName(), propIDSenderName),
		SenderEmail:       senderEmail,
		SenderAddressType: strProp(props.GetSenderAddressType(), propIDSenderAddressType),
		DisplayTo:         strProp(props.GetDisplayTo(), propIDDisplayTo),
		DisplayCc:         strProp(props.GetDisplayCc(), propIDDisplayCc),
		DisplayBcc:        strProp(props.GetDisplayBcc(), propIDDisplayBcc),
		MessageID:         strProp(props.GetInternetMessageId(), propIDInternetMessageID),
		InReplyTo:         strProp(props.GetInReplyToId(), propIDInReplyToID),
		References:        strProp(props.GetInternetReferences(), propIDInternetReferences),
		SentAt:            unixNanoToTime(props.GetClientSubmitTime()),
		ReceivedAt:        unixNanoToTime(props.GetMessageDeliveryTime()),
		CreationTime:      unixNanoToTime(props.GetCreationTime()),
	}

	if entry.TransportHeaders == "" {
		if err := readRecipients(msg, entry, cp); err != nil {
			slog.Warn("using PST display names after recipient table read failed", "entry_id", entry.EntryID, "error", err)
		}
	}

	bodyText, err := readBodyText(msg, props.GetBody(), cp, maxBodyBytes)
	if err != nil {
		return entry, err
	}
	entry.BodyText = bodyText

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

func readRecipients(msg *pstlib.Message, entry *MessageEntry, codepage int32) (err error) {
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
		kind, addr, err := readRecipientRow(&table, row, locals, codepage)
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

func readRecipientRow(table *pstlib.TableContext, row []pstlib.Property, locals []pstlib.LocalDescriptor, codepage int32) (int32, mail.Address, error) {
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
		switch prop.ID {
		case recipientType:
			kind, err = reader.GetInteger32()
		default:
			fields[prop.ID], err = readPropertyString(reader, codepage)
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
	return eris.Is(err, pstlib.ErrTableContextNoRows) || eris.Is(err, pstlib.ErrPropertyNotFound)
}

// ErrAttachmentsOverLimit reports attachments left out because they would exceed the size limit.
var ErrAttachmentsOverLimit = errors.New("attachments exceed the size limit")

const maxEmbeddedMessageDepth = 10

type attachmentSource struct {
	props       *properties.Attachment
	data        io.WriterTo
	filename    string
	displayName string
	pathname    string
	mimeType    string
	contentID   string
	isObject    bool
	openEmbed   func() (*pstlib.Message, error)
}

// ReadAttachments reads all attachments from a pstlib.Message into memory.
// Returns an empty slice (not an error) when there are no attachments,
// including a message flagged with attachments whose table has no rows.
// Individual attachment read errors are returned as a non-nil error.
// Attachments past maxBytes are left out, with the ones read and ErrAttachmentsOverLimit.
func ReadAttachments(msg *pstlib.Message, maxBytes int64) ([]AttachmentEntry, error) {
	return readAttachmentsDepth(msg, maxBytes, 0)
}

func readAttachmentsDepth(msg *pstlib.Message, maxBytes int64, depth int) ([]AttachmentEntry, error) {
	count, err := msg.GetAttachmentCount()
	if noAttachments(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get attachment count: %w", err)
	}
	cp := messageCodepage(msg)
	return collectAttachmentSources(count, func(i int) (attachmentSource, error) {
		att, err := msg.GetAttachment(i)
		if err != nil {
			return attachmentSource{}, err //nolint:wrapcheck // collectAttachmentSources wraps the error with the attachment index.
		}
		return newAttachmentSource(msg.File, att, cp), nil
	}, maxBytes, depth)
}

func newAttachmentSource(file *pstlib.File, att *pstlib.Attachment, codepage int32) attachmentSource {
	strProp := func(hydrated string, propID uint16) string {
		if hydrated != "" {
			return hydrated
		}
		return readContextString8(att.PropertyContext, att.LocalDescriptors, propID, codepage)
	}
	isObject := false
	if att.PropertyContext != nil {
		if prop, err := att.PropertyContext.GetPropertyByID(propIDAttachDataObject); err == nil && prop.Type == pstlib.PropertyTypeObject {
			isObject = true
		}
	}
	return attachmentSource{
		props:       &att.Attachment,
		data:        att,
		filename:    cmp.Or(strProp(att.GetAttachLongFilename(), propIDAttachLongFilename), strProp(att.GetAttachFilename(), propIDAttachFilename)),
		displayName: readContextString(att.PropertyContext, att.LocalDescriptors, propIDDisplayName, codepage),
		pathname:    cmp.Or(strProp(att.GetAttachLongPathname(), propIDAttachLongPathname), strProp(att.GetAttachPathname(), propIDAttachPathname)),
		mimeType:    strProp(att.GetAttachMimeTag(), propIDAttachMimeTag),
		contentID:   strProp(att.GetAttachContentId(), propIDAttachContentID),
		isObject:    isObject,
		openEmbed: func() (*pstlib.Message, error) {
			return openEmbeddedMessage(file, att)
		},
	}
}

func collectAttachments(count int, get func(int) (*properties.Attachment, io.WriterTo, error), maxBytes int64) ([]AttachmentEntry, error) {
	return collectAttachmentSources(count, func(i int) (attachmentSource, error) {
		att, data, err := get(i)
		if err != nil {
			return attachmentSource{}, err
		}
		return attachmentSource{
			props:     att,
			data:      data,
			filename:  cmp.Or(att.GetAttachLongFilename(), att.GetAttachFilename()),
			pathname:  cmp.Or(att.GetAttachLongPathname(), att.GetAttachPathname()),
			mimeType:  att.GetAttachMimeTag(),
			contentID: att.GetAttachContentId(),
		}, nil
	}, maxBytes, 0)
}

func collectAttachmentSources(count int, get func(int) (attachmentSource, error), maxBytes int64, depth int) ([]AttachmentEntry, error) {
	var failures []error
	var attachments []AttachmentEntry
	var totalBytes int64
	for i := range count {
		src, err := get(i)
		if err != nil {
			failures = append(failures, fmt.Errorf("get attachment %d: %w", i, err))
			continue
		}
		att := src.props
		filename := src.filename

		switch att.GetAttachMethod() {
		case 2, 4, 7: // By reference, by reference only, or web reference.
			path := src.pathname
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

		case 5: // Embedded MAPI message (afEmbeddedMessage).
			var remaining int64
			if maxBytes > 0 {
				remaining = maxBytes - totalBytes
				if remaining <= 0 {
					return attachments, errors.Join(append(failures, ErrAttachmentsOverLimit)...)
				}
			}
			entry, nestedErr, err := buildEmbeddedMessageAttachment(src, remaining, depth)
			if err != nil {
				if nestedErr != nil {
					failures = append(failures, fmt.Errorf("embedded message attachment %d: %w", i, nestedErr))
				}
				if errors.Is(err, errAttachmentTooLarge) {
					return attachments, errors.Join(append(failures, ErrAttachmentsOverLimit)...)
				}
				failures = append(failures, fmt.Errorf("read embedded message attachment %d: %w", i, err))
				continue
			}
			if nestedErr != nil {
				failures = append(failures, fmt.Errorf("embedded message attachment %q: %w", entry.Filename, nestedErr))
			}
			totalBytes += int64(len(entry.Content))
			attachments = append(attachments, entry)
			continue

		case 6: // Embedded OLE storage object (afOle).
			failures = append(failures, fmt.Errorf("read attachment %d (%q): unsupported embedded OLE object", i, cmp.Or(filename, src.displayName)))
			continue
		}

		if src.isObject {
			failures = append(failures, fmt.Errorf("read attachment %d (%q): unsupported object attachment", i, cmp.Or(filename, src.displayName)))
			continue
		}

		mimeType := src.mimeType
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
		written, err := src.data.WriteTo(w)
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
			ContentID: src.contentID,
			Size:      att.GetAttachSize(),
			Content:   buf.Bytes(),
		})
	}

	return attachments, errors.Join(failures...)
}

func buildEmbeddedMessageAttachment(src attachmentSource, maxBytes int64, depth int) (AttachmentEntry, error, error) {
	if depth >= maxEmbeddedMessageDepth {
		return AttachmentEntry{}, nil, fmt.Errorf("embedded message exceeds maximum nesting depth (%d)", maxEmbeddedMessageDepth)
	}
	if src.openEmbed == nil {
		return AttachmentEntry{}, nil, errors.New("embedded message reader unavailable")
	}
	embeddedMsg, err := src.openEmbed()
	if err != nil {
		return AttachmentEntry{}, nil, err
	}
	embeddedEntry, err := ExtractMessage(embeddedMsg, "", maxBytes)
	if errors.Is(err, ErrNotEmail) {
		return AttachmentEntry{}, nil, errors.New("embedded item is not an email message")
	}
	if errors.Is(err, ErrBodyTooLarge) {
		return AttachmentEntry{}, nil, errAttachmentTooLarge
	}
	if err != nil {
		return AttachmentEntry{}, nil, err
	}

	var nestedAtts []AttachmentEntry
	var nestedErr error
	if embeddedMsg.PropertyContext != nil {
		nestedLimit := maxBytes
		if maxBytes > 0 {
			bodyBytes := int64(len(embeddedEntry.BodyText)) + int64(len(embeddedEntry.BodyHTML))
			nestedLimit = maxBytes - bodyBytes
			if nestedLimit <= 0 {
				count, countErr := embeddedMsg.GetAttachmentCount()
				if countErr == nil && count > 0 {
					return AttachmentEntry{}, nil, errAttachmentTooLarge
				}
				nestedLimit = -1 // Skip reading attachments; body already fills budget.
			}
		}
		if nestedLimit >= 0 {
			nestedAtts, nestedErr = readAttachmentsDepth(embeddedMsg, nestedLimit, depth+1)
			if errors.Is(nestedErr, ErrAttachmentsOverLimit) {
				return AttachmentEntry{}, errors.Join(nonLimitAttachmentErrors(nestedErr)...), errAttachmentTooLarge
			}
		}
	}

	raw, err := BuildRFC5322(embeddedEntry, nestedAtts)
	if err != nil {
		return AttachmentEntry{}, nestedErr, fmt.Errorf("build embedded RFC5322: %w", err)
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return AttachmentEntry{}, nestedErr, errAttachmentTooLarge
	}
	name := embeddedMessageFilename(src.filename, src.displayName, embeddedEntry.Subject)
	size := int32(min(len(raw), math.MaxInt32)) // #nosec G115 -- Bounded to math.MaxInt32 to match PST's int32 size metadata.
	return AttachmentEntry{
		Filename:  name,
		MIMEType:  "message/rfc822",
		ContentID: src.contentID,
		Size:      size,
		Content:   raw,
	}, nestedErr, nil
}

func nonLimitAttachmentErrors(err error) []error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, sub := range joined.Unwrap() {
			out = append(out, nonLimitAttachmentErrors(sub)...)
		}
		return out
	}
	if errors.Is(err, ErrAttachmentsOverLimit) {
		return nil
	}
	return []error{err}
}

// openEmbeddedMessage follows the 8-byte PtypObject subnode reference stored in
// PidTagAttachDataObject (0x3701) for AttachMethod == 5 ([MS-PST] 2.4.6.2).
func openEmbeddedMessage(file *pstlib.File, att *pstlib.Attachment) (msg *pstlib.Message, err error) {
	defer func() {
		if r := recover(); r != nil {
			msg = nil
			err = fmt.Errorf("open embedded message: %v", r)
		}
	}()
	if file == nil || att == nil || att.PropertyContext == nil {
		return nil, errors.New("missing embedded message property context")
	}
	reader, err := att.PropertyContext.GetPropertyReader(propIDAttachDataObject, att.LocalDescriptors)
	if err != nil {
		return nil, fmt.Errorf("read attach data object: %w", err)
	}
	if reader.HeapOnNodeReader == nil {
		return nil, errors.New("attach data object missing heap-on-node reader")
	}
	if reader.Size() < 4 {
		return nil, fmt.Errorf("attach data object too short (%d bytes)", reader.Size())
	}
	var obj [4]byte
	if _, err := reader.ReadAt(obj[:], 0); err != nil {
		return nil, fmt.Errorf("read attach data object nid: %w", err)
	}
	nid := pstlib.Identifier(binary.LittleEndian.Uint32(obj[:]))
	desc, err := pstlib.FindLocalDescriptor(nid, att.LocalDescriptors)
	if err != nil {
		return nil, fmt.Errorf("find embedded message descriptor %d: %w", nid, err)
	}
	heap, err := file.GetHeapOnNodeFromLocalDescriptor(desc)
	if err != nil {
		return nil, fmt.Errorf("open embedded message heap: %w", err)
	}
	locals, err := file.GetLocalDescriptorsFromIdentifier(desc.LocalDescriptorsIdentifier)
	if err != nil {
		return nil, fmt.Errorf("read embedded message descriptors: %w", err)
	}
	pc, err := file.GetPropertyContext(heap)
	if err != nil {
		return nil, fmt.Errorf("read embedded message property context: %w", err)
	}
	return buildMessageFromPropertyContext(file, nid, pc, locals)
}

func embeddedMessageFilename(filename, displayName, subject string) string {
	name := sanitizeFilename(filename)
	if name == "" {
		name = sanitizeSubjectFilename(displayName)
	}
	if name == "" {
		name = sanitizeSubjectFilename(subject)
	}
	if name == "" {
		name = "attached-message"
	}
	if !strings.EqualFold(filepath.Ext(name), ".eml") {
		name += ".eml"
	}
	return name
}

func sanitizeSubjectFilename(s string) string {
	var b strings.Builder
	runes := 0
	for _, r := range s {
		switch {
		case r == '\r' || r == '\n' || r == '\t':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			continue
		case strings.ContainsRune(`/\:*?"<>|`, r):
			b.WriteByte('-')
		default:
			b.WriteRune(r)
		}
		runes++
		if runes >= 120 {
			break
		}
	}
	name := strings.Trim(strings.TrimSpace(b.String()), ".")
	return sanitizeFilename(name)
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
