package imazingcsv

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/textutil"
	"golang.org/x/text/encoding"
	"golang.org/x/text/transform"
)

var requiredHeaders = []string{"chat session", "message date", "service", "type"}

var supportedDelimiters = []rune{',', '\t', ';'}

// Discover resolves an iMazing export root or a directory containing CSV files.
func Discover(path string) (Layout, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return Layout{}, fmt.Errorf("resolve export directory: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Layout{}, fmt.Errorf("inspect export directory %s: %w", abs, err)
	}
	if !info.IsDir() {
		return Layout{}, fmt.Errorf("iMazing export path %s is not a directory", abs)
	}

	root := filepath.Dir(abs)
	csvDir := abs
	if childInfo, childErr := os.Stat(filepath.Join(abs, "csv")); childErr == nil && childInfo.IsDir() {
		root = abs
		csvDir = filepath.Join(abs, "csv")
	}
	entries, err := os.ReadDir(csvDir)
	if err != nil {
		return Layout{}, fmt.Errorf("read CSV directory %s: %w", csvDir, err)
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), "._") || !strings.EqualFold(filepath.Ext(entry.Name()), ".csv") {
			continue
		}
		files = append(files, filepath.Join(csvDir, entry.Name()))
	}
	sort.Slice(files, func(i, j int) bool {
		left := strings.ToLower(filepath.Base(files[i]))
		right := strings.ToLower(filepath.Base(files[j]))
		if left == right {
			return files[i] < files[j]
		}
		return left < right
	})
	if len(files) == 0 {
		return Layout{}, fmt.Errorf("no CSV files found in %s", csvDir)
	}
	// A CSV without iMazing's columns is an attachment or a damaged chat.
	// ParseFiles tells them apart.
	var messageFiles, otherCSVs, adjacent []string
	for _, file := range files {
		if _, err := detectDelimiter(file); err != nil {
			otherCSVs = append(otherCSVs, filepath.Base(file))
		} else {
			messageFiles = append(messageFiles, file)
		}
	}
	sort.Strings(otherCSVs)
	for _, entry := range entries {
		if entry.Type().IsRegular() && (!strings.EqualFold(filepath.Ext(entry.Name()), ".csv") ||
			slices.Contains(otherCSVs, entry.Name())) {
			adjacent = append(adjacent, entry.Name())
		}
	}
	sort.Strings(adjacent)
	return Layout{
		Root:           root,
		CSVDir:         csvDir,
		AttachmentsDir: filepath.Join(root, "attachments"),
		CSVFiles:       messageFiles,
		OtherCSVs:      otherCSVs,
		CSVDirFiles:    adjacent,
	}, nil
}

// ParseFiles parses all discovered files in deterministic order.
func ParseFiles(ctx context.Context, layout Layout, timezone string) ([]Row, error) {
	loc, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", timezone, err)
	}
	var rows []Row
	for _, path := range layout.CSVFiles {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parsed, err := parseFile(ctx, path, loc)
		if err != nil {
			return nil, err
		}
		rows = append(rows, parsed...)
	}
	if err := checkAttachedChats(layout, rows); err != nil {
		return nil, err
	}
	if len(layout.OtherCSVs) == 0 {
		return rows, nil
	}
	// A CSV that no message has as an attachment is a damaged chat.
	attached := make(map[string]bool)
	oneChat := !slices.ContainsFunc(rows, func(row Row) bool { return row.ChatSession != rows[0].ChatSession })
	for _, row := range rows {
		if row.Attachment == "" {
			continue
		}
		attached[row.Attachment] = true
		for _, name := range datedFiles(layout.OtherCSVs, row, oneChat) {
			attached[name] = true
		}
	}
	for _, name := range layout.OtherCSVs {
		if attached[name] {
			continue
		}
		if _, err := detectDelimiter(filepath.Join(layout.CSVDir, name)); err != nil {
			return nil, err
		}
	}
	return rows, nil
}

// checkAttachedChats refuses a chat CSV that a message in another file has as
// its attachment. Importing it would archive a chat export that someone sent as
// if it were the owner's own chat.
func checkAttachedChats(layout Layout, rows []Row) error {
	names := make([]string, 0, len(layout.CSVFiles))
	for _, file := range layout.CSVFiles {
		names = append(names, filepath.Base(file))
	}
	slices.Sort(names)
	var index *attachmentIndex
	for _, row := range rows {
		if row.Attachment == "" {
			continue
		}
		// This only stops the import, so a dated name counts with any chat label.
		matches := datedFilesWithLabel(names, row, func(string) bool { return true })
		if _, exact := slices.BinarySearch(names, row.Attachment); exact {
			matches = append(matches, row.Attachment)
		}
		for _, name := range matches {
			if name == row.File {
				continue
			}
			if index == nil {
				var err error
				if index, err = newAttachmentIndex(layout.AttachmentsDir); err != nil {
					return err
				}
			}
			// With the attachment stored there, the CSV is a chat of its own.
			if _, found, err := index.resolve(row.Attachment); err == nil && found {
				continue
			}
			return fmt.Errorf("%s is a chat export, but %s record %d has it as an attachment: move it to %s to import it as an attachment",
				name, row.File, row.Record, filepath.Join(layout.AttachmentsDir, row.Attachment))
		}
	}
	return nil
}

func parseFile(ctx context.Context, path string, loc *time.Location) ([]Row, error) {
	delimiter, err := detectDelimiter(path)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = file.Close() }()

	reader := csv.NewReader(textutil.WithoutUTF8BOM(transform.NewReader(file, encoding.UTF8Validator)))
	reader.Comma = delimiter
	reader.FieldsPerRecord = -1
	header, err := reader.Read()
	if err != nil {
		return nil, fmt.Errorf("parse %s record 1: %w", filepath.Base(path), err)
	}
	indexes, originals, err := validateHeader(header)
	if err != nil {
		return nil, fmt.Errorf("parse %s record 1: %w", filepath.Base(path), err)
	}
	reader.FieldsPerRecord = len(header)

	var rows []Row
	for record := 2; ; record++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		values, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("parse %s record %d: %w", filepath.Base(path), record, readErr)
		}
		row, rowErr := normalizeRow(values, indexes, originals, filepath.Base(path), record, loc)
		if rowErr != nil {
			return nil, fmt.Errorf("parse %s record %d: %w", filepath.Base(path), record, rowErr)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func detectDelimiter(path string) (rune, error) {
	for _, delimiter := range supportedDelimiters {
		file, err := os.Open(path)
		if err != nil {
			return 0, fmt.Errorf("open %s: %w", filepath.Base(path), err)
		}
		reader := csv.NewReader(textutil.WithoutUTF8BOM(transform.NewReader(file, encoding.UTF8Validator)))
		reader.Comma = delimiter
		reader.FieldsPerRecord = -1
		header, readErr := reader.Read()
		_ = file.Close()
		if readErr != nil {
			if errors.Is(readErr, encoding.ErrInvalidUTF8) {
				return 0, fmt.Errorf("parse %s record 1: %w", filepath.Base(path), readErr)
			}
			continue
		}
		if hasRequiredHeaders(header) {
			return delimiter, nil
		}
	}
	return 0, fmt.Errorf("parse %s record 1: required columns Chat Session, Message Date, Service, and Type were not found", filepath.Base(path))
}

func hasRequiredHeaders(header []string) bool {
	present := make(map[string]bool, len(header))
	for _, value := range header {
		present[normalizeHeader(value)] = true
	}
	for _, required := range requiredHeaders {
		if !present[required] {
			return false
		}
	}
	return true
}

func validateHeader(header []string) (map[string]int, []string, error) {
	indexes := make(map[string]int, len(header))
	originals := make([]string, len(header))
	for i, value := range header {
		original := strings.TrimSpace(value)
		normalized := normalizeHeader(value)
		if _, exists := indexes[normalized]; exists {
			return nil, nil, fmt.Errorf("duplicate header %q", original)
		}
		indexes[normalized] = i
		originals[i] = original
	}
	for _, required := range requiredHeaders {
		if _, ok := indexes[required]; !ok {
			return nil, nil, fmt.Errorf("required column %q is missing", required)
		}
	}
	return indexes, originals, nil
}

func normalizeHeader(value string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimPrefix(value, "\ufeff")))
}

// Whitespace alone supplies no evidence. Preserve all other text verbatim.
func nonBlankText(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return text
}

func normalizeRow(values []string, indexes map[string]int, originals []string, file string, record int, loc *time.Location) (Row, error) {
	raw := make(map[string]string, len(values))
	for i, value := range values {
		raw[originals[i]] = value
	}
	value := func(name string) string {
		index, ok := indexes[name]
		if !ok {
			return ""
		}
		return strings.TrimSpace(values[index])
	}
	rawValue := func(name string) string {
		index, ok := indexes[name]
		if !ok {
			return ""
		}
		return values[index]
	}

	chatSession := value("chat session")
	if chatSession == "" {
		return Row{}, errors.New("chat session is empty")
	}
	messageDate := value("message date")
	sentAt, err := parseMessageTime(messageDate, loc)
	if err != nil {
		return Row{}, fmt.Errorf("invalid message date %q: %w", messageDate, err)
	}
	direction, err := parseDirection(value("type"))
	if err != nil {
		return Row{}, err
	}
	service, err := normalizeService(value("service"))
	if err != nil {
		return Row{}, err
	}
	deliveredTime, hasDeliveredTime, err := parseOptionalTime(value("delivered date"), loc)
	if err != nil {
		return Row{}, fmt.Errorf("invalid delivered date %q: %w", value("delivered date"), err)
	}
	readTime, hasReadTime, err := parseOptionalTime(value("read date"), loc)
	if err != nil {
		return Row{}, fmt.Errorf("invalid read date %q: %w", value("read date"), err)
	}
	var deliveredAt, readAt *time.Time
	if hasDeliveredTime {
		deliveredAt = &deliveredTime
	}
	if hasReadTime {
		readAt = &readTime
	}
	// Only a valid Edited Date is evidence. Keep unrecognized values and
	// Deleted Date in Raw without inferring a change in message state.
	_, edited, _ := parseOptionalTime(value("edited date"), loc)

	return Row{
		ChatSession:    chatSession,
		MessageDate:    messageDate,
		DeliveredDate:  value("delivered date"),
		ReadDate:       value("read date"),
		Service:        service,
		SenderID:       value("sender id"),
		SenderName:     value("sender name"),
		Status:         value("status"),
		ReplyingTo:     rawValue("replying to"),
		Subject:        rawValue("subject"),
		Text:           rawValue("text"),
		Edited:         edited,
		Attachment:     value("attachment"),
		AttachmentType: value("attachment type"),
		Direction:      direction,
		SentAt:         sentAt,
		DeliveredAt:    deliveredAt,
		ReadAt:         readAt,
		Raw:            raw,
		File:           file,
		Record:         record,
	}, nil
}

func parseDirection(value string) (Direction, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "incoming":
		return DirectionIncoming, nil
	case "outgoing":
		return DirectionOutgoing, nil
	default:
		return "", fmt.Errorf("unsupported direction %q", value)
	}
}

func normalizeService(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", errors.New("service is empty")
	}
	switch strings.ToLower(trimmed) {
	case "imessage":
		return "imessage", nil
	case "sms":
		return "sms", nil
	case "rcs":
		return "rcs", nil
	}
	var result strings.Builder
	separator := false
	for _, r := range strings.ToLower(trimmed) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if separator && result.Len() > 0 {
				result.WriteByte('-')
			}
			result.WriteRune(r)
			separator = false
		} else {
			separator = true
		}
	}
	slug := strings.Trim(result.String(), "-")
	if slug == "" {
		return "", fmt.Errorf("service %q has no usable name", value)
	}
	return slug, nil
}

func parseOptionalTime(value string, loc *time.Location) (time.Time, bool, error) {
	if strings.TrimSpace(value) == "" {
		return time.Time{}, false, nil
	}
	parsed, err := parseMessageTime(value, loc)
	if err != nil {
		return time.Time{}, false, err
	}
	return parsed, true, nil
}

func parseMessageTime(value string, loc *time.Location) (time.Time, error) {
	trimmed := strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
		return parsed.UTC(), nil
	}
	return ParseWallTime(trimmed, loc)
}

// ParseWallTime parses an offset-free iMazing timestamp. During a fall-back
// overlap it chooses the earlier instant; it rejects spring-forward gaps.
func ParseWallTime(value string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		return time.Time{}, errors.New("timezone is required")
	}
	var wall time.Time
	var parseErr error
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05"} {
		wall, parseErr = time.ParseInLocation(layout, value, time.UTC)
		if parseErr == nil {
			break
		}
	}
	if parseErr != nil {
		return time.Time{}, fmt.Errorf("parse wall time: %w", parseErr)
	}

	guess := time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), wall.Nanosecond(), loc)
	offsets := make(map[int]struct{})
	for hour := -48; hour <= 48; hour++ {
		_, offset := guess.Add(time.Duration(hour) * time.Hour).Zone()
		offsets[offset] = struct{}{}
	}
	var candidates []time.Time
	seen := make(map[int64]struct{})
	for offset := range offsets {
		candidate := wall.Add(-time.Duration(offset) * time.Second)
		local := candidate.In(loc)
		if local.Year() != wall.Year() || local.Month() != wall.Month() || local.Day() != wall.Day() ||
			local.Hour() != wall.Hour() || local.Minute() != wall.Minute() || local.Second() != wall.Second() ||
			local.Nanosecond() != wall.Nanosecond() {
			continue
		}
		if _, ok := seen[candidate.UnixNano()]; ok {
			continue
		}
		seen[candidate.UnixNano()] = struct{}{}
		candidates = append(candidates, candidate.UTC())
	}
	if len(candidates) == 0 {
		return time.Time{}, fmt.Errorf("nonexistent wall time in %s", loc)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].Before(candidates[j]) })
	return candidates[0], nil
}
