package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
)

const (
	conversationPolicySettingsKey       = "conversation_policy_settings"
	conversationPolicyActivityExpiryKey = "conversation_policy_activity_expiry_checked_at"
	conversationPolicyRoomBatchSize     = 256
)

type ConversationPolicyRefresh struct {
	Revision               int64
	ChangedConversationIDs []int64
}

func (s *Store) bootstrapConversationPolicy(ctx context.Context) error {
	settings, err := s.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	if _, err := s.ConfigureConversationPolicy(ctx, settings, now); err != nil {
		return err
	}
	// Saved activity may have aged out while the archive was offline.
	_, err = s.ExpireConversationPolicy(ctx, now)
	return err
}

// ConversationPolicySettingsContext reads the persisted configuration without
// changing policy state. Each call returns independently decoded maps and slices.
func (s *Store) ConversationPolicySettingsContext(ctx context.Context) (conversationpolicy.Settings, error) {
	settings, _, err := s.conversationPolicySettingsWith(ctx, s.db)
	return settings, err
}

func (s *Store) conversationPolicySettingsTx(ctx context.Context, tx *loggedTx) (conversationpolicy.Settings, string, error) {
	return s.conversationPolicySettingsWith(ctx, tx)
}

func (s *Store) conversationPolicySettingsWith(ctx context.Context, q contextStatementQuerier) (conversationpolicy.Settings, string, error) {
	var raw string
	err := q.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), conversationPolicySettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationpolicy.DefaultSettings(), "", nil
	}
	if err != nil {
		return conversationpolicy.Settings{}, "", err
	}
	var settings conversationpolicy.Settings
	if err = json.Unmarshal([]byte(raw), &settings); err != nil {
		return settings, raw, err
	}
	return settings, raw, settings.Validate()
}

func (s *Store) setConversationPolicyMetadataTx(ctx context.Context, tx *loggedTx, key, value string) error {
	_, err := tx.ExecContext(ctx, s.Rebind(`INSERT INTO archive_metadata(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value WHERE archive_metadata.value<>excluded.value`), key, value)
	return err
}

func (s *Store) ConfigureConversationPolicy(ctx context.Context, settings conversationpolicy.Settings, now time.Time) (ConversationPolicyRefresh, error) {
	var result ConversationPolicyRefresh
	if err := settings.Validate(); err != nil {
		return result, err
	}
	if now.IsZero() {
		return result, errors.New("policy time must be set")
	}
	settings, raw, err := normalizedConversationPolicySettings(settings)
	if err != nil {
		return result, err
	}
	err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false)
	})
	return result, err
}

// reconfigureConversationPolicy reruns configuration with the saved settings,
// read under the exclusive lock. A sync that sees the owner's identities change
// must not write back settings it read earlier: the daemon may have saved
// reloaded ones since.
func (s *Store) reconfigureConversationPolicy(ctx context.Context, now time.Time) (ConversationPolicyRefresh, error) {
	var result ConversationPolicyRefresh
	err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		saved, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		settings, raw, err := normalizedConversationPolicySettings(saved)
		if err != nil {
			return err
		}
		return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false)
	})
	return result, err
}

// normalizedConversationPolicySettings returns the settings and the exact JSON
// that configuration stores. Override order is not policy state. Copy before
// sorting because callers retain ownership of the slice and its backing array.
func normalizedConversationPolicySettings(settings conversationpolicy.Settings) (conversationpolicy.Settings, string, error) {
	settings.Overrides = slices.Clone(settings.Overrides)
	slices.SortFunc(settings.Overrides, func(a, b conversationpolicy.Override) int {
		return cmp.Or(cmp.Compare(a.SourceType, b.SourceType), cmp.Compare(a.SourceIdentifier, b.SourceIdentifier), cmp.Compare(a.ConversationID, b.ConversationID))
	})
	raw, err := json.Marshal(settings, json.Deterministic(true))
	return settings, string(raw), err
}

// ConversationPolicyRefreshDue reports whether configuring and expiring with
// settings at now could change any policy state. Both steps take the exclusive
// policy lock, which stalls every writer that holds it shared, so the daemon's
// minute loop skips them when nothing is due. The check is conservative: a
// false positive only costs one refresh.
func (s *Store) ConversationPolicyRefreshDue(ctx context.Context, settings conversationpolicy.Settings, now time.Time) (bool, error) {
	if err := settings.Validate(); err != nil {
		return false, err
	}
	if now.IsZero() {
		return false, errors.New("policy time must be set")
	}
	_, raw, err := normalizedConversationPolicySettings(settings)
	if err != nil {
		return false, err
	}
	due := false
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		due, err = s.conversationPolicyRefreshDueTx(ctx, tx, settings, raw, now)
		return err
	})
	return due, err
}

func (s *Store) conversationPolicyRefreshDueTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, raw string, now time.Time) (bool, error) {
	// Configuration recomputes self attribution when either identity revision
	// moved since the last pass, or when no fingerprint was recorded yet.
	// Read all archive_metadata gates together with source/policy presence so
	// archives with no managed chat rooms avoid scanning conversations or
	// planning the multi-table messages expiry check.
	var stored, attribution, recorded, expiryRaw string
	var fingerprinted, hasDirty, hasSupportedSources, hasPolicyRows bool
	err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(CASE WHEN key='`+conversationPolicySettingsKey+`' THEN value END),''),
		COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
		COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
		COUNT(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN 1 END) > 0,
		COALESCE(MAX(CASE WHEN key='`+conversationPolicyActivityExpiryKey+`' THEN value END),''),
		COUNT(CASE WHEN key LIKE 'conversation_policy_activity_dirty:%' AND value<>'`+conversationPolicyActivityDirtyTier+`' THEN 1 END) > 0,
		EXISTS(SELECT 1 FROM sources WHERE source_type IN ('beeper','slack','slackdump','discord','teams')),
		EXISTS(SELECT 1 FROM conversation_policy)
		FROM archive_metadata`).Scan(&stored, &attribution, &recorded, &fingerprinted, &expiryRaw, &hasDirty, &hasSupportedSources, &hasPolicyRows)
	if err != nil {
		return true, err
	}
	if stored != raw || attribution != recorded || !fingerprinted || expiryRaw == "" || hasDirty {
		return true, nil
	}
	futureRooms, err := s.conversationPolicyDueFutureRoomsTx(ctx, tx, now)
	if err != nil || len(futureRooms) > 0 {
		return true, err
	}
	// A roster change leaves a tier hint. It is due only if the tier would
	// change; otherwise the hint waits for the next full pass.
	tierRooms, err := s.conversationPolicyTierHintRoomsTx(ctx, tx)
	if err != nil {
		return true, err
	}
	if len(tierRooms) > 0 {
		candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, tierRooms)
		if err != nil {
			return true, err
		}
		for _, c := range candidates {
			if _, changed, err := evaluateConversationPolicyCandidate(c, settings, now); err != nil || changed {
				return true, err
			}
		}
	}
	window := time.Duration(settings.ActivityWindowDays) * 24 * time.Hour
	since, err := parseConversationPolicyActivityExpiryCheckpoint(expiryRaw)
	if err != nil {
		return true, err
	}
	// A future expiry checkpoint means the clock moved backward. Re-evaluate
	// so rooms admitted solely by now-future activity cannot stay Full until
	// wall time catches up.
	if since.After(now) {
		return true, nil
	}
	var pending bool
	if hasSupportedSources {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c JOIN sources src ON src.id=c.source_id
			WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
			  AND NOT EXISTS (SELECT 1 FROM conversation_policy p WHERE p.conversation_id=c.id))`).Scan(&pending)
		if err != nil || pending {
			return true, err
		}
	}
	// A configured override applies to any source, including ones without
	// automatic classification, whose rooms may be created without a policy
	// row. Refresh until each override's room carries its tier. A saved CLI
	// override takes precedence, so its room needs no config-driven refresh.
	if len(settings.Overrides) > 0 {
		var clauses []string
		var args []any
		for _, override := range settings.Overrides {
			clauses = append(clauses, `(src.source_type=? AND src.identifier=? AND c.source_conversation_id=? AND NOT EXISTS (
				SELECT 1 FROM conversation_policy p WHERE p.conversation_id=c.id
				  AND (p.effective_tier=? OR COALESCE(p.override_tier,'')<>'')))`)
			args = append(args, override.SourceType, override.SourceIdentifier, override.ConversationID, string(override.Tier))
		}
		err = tx.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM conversations c JOIN sources src ON src.id=c.source_id WHERE `+strings.Join(clauses, " OR ")+`)`), args...).Scan(&pending)
		if err != nil || pending {
			return true, err
		}
	}
	if !hasPolicyRows {
		return false, nil
	}
	// A config override names its room by source identifier and provider
	// conversation ID. If either changes, the override stops matching but the
	// room keeps its old tier. Only overrides set a non-Full tier on rooms
	// without automatic classification, so any such row that no current
	// override explains needs a refresh to return to Full.
	var stale strings.Builder
	stale.WriteString(`SELECT EXISTS(SELECT 1 FROM conversation_policy p
		JOIN conversations c ON c.id=p.conversation_id JOIN sources src ON src.id=c.source_id
		WHERE src.source_type NOT IN ('beeper','slack','slackdump','discord','teams')
		  AND COALESCE(p.override_tier,'')='' AND p.effective_tier<>'full'`)
	var staleArgs []any
	for _, override := range settings.Overrides {
		stale.WriteString(` AND NOT (src.source_type=? AND src.identifier=? AND c.source_conversation_id=? AND p.effective_tier=?)`)
		staleArgs = append(staleArgs, override.SourceType, override.SourceIdentifier, override.ConversationID, string(override.Tier))
	}
	stale.WriteString(`)`)
	if err = tx.QueryRowContext(ctx, s.Rebind(stale.String()), staleArgs...).Scan(&pending); err != nil || pending {
		return true, err
	}
	// A room stops counting as active once its last activity falls behind the
	// window cutoff. Widen the bounds by a second so timestamp precision can
	// only add a refresh, never skip one.
	lower, upper := since.Add(-window).Add(-time.Second).UTC(), now.Add(-window).Add(time.Second).UTC()
	crossed := `SELECT EXISTS(SELECT 1 FROM conversation_policy p WHERE p.last_activity_at >= ? AND p.last_activity_at <= ?)`
	if !s.IsPostgreSQL() {
		crossed = `SELECT EXISTS(SELECT 1 FROM conversation_policy p WHERE julianday(p.last_activity_at) >= julianday(?) AND julianday(p.last_activity_at) <= julianday(?))`
	}
	if err = tx.QueryRowContext(ctx, s.Rebind(crossed), lower, upper).Scan(&pending); err != nil || pending {
		return true, err
	}
	if !hasSupportedSources {
		return false, nil
	}
	// Expiry also rescans rooms whose message timestamps entered the present.
	ids, err := s.conversationPolicyActivityIDsInIntervalTx(ctx, tx, since, now)
	return len(ids) > 0, err
}

// conversationPolicyDueFutureRoomsTx lists rooms whose recorded revisit time
// has arrived: a future-dated message or self proof is now eligible.
func (s *Store) conversationPolicyDueFutureRoomsTx(ctx context.Context, tx *loggedTx, now time.Time) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT key,value FROM archive_metadata WHERE key LIKE 'conversation_policy_future_activity:%'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyFutureActivityPrefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid future activity key: %w", err)
		}
		if ts, tsErr := parseConversationPolicyFutureActivityTime(value); tsErr != nil || !now.Before(ts) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (s *Store) conversationPolicyTierHintRoomsTx(ctx context.Context, tx *loggedTx) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, s.Rebind(`SELECT key FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' AND value=?`), conversationPolicyActivityDirtyTier)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		id, err := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid activity dirty key: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *Store) configureConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, raw string, now time.Time, result *ConversationPolicyRefresh, forceSelfCheck bool) error {
	_, old, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	// Attribution revisions share the existing identity/account revision sources.
	var attribution string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0') FROM archive_metadata`).Scan(&attribution)
	if err != nil {
		return err
	}
	var previous string
	err = tx.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), "conversation_policy_attribution_revision").Scan(&previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var previousFingerprint string
	err = tx.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='conversation_policy_self_attribution_fingerprint'`).Scan(&previousFingerprint)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	fingerprint := previousFingerprint
	if forceSelfCheck || previous != attribution || previousFingerprint == "" || old != raw {
		fingerprint, err = s.conversationPolicySelfFingerprintWith(ctx, tx)
		if err != nil {
			return err
		}
	}
	selfChanged := previousFingerprint != fingerprint
	changed := old != raw || selfChanged
	dirtyStates, err := s.drainConversationPolicyActivityDirtyTx(ctx, tx)
	if err != nil {
		return err
	}
	dirty := slices.Sorted(maps.Keys(dirtyStates))
	if selfChanged {
		if err = s.refreshConversationActivityTx(ctx, tx, nil, nil, now); err != nil {
			return err
		}
	} else if len(dirty) > 0 {
		if err = s.refreshConversationActivityTx(ctx, tx, dirty, dirtyStates, now); err != nil {
			return err
		}
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution); err != nil {
		return err
	}
	if selfChanged {
		if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", fingerprint); err != nil {
			return err
		}
	}
	if !changed {
		if len(dirty) > 0 {
			*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, dirty, now, false)
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&result.Revision)
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicySettingsKey, raw); err != nil {
		return err
	}
	if selfChanged {
		if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_activity_dirty_revision", attribution); err != nil {
			return err
		}
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution); err != nil {
		return err
	}
	*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, nil, now, true)
	if err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0') FROM archive_metadata`).Scan(&attribution)
	if err != nil {
		return err
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution); err != nil {
		return err
	}
	if selfChanged {
		return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

func (s *Store) RefreshConversationPolicy(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	if len(ids) == 0 {
		revision, err := s.ConversationPolicyRevision(ctx)
		return ConversationPolicyRefresh{Revision: revision}, err
	}
	return s.refreshConversationPolicy(ctx, ids, now, false, nil)
}

// RefreshConversationPolicyIfNeeded refreshes only those rooms in ids whose
// policy row is missing, whose activity hint is set, whose future-dated
// activity has become eligible, whose stored activity is later than now, or
// whose evaluated tier at now differs from the stored effective_tier. A changed
// account-owner fingerprint reconfigures the whole archive once and records
// the new fingerprint. Steady-state rooms return from one read snapshot without
// taking the exclusive conversation policy lock, writing archive_metadata, or
// scanning messages.
func (s *Store) RefreshConversationPolicyIfNeeded(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	if len(ids) == 0 {
		revision, err := s.ConversationPolicyRevision(ctx)
		return ConversationPolicyRefresh{Revision: revision}, err
	}
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	if wtx := writableSnapshot(ctx, s.db.DB); wtx != nil && wtx.conversationPolicyShared {
		return ConversationPolicyRefresh{}, errors.New("refresh conversation policy outside a shared source write transaction")
	}
	roomIDs := slices.Clone(ids)
	slices.Sort(roomIDs)
	roomIDs = slices.Compact(roomIDs)

	var need conversationPolicyRefreshNeed
	if err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		need, err = s.conversationPolicyRefreshNeededWith(ctx, tx, roomIDs, now)
		return err
	}); err != nil {
		return ConversationPolicyRefresh{}, err
	}
	if need.selfDrifted {
		return s.reconfigureConversationPolicy(ctx, now)
	}
	if len(need.ids) == 0 {
		return ConversationPolicyRefresh{Revision: need.revision}, nil
	}
	return s.refreshConversationPolicy(ctx, need.ids, now, true, need.fullScan)
}

type conversationPolicyRefreshNeed struct {
	ids         []int64
	fullScan    map[int64]bool
	selfDrifted bool
	revision    int64
}

func (s *Store) conversationPolicyRefreshNeededWith(ctx context.Context, q accountIdentityQuerier, roomIDs []int64, now time.Time) (conversationPolicyRefreshNeed, error) {
	var need conversationPolicyRefreshNeed
	var raw, attribution, recorded, previousFingerprint string
	var revision int64
	var singleDirtyVal, singleFutureVal string
	if len(roomIDs) == 1 {
		idStr := strconv.FormatInt(roomIDs[0], 10)
		err := q.QueryRowContext(ctx, s.Rebind(`SELECT
			COALESCE(MAX(CASE WHEN key='`+conversationPolicySettingsKey+`' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
			COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='`+conversationPolicyRevisionKey+`' THEN CAST(value AS BIGINT) END),0),
			COALESCE(MAX(CASE WHEN key=? THEN value END),''),
			COALESCE(MAX(CASE WHEN key=? THEN value END),'')
			FROM archive_metadata`),
			conversationPolicyActivityDirtyPrefix+idStr,
			conversationPolicyFutureActivityPrefix+idStr,
		).Scan(&raw, &attribution, &recorded, &previousFingerprint, &revision, &singleDirtyVal, &singleFutureVal)
		if err != nil {
			return need, err
		}
	} else {
		err := q.QueryRowContext(ctx, `SELECT
			COALESCE(MAX(CASE WHEN key='`+conversationPolicySettingsKey+`' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
			COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN value END),''),
			COALESCE(MAX(CASE WHEN key='`+conversationPolicyRevisionKey+`' THEN CAST(value AS BIGINT) END),0)
			FROM archive_metadata`).Scan(&raw, &attribution, &recorded, &previousFingerprint, &revision)
		if err != nil {
			return need, err
		}
	}
	settings := conversationpolicy.DefaultSettings()
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &settings); err != nil {
			return need, err
		}
		if err := settings.Validate(); err != nil {
			return need, err
		}
	}
	need.revision = revision
	drifted, err := s.conversationPolicySelfDriftedWith(ctx, q, attribution, recorded, previousFingerprint)
	if err != nil {
		return need, err
	}
	if drifted {
		need.selfDrifted = true
		return need, nil
	}

	dirty := make(map[int64]activityDirtyState)
	futureDue := make(map[int64]bool)
	if len(roomIDs) == 1 {
		if singleDirtyVal != "" {
			dirty[roomIDs[0]] = parseConversationPolicyActivityDirtyValue(singleDirtyVal)
		}
		if singleFutureVal != "" {
			ts, tsErr := parseConversationPolicyFutureActivityTime(singleFutureVal)
			if tsErr != nil || !now.Before(ts) {
				futureDue[roomIDs[0]] = true
			}
		}
	} else {
		keys := make([]string, 0, 2*len(roomIDs))
		for _, id := range roomIDs {
			idStr := strconv.FormatInt(id, 10)
			keys = append(keys, conversationPolicyActivityDirtyPrefix+idStr, conversationPolicyFutureActivityPrefix+idStr)
		}
		if err := queryInChunksContext(ctx, q, keys, nil, `SELECT key, value FROM archive_metadata WHERE key IN (%s)`, func(rows *loggedRows) error {
			var key, value string
			if scanErr := rows.Scan(&key, &value); scanErr != nil {
				return scanErr
			}
			switch {
			case strings.HasPrefix(key, conversationPolicyActivityDirtyPrefix):
				id, parseErr := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyActivityDirtyPrefix), 10, 64)
				if parseErr != nil {
					return fmt.Errorf("invalid activity dirty key: %w", parseErr)
				}
				dirty[id] = dirty[id].merge(parseConversationPolicyActivityDirtyValue(value))
			case strings.HasPrefix(key, conversationPolicyFutureActivityPrefix):
				id, parseErr := strconv.ParseInt(strings.TrimPrefix(key, conversationPolicyFutureActivityPrefix), 10, 64)
				if parseErr != nil {
					return fmt.Errorf("invalid future activity key: %w", parseErr)
				}
				ts, tsErr := parseConversationPolicyFutureActivityTime(value)
				if tsErr != nil || !now.Before(ts) {
					futureDue[id] = true
				}
			}
			return nil
		}); err != nil {
			return need, err
		}
	}

	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, q, settings, roomIDs)
	if err != nil {
		return need, err
	}
	need.fullScan = make(map[int64]bool)
	for _, c := range candidates {
		id := c.row.ConversationID
		// Activity later than now means the clock moved backward. Only a full
		// rescan can lower it to what is eligible now.
		if futureDue[id] || c.row.LastActivity.After(now) {
			need.fullScan[id] = true
			need.ids = append(need.ids, id)
			continue
		}
		if st := dirty[id]; st.kind == activityDirtyFull || st.kind == activityDirtySince {
			need.ids = append(need.ids, id)
			continue
		}
		_, changed, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
		if evalErr != nil {
			return need, evalErr
		}
		if changed {
			need.ids = append(need.ids, id)
		}
	}
	return need, nil
}

// conversationPolicySelfDriftedWith reports whether the account-owner
// fingerprint differs from the recorded one. Identity revisions also move for
// unrelated people and links, so a moved revision only triggers the
// fingerprint comparison.
func (s *Store) conversationPolicySelfDriftedWith(ctx context.Context, q accountIdentityQuerier, attribution, recorded, previousFingerprint string) (bool, error) {
	if previousFingerprint != "" && attribution == recorded {
		return false, nil
	}
	current, err := s.conversationPolicySelfFingerprintWith(ctx, q)
	if err != nil {
		return false, err
	}
	if previousFingerprint == "" {
		return current != emptyConversationPolicySelfFingerprint, nil
	}
	return current != previousFingerprint, nil
}

type conversationPolicyCandidate struct {
	row ConversationPolicy
	old string
}

func (s *Store) loadConversationPolicyCandidatesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	settings conversationpolicy.Settings,
	ids []int64,
) ([]conversationPolicyCandidate, error) {
	var candidates []conversationPolicyCandidate
	queryCandidates := func(roomIDs []int64) error {
		var filter string
		var args []any
		if ids != nil {
			marks, bindIDs := sortedIDPlaceholders(roomIDs)
			if len(bindIDs) == 0 {
				return nil
			}
			filter = " WHERE c.id IN (" + marks + ")"
			args = bindIDs
		} else {
			// Select managed room IDs before joining their details. Combining
			// source types and saved tiers in one OR makes PostgreSQL visit
			// every email thread, even when none has policy state.
			// Keep prior cold exceptions discoverable after config removal.
			var filterBuilder strings.Builder
			filterBuilder.WriteString(` WHERE c.id IN (
				SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
				WHERE owner.source_type IN ('beeper','slack','slackdump','discord','teams')
				UNION SELECT conversation_id FROM conversation_policy WHERE COALESCE(override_tier,'')<>'' OR effective_tier='cold'`)
			for _, override := range settings.Overrides {
				filterBuilder.WriteString(` UNION SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
					WHERE owner.source_type=? AND owner.identifier=? AND managed.source_conversation_id=?`)
				args = append(args, override.SourceType, override.SourceIdentifier, override.ConversationID)
			}
			filterBuilder.WriteByte(')')
			filter = filterBuilder.String()
		}
		rows, err := q.QueryContext(ctx, s.Rebind(`SELECT c.id,c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),COALESCE(c.participant_count,0),(SELECT COUNT(DISTINCT cp.participant_id) FROM conversation_participants cp WHERE cp.conversation_id=c.id),COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(p.effective_tier,''),COALESCE(p.override_tier,''),p.last_activity_at FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN conversation_policy p ON p.conversation_id=c.id`+filter+` ORDER BY c.id`), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c conversationPolicyCandidate
			var observed int
			var metadata string
			var activity nullableTimestamp
			if err := rows.Scan(&c.row.ConversationID, &c.row.SourceID, &c.row.SourceType, &c.row.SourceIdentifier, &c.row.ProviderID, &c.row.Participants, &observed, &metadata, &c.old, &c.row.Override, &activity); err != nil {
				_ = rows.Close()
				return err
			}
			record := decodeMembershipRecord(metadata)
			c.row.KnownSize = record.counted && !record.unknown && !record.repairPending && record.memberCount >= 0
			c.row.Participants = max(0, attachmentPolicyParticipantCount(c.row.SourceType, max(c.row.Participants, observed), metadata))
			if activity.Valid {
				c.row.LastActivity = activity.Time
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		return rows.Close()
	}
	if ids == nil {
		if err := queryCandidates(nil); err != nil {
			return nil, err
		}
		return candidates, nil
	}
	roomIDs := slices.Clone(ids)
	slices.Sort(roomIDs)
	roomIDs = slices.Compact(roomIDs)
	for start := 0; start < len(roomIDs); start += conversationPolicyRoomBatchSize {
		end := min(start+conversationPolicyRoomBatchSize, len(roomIDs))
		if err := queryCandidates(roomIDs[start:end]); err != nil {
			return nil, err
		}
	}
	return candidates, nil
}

func evaluateConversationPolicyCandidate(
	c conversationPolicyCandidate,
	settings conversationpolicy.Settings,
	now time.Time,
) (conversationpolicy.Tier, bool, error) {
	tier := conversationpolicy.Full
	override := c.row.Override
	if override == "" {
		for _, o := range settings.Overrides {
			if o.SourceType == c.row.SourceType && o.SourceIdentifier == c.row.SourceIdentifier && o.ConversationID == c.row.ProviderID {
				override = o.Tier
				break
			}
		}
	}
	var err error
	if conversationpolicy.Supported(c.row.SourceType) {
		tier, err = conversationpolicy.Evaluate(conversationpolicy.Input{
			Participants:    c.row.Participants,
			KnownSize:       c.row.KnownSize,
			LastActivity:    c.row.LastActivity,
			MaxParticipants: settings.MaxParticipants[c.row.SourceType],
			ActivityWindow:  time.Duration(settings.ActivityWindowDays) * 24 * time.Hour,
			Now:             now,
			Override:        override,
		})
		if err != nil {
			return "", false, err
		}
	} else if override != "" {
		tier = override
	}
	if c.old == string(tier) || (c.old == "" && !conversationpolicy.Supported(c.row.SourceType) && override == "") {
		return tier, false, nil
	}
	return tier, true, nil
}

func (s *Store) ExpireConversationPolicy(ctx context.Context, now time.Time) (ConversationPolicyRefresh, error) {
	return s.refreshConversationPolicy(ctx, nil, now, false, nil)
}

// refreshConversationPolicy recomputes ids, or the whole archive when ids is
// nil. With respectDirtyStates, rooms follow their claimed hints: incremental
// hints scan new messages only, and rooms without an activity hint keep their
// stored activity unless fullScan names them.
func (s *Store) refreshConversationPolicy(ctx context.Context, ids []int64, now time.Time, respectDirtyStates bool, fullScan map[int64]bool) (ConversationPolicyRefresh, error) {
	var result ConversationPolicyRefresh
	err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		var dirtyActivityIDs []int64
		if ids == nil {
			dirtyStates, drainErr := s.drainConversationPolicyActivityDirtyTx(ctx, tx)
			if drainErr != nil {
				return drainErr
			}
			window := time.Duration(settings.ActivityWindowDays) * 24 * time.Hour
			since, checkpointErr := s.conversationPolicyActivityExpiryStartTx(ctx, tx, now, window)
			if checkpointErr != nil {
				return checkpointErr
			}
			intervalIDs, intervalErr := s.conversationPolicyActivityIDsInIntervalTx(ctx, tx, since, now)
			if intervalErr != nil {
				return intervalErr
			}
			futureRooms, futureErr := s.conversationPolicyDueFutureRoomsTx(ctx, tx, now)
			if futureErr != nil {
				return futureErr
			}
			// Consume due revisits. The full rescan below records any time that
			// is still ahead, and a deleted room's key must not stay due forever.
			futureKeys := make([]string, len(futureRooms))
			for i, id := range futureRooms {
				futureKeys[i] = conversationPolicyFutureActivityPrefix + strconv.FormatInt(id, 10)
			}
			if len(futureKeys) > 0 {
				if err := execInChunksContext(ctx, tx, futureKeys, nil, `DELETE FROM archive_metadata WHERE key IN (%s)`); err != nil {
					return err
				}
			}
			for _, id := range slices.Concat(intervalIDs, futureRooms) {
				dirtyStates[id] = activityDirtyState{kind: activityDirtyFull}
			}
			dirtyActivityIDs = slices.Sorted(maps.Keys(dirtyStates))
			if len(dirtyActivityIDs) > 0 {
				if err = s.refreshConversationActivityTx(ctx, tx, dirtyActivityIDs, dirtyStates, now); err != nil {
					return err
				}
			}
		} else {
			dirtyStates, claimErr := s.claimConversationPolicyActivityDirtyTx(ctx, tx, ids)
			if claimErr != nil {
				return claimErr
			}
			var activityStates map[int64]activityDirtyState
			if respectDirtyStates {
				activityStates = dirtyStates
				for id := range fullScan {
					activityStates[id] = activityDirtyState{kind: activityDirtyFull}
				}
			}
			if err = s.refreshConversationActivityTx(ctx, tx, ids, activityStates, now); err != nil {
				return err
			}
		}
		result, err = s.refreshConversationPolicyTx(ctx, tx, settings, ids, now, false, dirtyActivityIDs...)
		if err != nil {
			return err
		}
		if ids == nil {
			return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
		}
		return nil
	})
	return result, err
}

// refreshConversationPolicyTx always queries the unscoped archive; ids narrows
// explicit refresh work only. Nil is private whole-archive maintenance.
func (s *Store) refreshConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, ids []int64, now time.Time, settingsChanged bool, dirtyActivityIDs ...int64) (ConversationPolicyRefresh, error) {
	result := ConversationPolicyRefresh{}
	if now.IsZero() {
		return result, errors.New("policy time must be set")
	}
	selected := map[int64]bool{}
	for _, id := range ids {
		selected[id] = true
	}
	// Expiry may initialize an interrupted Persist's dirty room, while quiet
	// missing rows still initialize cold without a historical scan.
	for _, id := range dirtyActivityIDs {
		selected[id] = true
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, ids)
	if err != nil {
		return result, err
	}
	for _, c := range candidates {
		if c.old == "" && conversationpolicy.Supported(c.row.SourceType) && (settingsChanged || selected[c.row.ConversationID]) {
			var earliestFuture time.Time
			c.row.LastActivity, earliestFuture, err = s.conversationLastActivityAndFutureWith(ctx, tx, c.row.ConversationID, now)
			if err != nil {
				return result, err
			}
			if !earliestFuture.IsZero() {
				key := conversationPolicyFutureActivityPrefix + strconv.FormatInt(c.row.ConversationID, 10)
				if err := s.setConversationPolicyMetadataTx(ctx, tx, key, earliestFuture.UTC().Format(time.RFC3339Nano)); err != nil {
					return result, err
				}
			}
		}
		tier, changed, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
		if evalErr != nil {
			return result, evalErr
		}
		if !changed {
			continue
		}
		var activity any
		if !c.row.LastActivity.IsZero() {
			activity = c.row.LastActivity
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id,effective_tier,last_activity_at) VALUES(?,?,?) ON CONFLICT(conversation_id) DO UPDATE SET effective_tier=excluded.effective_tier`, c.row.ConversationID, tier, activity)
		if err != nil {
			return result, err
		}
		if err := s.enqueueConversationActivityProjectionTx(ctx, tx, c.row.ConversationID); err != nil {
			return result, fmt.Errorf("queue activity for policy conversation %d: %w", c.row.ConversationID, err)
		}
		result.ChangedConversationIDs = append(result.ChangedConversationIDs, c.row.ConversationID)
	}
	if settingsChanged || len(result.ChangedConversationIDs) > 0 {
		if err = s.bumpConversationPolicyRevision(ctx, tx); err != nil {
			return result, err
		}
		if err = s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
			return result, err
		}
		if _, err = tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_contact_state SET dirty_at=COALESCE(dirty_at,%s) WHERE dirty_at IS NULL`, s.dialect.Now())); err != nil {
			return result, err
		}
		// Rows that were already dirty are not rewritten, so their update
		// trigger does not queue a Directory refresh. Queue it directly: the
		// Directory's eligible-contact fallback must see every demotion.
		if s.withoutSyncScope().directoryProjectionReady {
			if _, err = tx.ExecContext(ctx, `INSERT INTO directory_projection_dirty(person_id)
				SELECT person_id FROM person_contact_state WHERE dirty_at IS NOT NULL
				ON CONFLICT(person_id) DO NOTHING`); err != nil {
				return result, err
			}
		}
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&result.Revision)
	return result, err
}
