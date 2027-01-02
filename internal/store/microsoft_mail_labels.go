package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const microsoftCategoryPrefix = "msmail-category:"

// PlanMicrosoftMailFolderRewalksContext returns the provider IDs of live
// folders that need a replacement walk:
//   - any cursor-tracked live folder whose own provider label row is missing
//     (for example because a file import overwrote its source_label_id), and
//   - any live folder whose rename will merge an existing non-live label row
//     after a cursor-tracked removed Microsoft folder lost its own label row.
//
// Callers should persist the replacement-walk checkpoint before calling
// EnsureMicrosoftMailFoldersContext so a checkpoint failure leaves the
// unmerged labels intact and never loses the required scan.
func (s *Store) PlanMicrosoftMailFolderRewalksContext(ctx context.Context, sourceID int64, labels map[string]LabelInfo, knownFolderIDs map[string]bool) ([]string, error) {
	q := boundQuerier{ctx: ctx, q: s.db}
	for providerID := range labels {
		if strings.HasPrefix(providerID, microsoftCategoryPrefix) {
			return nil, errors.New("microsoft folder identity uses the category namespace")
		}
	}
	var rewalks []string
	hasOrphanedRemovedFolder := false
	for knownID := range knownFolderIDs {
		var exists bool
		if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM labels WHERE source_id=? AND source_label_id=?)`, sourceID, knownID).Scan(&exists); err != nil {
			return nil, fmt.Errorf("check Microsoft folder label: %w", err)
		}
		if exists {
			continue
		}
		if _, live := labels[knownID]; live {
			rewalks = append(rewalks, knownID)
		} else {
			hasOrphanedRemovedFolder = true
		}
	}
	if !hasOrphanedRemovedFolder {
		slices.Sort(rewalks)
		return slices.Compact(rewalks), nil
	}
	byName := make(map[string]string, len(labels))
	names := make([]string, 0, len(labels))
	for providerID, info := range labels {
		byName[info.Name] = providerID
		names = append(names, info.Name)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	for _, wantName := range names {
		var id int64
		var providerID sql.NullString
		err := q.QueryRow(`SELECT id,source_label_id FROM labels WHERE source_id=? AND name=?`, sourceID, wantName).Scan(&id, &providerID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check Microsoft folder name: %w", err)
		}
		if strings.HasPrefix(providerID.String, microsoftCategoryPrefix) {
			continue
		}
		if providerID.String != "" {
			if _, live := labels[providerID.String]; live {
				continue
			}
			if knownFolderIDs[providerID.String] {
				// EnsureMicrosoftMailFoldersContext renames non-preserved known
				// removed folders to "<name> (deleted)" instead of merging them.
				var preserved bool
				if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM source_merge_preserved_labels WHERE label_id = ?)`, id).Scan(&preserved); err != nil {
					return nil, fmt.Errorf("check preserved Microsoft folder label: %w", err)
				}
				if !preserved {
					continue
				}
			}
		}
		if targetID := byName[wantName]; targetID != "" {
			var targetRowID int64
			terr := q.QueryRow(`SELECT id FROM labels WHERE source_id=? AND source_label_id=?`, sourceID, targetID).Scan(&targetRowID)
			if terr == nil && targetRowID != id {
				rewalks = append(rewalks, targetID)
			} else if terr != nil && !errors.Is(terr, sql.ErrNoRows) {
				return nil, fmt.Errorf("check Microsoft folder rename target: %w", terr)
			}
		}
	}
	slices.Sort(rewalks)
	return slices.Compact(rewalks), nil
}

// EnsureMicrosoftMailFoldersContext updates folder labels. A category label
// holding a folder's display name moves to a distinct name so the two never merge.
// A non-live label whose source_label_id appears in knownFolderIDs (previously
// synced Microsoft folders) is renamed to "<name> (deleted)" so a new folder
// reusing that display name never absorbs the removed folder's messages, while
// unrelated file-import labels on a shared source keep their name.
func (s *Store) EnsureMicrosoftMailFoldersContext(ctx context.Context, sourceID int64, labels map[string]LabelInfo, knownFolderIDs map[string]bool) (map[string]int64, error) {
	var result map[string]int64
	err := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		folderNames := make(map[string]bool, len(labels))
		names := make([]string, 0, len(labels))
		for providerID, info := range labels {
			if strings.HasPrefix(providerID, microsoftCategoryPrefix) {
				return errors.New("microsoft folder identity uses the category namespace")
			}
			folderNames[info.Name] = true
			names = append(names, info.Name)
		}
		slices.Sort(names)
		names = slices.Compact(names)
		for _, wantName := range names {
			var id int64
			var providerID sql.NullString
			err := q.QueryRow(`SELECT id,source_label_id FROM labels WHERE source_id=? AND name=?`, sourceID, wantName).Scan(&id, &providerID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("check Microsoft folder name: %w", err)
			}
			if category, ok := strings.CutPrefix(providerID.String, microsoftCategoryPrefix); ok {
				name, err := microsoftCategoryLabelName(q, sourceID, id, category, folderNames)
				if err != nil {
					return err
				}
				if _, err := q.Exec(`UPDATE labels SET name=? WHERE id=?`, name, id); err != nil {
					return fmt.Errorf("rename Microsoft category label: %w", err)
				}
				continue
			}
			if providerID.String == "" {
				continue
			}
			if _, live := labels[providerID.String]; live {
				continue
			}
			if !knownFolderIDs[providerID.String] {
				continue
			}
			var preserved bool
			if err := q.QueryRow(`SELECT EXISTS (SELECT 1 FROM source_merge_preserved_labels WHERE label_id = ?)`, id).Scan(&preserved); err != nil {
				return fmt.Errorf("check preserved Microsoft folder label: %w", err)
			}
			if preserved {
				continue
			}
			name, err := microsoftRemovedFolderLabelName(q, sourceID, id, wantName, folderNames)
			if err != nil {
				return err
			}
			if _, err := q.Exec(`UPDATE labels SET name=? WHERE id=?`, name, id); err != nil {
				return fmt.Errorf("rename removed Microsoft folder label: %w", err)
			}
		}
		var err error
		result, _, err = ensureLabelsBatchWith(q, sourceID, labels, labelFlipsTx(ctx, tx, sourceID))
		return err
	})
	return result, err
}

// microsoftRemovedFolderLabelName returns "<name> (deleted)", or the first
// "<name> (deleted n)" that no other label of the source or reserved name uses.
func microsoftRemovedFolderLabelName(q boundQuerier, sourceID, labelID int64, folderName string, reserved map[string]bool) (string, error) {
	for n := 1; ; n++ {
		name := folderName + " (deleted)"
		if n > 1 {
			name = fmt.Sprintf("%s (deleted %d)", folderName, n)
		}
		if reserved[name] {
			continue
		}
		var owner int64
		err := q.QueryRow(`SELECT id FROM labels WHERE source_id=? AND name=?`, sourceID, name).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner == labelID) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("check removed Microsoft folder name: %w", err)
		}
	}
}

// microsoftCategoryLabelName returns "Category: <name>", or the first
// "Category: <name> (n)" that no other label of the source or reserved name uses.
func microsoftCategoryLabelName(q boundQuerier, sourceID, labelID int64, category string, reserved map[string]bool) (string, error) {
	base := "Category: " + category
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		if reserved[name] {
			continue
		}
		var owner int64
		err := q.QueryRow(`SELECT id FROM labels WHERE source_id=? AND name=?`, sourceID, name).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner == labelID) {
			return name, nil
		}
		if err != nil {
			return "", fmt.Errorf("check Microsoft category name: %w", err)
		}
	}
}

// ReconcileMicrosoftMailLabelsContext saves a folder and an optional category
// snapshot. Missing categories preserve the previous snapshot; an empty slice
// clears them. The result reports a folder change, not a category change.
func (s *Store) ReconcileMicrosoftMailLabelsContext(ctx context.Context, messageID int64, folderID *int64, categories *[]string) (bool, error) {
	var folderChanged bool
	err := s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		var sourceID int64
		if err := tx.QueryRowContext(ctx, `SELECT source_id FROM messages
 WHERE id=? AND EXISTS (SELECT 1 FROM sources s WHERE s.id=messages.source_id AND s.source_type='msmail')`, messageID).Scan(&sourceID); err != nil {
			return fmt.Errorf("resolve Microsoft message labels: %w", err)
		}
		var err error
		folderChanged, err = s.reconcileMicrosoftMailLabelsTx(ctx, tx, sourceID, messageID, folderID, categories)
		return err
	})
	if err != nil {
		return false, err
	}
	return folderChanged, nil
}

func (s *Store) reconcileMicrosoftMailLabelsTx(ctx context.Context, tx *loggedTx, sourceID, messageID int64, folderID *int64, categories *[]string) (bool, error) {
	q := boundQuerier{ctx: ctx, q: tx}
	if folderID != nil {
		var source int64
		var providerID sql.NullString
		if err := q.QueryRow(`SELECT source_id,source_label_id FROM labels WHERE id=?`, *folderID).Scan(&source, &providerID); err != nil {
			return false, fmt.Errorf("resolve Microsoft folder label: %w", err)
		}
		if source != sourceID || providerID.String == "" || strings.HasPrefix(providerID.String, microsoftCategoryPrefix) {
			return false, errors.New("microsoft folder label does not belong to the message source")
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT l.id,l.source_id,l.source_label_id
 FROM message_labels ml JOIN labels l ON l.id=ml.label_id WHERE ml.message_id=?`, messageID)
	if err != nil {
		return false, fmt.Errorf("read Microsoft message labels: %w", err)
	}
	desired := make([]int64, 0)
	var folders []int64
	for rows.Next() {
		var id int64
		var source sql.NullInt64
		var providerID sql.NullString
		if err := rows.Scan(&id, &source, &providerID); err != nil {
			_ = rows.Close()
			return false, err
		}
		category := source.Valid && source.Int64 == sourceID && strings.HasPrefix(providerID.String, microsoftCategoryPrefix)
		nativeFolder := source.Valid && source.Int64 == sourceID && providerID.String != "" && !category
		if nativeFolder {
			folders = append(folders, id)
		}
		if (category && categories != nil) || (nativeFolder && folderID != nil) {
			continue
		}
		desired = append(desired, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	folderChanged := false
	if folderID != nil {
		desired = append(desired, *folderID)
		folderChanged = len(folders) != 1 || folders[0] != *folderID
	}
	catalogChanged := false
	if categories != nil && len(*categories) > 0 {
		// Match the provider's Unicode case rules while keeping each label's ID stable.
		rows, err := tx.QueryContext(ctx, `SELECT source_label_id FROM labels WHERE source_id=? AND source_label_id LIKE ?`, sourceID, microsoftCategoryPrefix+"%")
		if err != nil {
			return false, fmt.Errorf("read Microsoft category identities: %w", err)
		}
		var categoryProviderIDs []string
		for rows.Next() {
			var providerID string
			if err := rows.Scan(&providerID); err != nil {
				_ = rows.Close()
				return false, err
			}
			categoryProviderIDs = append(categoryProviderIDs, providerID)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		if err := rows.Close(); err != nil {
			return false, err
		}
		for _, category := range *categories {
			providerID := microsoftCategoryPrefix + category
			if i := slices.IndexFunc(categoryProviderIDs, func(existing string) bool {
				return strings.EqualFold(existing, providerID)
			}); i >= 0 {
				providerID = categoryProviderIDs[i]
			}
			var id int64
			var previousName string
			var kind sql.NullString
			err := q.QueryRow(`SELECT id,name,label_type FROM labels WHERE source_id=? AND source_label_id=?`, sourceID, providerID).Scan(&id, &previousName, &kind)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return false, fmt.Errorf("read Microsoft category %q: %w", category, err)
			}
			name, nameErr := microsoftCategoryLabelName(q, sourceID, id, category, nil)
			if nameErr != nil {
				return false, nameErr
			}
			switch {
			case errors.Is(err, sql.ErrNoRows):
				err = q.QueryRow(`INSERT INTO labels (source_id,source_label_id,name,label_type) VALUES (?,?,?,'user') RETURNING id`, sourceID, providerID, name).Scan(&id)
				categoryProviderIDs = append(categoryProviderIDs, providerID)
				catalogChanged = true
			case err == nil && (previousName != name || kind.String != "user"):
				_, err = q.Exec(`UPDATE labels SET name=?,label_type='user',system_role=NULL WHERE id=?`, name, id)
				catalogChanged = true
			}
			if err != nil {
				return false, fmt.Errorf("save Microsoft category %q: %w", category, err)
			}
			if !slices.Contains(desired, id) {
				desired = append(desired, id)
			}
		}
	}
	changed, err := s.reconcileMessageLabelsTxContext(ctx, tx, messageID, desired, true)
	if err != nil {
		return false, err
	}
	if changed || catalogChanged {
		if err := s.bumpDerivedDataRevisionContext(ctx, tx, true); err != nil {
			return false, err
		}
	}
	return folderChanged, nil
}
