// Package packdb holds attachment liveness SQL shared by the live archive
// and unpublished restore databases.
package packdb

// ReferencedHashesSQL selects canonical hashes of attachments and thumbnails.
const ReferencedHashesSQL = `
	SELECT LOWER(content_hash) FROM attachments
	WHERE content_hash IS NOT NULL AND content_hash != ''
	UNION
	SELECT LOWER(thumbnail_hash) FROM attachments
	WHERE thumbnail_hash IS NOT NULL AND thumbnail_hash != ''`
