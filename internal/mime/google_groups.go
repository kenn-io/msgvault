package mime

import (
	"encoding/csv"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/textutil"
)

// GoogleGroupsHeaders holds the metadata accompanying messages in Groups
// Takeout MBOX files. Group is empty for mail without Groups headers unless
// fallbackGroup explicitly identifies the archive as a Groups export.
type GoogleGroupsHeaders struct {
	Group    string
	ThreadID string
	Labels   []string
}

// ParseGoogleGroupsHeaders reads only the bounded header block, including when
// a malformed MIME body would prevent full parsing. fallbackGroup is the
// caller's group identifier for an explicitly selected Google Groups source.
func ParseGoogleGroupsHeaders(raw []byte, fallbackGroup string) GoogleGroupsHeaders {
	headers := tokenizeHeaders(raw)
	group := strings.TrimSpace(firstHeader(headers, "x-google-groups"))
	if group == "" {
		address := strings.TrimSpace(firstHeader(headers, "x-beenthere"))
		local, domain, ok := strings.Cut(address, "@")
		if ok && local != "" && strings.EqualFold(domain, "googlegroups.com") {
			group = local
		}
	}
	if group == "" {
		group = strings.TrimSpace(fallbackGroup)
	}
	if group == "" || strings.ContainsRune(group, 0) {
		return GoogleGroupsHeaders{}
	}
	// Bare group names and public addresses share a case-insensitive identity.
	if local, domain, ok := strings.Cut(group, "@"); !ok {
		group = strings.ToLower(group)
	} else if local != "" && strings.EqualFold(domain, "googlegroups.com") {
		group = strings.ToLower(local)
	}
	result := GoogleGroupsHeaders{Group: strings.ToValidUTF8(group, "\uFFFD")}
	thread := strings.TrimSpace(firstHeader(headers, "x-gm-thrid"))
	if id, err := strconv.ParseUint(thread, 10, 64); err == nil && id != 0 {
		result.ThreadID = strconv.FormatUint(id, 10)
	}
	result.Labels = append([]string{result.Group}, gmailLabels(headers)...)
	return result
}

// ParseGmailLabels returns the labels a Gmail Takeout records on a message in
// X-Gmail-Labels, reading only the bounded header block.
func ParseGmailLabels(raw []byte) []string {
	return gmailLabels(tokenizeHeaders(raw))
}

func gmailLabels(headers map[string][]string) []string {
	readCSV := func(value string) ([]string, error) {
		reader := csv.NewReader(strings.NewReader(value))
		reader.TrimLeadingSpace = true
		return reader.Read()
	}
	var result []string
	for _, value := range headers["x-gmail-labels"] {
		// Takeout can encode the entire CSV record as one or more MIME words.
		decoded := decodeGmailLabels(value)
		labels, err := readCSV(decoded)
		if err != nil {
			// A decoded bare quote can hide quoted fields in the original CSV.
			if fields, err := readCSV(value); err == nil && strings.Contains(value, `"`) {
				labels = fields
				for i := range labels {
					labels[i] = decodeGmailLabels(labels[i])
				}
			} else {
				labels = strings.Split(decoded, ",")
			}
		}
		for _, label := range labels {
			if label = strings.TrimSpace(textutil.ReplaceNUL(strings.ToValidUTF8(label, "\uFFFD"))); label != "" {
				result = append(result, label)
			}
		}
	}
	return result
}

var gmailLineBreaks = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func decodeGmailLabels(value string) string {
	return gmailLineBreaks.Replace(decodeHeader(value))
}
