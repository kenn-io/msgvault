// Package filemeta owns attachment metadata classification shared by archive
// authority and analytical views.
package filemeta

import "strings"

// MIMEFamilySQL uses the filename only for missing or generic MIME types.
// Both arguments are trusted SQL expressions.
func MIMEFamilySQL(expression, filename string) string {
	mime := "lower(" + expression + ")"
	name := "lower(" + filename + ")"
	suffix := func(extensions ...string) string {
		terms := make([]string, len(extensions))
		for i, ext := range extensions {
			terms[i] = name + " LIKE '_%." + ext + "'"
		}
		return strings.Join(terms, " OR ")
	}
	return `CASE
			WHEN COALESCE(` + mime + `, '') IN ('', 'application/octet-stream') THEN CASE
				WHEN ` + name + ` LIKE '.%' THEN 'other'
				WHEN ` + suffix("pdf") + ` THEN 'pdf'
				WHEN ` + suffix("jpg", "jpeg", "png", "gif", "webp", "heic", "avif", "bmp", "tif", "tiff", "svg") + ` THEN 'image'
				WHEN ` + suffix("mp3", "wav", "m4a", "ogg", "flac", "aac", "opus") + ` THEN 'audio'
				WHEN ` + suffix("mp4", "mov", "webm", "avi", "mkv", "m4v") + ` THEN 'video'
				WHEN ` + suffix("txt", "csv", "tsv", "md", "html", "htm") + ` THEN 'text'
				WHEN ` + suffix("doc", "docx", "odt", "rtf") + ` THEN 'document'
				WHEN ` + suffix("zip", "gz", "tar", "7z", "rar") + ` THEN 'archive'
				ELSE 'other'
			END
			WHEN ` + mime + ` LIKE 'image/%' THEN 'image'
			WHEN ` + mime + ` = 'application/pdf' THEN 'pdf'
			WHEN ` + mime + ` LIKE 'audio/%' THEN 'audio'
			WHEN ` + mime + ` LIKE 'video/%' THEN 'video'
			WHEN ` + mime + ` LIKE 'text/%' THEN 'text'
			WHEN ` + mime + ` IN ('application/msword', 'application/rtf',
				'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
				'application/vnd.oasis.opendocument.text') THEN 'document'
			WHEN ` + mime + ` IN ('application/zip', 'application/gzip', 'application/x-tar',
				'application/x-7z-compressed', 'application/x-rar-compressed') THEN 'archive'
			ELSE 'other'
		END`
}
