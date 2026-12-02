package store

// latestSyncItemIDsQuery selects the latest fetch/ingest outcome per identity.
// Status and kind filters belong to the caller, after selecting the outcome.
// The source-wide form keeps each "(unknown)" identity as a separate item.
//
// The source-wide form binds (sourceID, lowerBound); replay supplies its
// boundary, while the Sources list uses zero to include all runs.
// The message form binds (sourceID,
// sourceMessageID, sourceID, "incremental") and reads its boundary in the
// caller's transaction. Restrict the identity before selecting the latest item;
// do not compute all of a source's latest outcomes for each image.
func latestSyncItemIDsQuery(forMessage bool, runFilter string) string {
	selection := "SELECT MAX(i.id)"
	identity := ""
	lowerBound := "?"
	latest := " GROUP BY i.source_message_id, CASE WHEN i.source_message_id = '(unknown)' THEN i.id END, CASE WHEN r.sync_type IN ('import-eml', 'import-maildir') THEN r.sync_type ELSE '' END"
	if forMessage {
		// Keep the unit lookup's early-stop plan instead of grouping the source.
		selection = "SELECT i.id"
		identity = " AND i.source_message_id = ?"
		lowerBound = "COALESCE((SELECT id " + lastSuccessfulSyncSelection("=") + "), 0)"
		latest = " ORDER BY i.id DESC LIMIT 1"
	}
	return selection + `
		FROM sync_run_items i
		JOIN sync_runs r ON r.id = i.sync_run_id
		WHERE r.source_id = ?` + identity + runFilter + ` AND i.phase IN ('fetch', 'ingest')
		AND r.id >= ` + lowerBound + latest
}
