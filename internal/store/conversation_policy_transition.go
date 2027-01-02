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
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

const (
	conversationPolicySettingsKey       = "conversation_policy_settings"
	conversationPolicyCleanupKey        = "conversation_policy_cleanup_revision"
	conversationPolicyCleanedKey        = "conversation_policy_cleaned_revision"
	conversationPolicyActivityExpiryKey = "conversation_policy_activity_expiry_checked_at"
	conversationPolicyRoomBatchSize     = 256
	maxPolicySnapshotAttempts           = 3
)

// errPolicySnapshotStale reports that settings or identities changed between a
// configure's read snapshot and its exclusive commit.
var errPolicySnapshotStale = errors.New("conversation policy read snapshot stale")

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
	if writableSnapshot(ctx, s.db.DB) != nil {
		err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false, false)
		})
		return result, err
	}
	return s.configureConversationPolicyTwoPhase(ctx, &settings, now)
}

// ReconfigureConversationPolicy reruns configuration with the saved settings.
// A sync that sees the owner's identities change must not write back settings
// it read earlier: the daemon may have saved reloaded ones since. The commit
// therefore applies the settings saved when it holds the exclusive lock.
func (s *Store) ReconfigureConversationPolicy(ctx context.Context, now time.Time) (ConversationPolicyRefresh, error) {
	if writableSnapshot(ctx, s.db.DB) != nil {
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
			return s.configureConversationPolicyTx(ctx, tx, settings, raw, now, &result, false, false)
		})
		return result, err
	}
	return s.configureConversationPolicyTwoPhase(ctx, nil, now)
}

// configureConversationPolicyTwoPhase computes activity in a read snapshot and
// publishes it under the exclusive lock. requested nil applies the saved
// settings. A commit that finds settings or identities changed since its
// snapshot retries; the last attempt decides again from the locked state and
// leaves rooms whose activity the snapshot cannot vouch for dirty.
func (s *Store) configureConversationPolicyTwoPhase(
	ctx context.Context, requested *conversationpolicy.Settings, now time.Time,
) (ConversationPolicyRefresh, error) {
	resolve := func(saved conversationpolicy.Settings) (conversationpolicy.Settings, string, error) {
		if requested != nil {
			return normalizedConversationPolicySettings(*requested)
		}
		return normalizedConversationPolicySettings(saved)
	}
	for attempt := range maxPolicySnapshotAttempts {
		final := attempt == maxPolicySnapshotAttempts-1
		var snap policyRefreshSnapshot
		var settings conversationpolicy.Settings
		var raw, oldRaw, previousAttr, previousFingerprint, fingerprint string
		var selfChanged, changed, fastReturn bool
		var fastRevision int64
		err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
			saved, savedRaw, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			oldRaw = savedRaw
			if settings, raw, err = resolve(saved); err != nil {
				return err
			}
			snap.attribution, previousAttr, previousFingerprint, err = s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			fingerprint = previousFingerprint
			if previousAttr != snap.attribution || previousFingerprint == "" || oldRaw != raw {
				if fingerprint, err = s.conversationPolicySelfFingerprintWith(ctx, tx); err != nil {
					return err
				}
			}
			selfChanged = previousFingerprint != fingerprint
			changed = oldRaw != raw || selfChanged
			if snap.dirtyHints, err = loadConversationPolicyDirtyHintsWith(ctx, tx, nil); err != nil {
				return err
			}
			if !changed && len(snap.dirtyHints) == 0 && previousAttr == snap.attribution && previousFingerprint != "" {
				fastReturn = true
				fastRevision, err = conversationPolicyRevisionWith(ctx, tx)
				return err
			}
			if !changed && len(snap.dirtyHints) == 0 {
				return nil
			}
			var targetIDs []int64
			if !changed {
				targetIDs = slices.Sorted(maps.Keys(snap.dirtyHints))
			}
			return s.preparePolicySnapshotWith(ctx, tx, targetIDs, settings, now, changed, selfChanged, &snap)
		})
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
		if fastReturn {
			return ConversationPolicyRefresh{Revision: fastRevision}, nil
		}

		var result ConversationPolicyRefresh
		var skipped []int64
		err = s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			curSaved, curOldRaw, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			curAttr, curPrevAttr, curPrevFP, err := s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			stale := curOldRaw != oldRaw || curAttr != snap.attribution || curPrevAttr != previousAttr || curPrevFP != previousFingerprint
			if stale && !final {
				return errPolicySnapshotStale
			}
			curSettings, curRaw := settings, raw
			curFingerprint, curSelfChanged, curChanged := fingerprint, selfChanged, changed
			if stale {
				// Settings or identities kept moving. Decide again from this
				// transaction's state, which needs no message scan; rooms whose
				// activity the snapshot cannot vouch for stay dirty.
				if curSettings, curRaw, err = resolve(curSaved); err != nil {
					return err
				}
				curFingerprint = curPrevFP
				if curPrevAttr != curAttr || curPrevFP == "" || curOldRaw != curRaw {
					if curFingerprint, err = s.conversationPolicySelfFingerprintWith(ctx, tx); err != nil {
						return err
					}
				}
				curSelfChanged = curPrevFP != curFingerprint
				curChanged = curOldRaw != curRaw || curSelfChanged
			}
			var targetIDs []int64
			if !curChanged {
				curDirty, err := loadConversationPolicyDirtyHintsWith(ctx, tx, nil)
				if err != nil {
					return err
				}
				if len(curDirty) == 0 {
					// Only the attribution revision moved, with an identical
					// self fingerprint.
					if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", curAttr); err != nil {
						return err
					}
					result.Revision, err = conversationPolicyRevisionWith(ctx, tx)
					return err
				}
				targetIDs = slices.Sorted(maps.Keys(curDirty))
			}
			result, skipped, err = s.commitPolicySnapshotTx(ctx, tx, targetIDs, curSettings, now, curChanged, curSelfChanged, &snap, stale, false)
			if err != nil {
				return err
			}
			if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", curAttr); err != nil {
				return err
			}
			if curSelfChanged {
				if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_self_attribution_fingerprint", curFingerprint); err != nil {
					return err
				}
			}
			if !curChanged {
				return nil
			}
			if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicySettingsKey, curRaw); err != nil {
				return err
			}
			if !curSelfChanged {
				return nil
			}
			if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_activity_dirty_revision", curAttr); err != nil {
				return err
			}
			return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
		})
		if errors.Is(err, errPolicySnapshotStale) {
			continue
		}
		if err != nil || len(skipped) == 0 {
			return result, err
		}
		more, err := s.refreshConversationPolicy(ctx, skipped, now)
		return mergeConversationPolicyRefresh(result, more), err
	}
	return ConversationPolicyRefresh{}, errors.New("configure conversation policy: exhausted snapshot retries")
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
	// Configuration recomputes self attribution when an identity revision
	// moved since the last pass, or when no fingerprint was recorded yet.
	// Read all archive_metadata gates together with source/policy presence so
	// archives with no managed chat rooms avoid scanning conversations.
	var stored, attribution, recorded, expiryRaw string
	var fingerprinted, hasDirty, backfilled, slackBackfilled, hasSlackSources, hasSupportedSources, hasPolicyRows bool
	err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(CASE WHEN key='`+conversationPolicySettingsKey+`' THEN value END),''),
		COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
		COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
		COUNT(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN 1 END) > 0,
		COALESCE(MAX(CASE WHEN key='`+conversationPolicyActivityExpiryKey+`' THEN value END),''),
		COUNT(CASE WHEN key LIKE 'conversation_policy_activity_dirty:%' AND NOT `+dirtyIsTierSQL+` THEN 1 END) > 0,
		COUNT(CASE WHEN key='`+conversationPolicyFutureActivityBackfillKey+`' THEN 1 END) > 0,
		COUNT(CASE WHEN key='conversation_policy_slack_owner_backfilled' THEN 1 END) > 0,
		EXISTS(SELECT 1 FROM sources WHERE source_type IN ('slack','slackdump')),
		EXISTS(SELECT 1 FROM sources WHERE source_type IN ('beeper','slack','slackdump','discord','teams')),
		EXISTS(SELECT 1 FROM conversation_policy)
		FROM archive_metadata`).Scan(&stored, &attribution, &recorded, &fingerprinted, &expiryRaw, &hasDirty, &backfilled, &slackBackfilled, &hasSlackSources, &hasSupportedSources, &hasPolicyRows)
	if err != nil {
		return true, err
	}
	if stored != raw || attribution != recorded || !fingerprinted || expiryRaw == "" || hasDirty {
		return true, nil
	}
	if hasSlackSources && !slackBackfilled {
		return true, nil
	}
	// Expiry records rooms whose activity predates future-activity keys once.
	if hasSupportedSources && hasPolicyRows && !backfilled {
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
	err = tx.QueryRowContext(ctx, s.Rebind(crossed), lower, upper).Scan(&pending)
	return pending, err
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
	rows, err := tx.QueryContext(ctx, `SELECT key FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%' AND `+dirtyIsTierSQL)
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

func (s *Store) readPolicyAttributionMetaWith(ctx context.Context, q contextStatementQuerier) (attribution, previous, previousFingerprint string, err error) {
	err = q.QueryRowContext(ctx, `SELECT
		COALESCE(MAX(CASE WHEN key='identity_revision' THEN value END),'0') || ':' || COALESCE(MAX(CASE WHEN key='account_identity_revision' THEN value END),'0'),
		COALESCE(MAX(CASE WHEN key='conversation_policy_attribution_revision' THEN value END),''),
		COALESCE(MAX(CASE WHEN key='conversation_policy_self_attribution_fingerprint' THEN value END),'')
		FROM archive_metadata`).Scan(&attribution, &previous, &previousFingerprint)
	return attribution, previous, previousFingerprint, err
}

// configureConversationPolicyTx configures policy inside a transaction that
// already holds the exclusive lock. It never reads room history there: rooms
// whose activity needs a read get a full hint, and the next refresh computes
// them in a read snapshot.
func (s *Store) configureConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, raw string, now time.Time, result *ConversationPolicyRefresh, forceSelfCheck, nonPolicyLifecycle bool) error {
	_, old, err := s.conversationPolicySettingsTx(ctx, tx)
	if err != nil {
		return err
	}
	attribution, previous, previousFingerprint, err := s.readPolicyAttributionMetaWith(ctx, tx)
	if err != nil {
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
	dirty, err := claimConversationPolicyActivityDirtyTx(ctx, tx, nil)
	if err != nil {
		return err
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
			*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, conversationPolicyRefreshPlan{
				ids:                slices.Sorted(maps.Keys(dirty)),
				dirtyHints:         dirty,
				nonPolicyLifecycle: nonPolicyLifecycle,
			})
			return err
		}
		result.Revision, err = conversationPolicyRevisionWith(ctx, tx)
		return err
	}
	if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicySettingsKey, raw); err != nil {
		return err
	}
	if selfChanged {
		if err = s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_activity_dirty_revision", attribution); err != nil {
			return err
		}
	}
	*result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, conversationPolicyRefreshPlan{
		settingsChanged:    true,
		recomputeAll:       selfChanged,
		dirtyHints:         dirty,
		nonPolicyLifecycle: nonPolicyLifecycle,
	})
	if err != nil {
		return err
	}
	if selfChanged {
		return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

func (s *Store) ExpireConversationPolicy(ctx context.Context, now time.Time) (ConversationPolicyRefresh, error) {
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	return s.refreshConversationPolicyRooms(ctx, nil, now, nil)
}

// Recheck owner mappings that older versions could reassign without advancing
// the identity revision. Keep the recorded revision current when nothing moved.
func (s *Store) backfillSlackOwnerRevisionTx(ctx context.Context, tx *loggedTx) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value)
		SELECT 'conversation_policy_slack_owner_backfilled','1'
		WHERE EXISTS (SELECT 1 FROM sources WHERE source_type IN ('slack','slackdump'))
		ON CONFLICT(key) DO NOTHING`)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil || inserted == 0 {
		return err
	}
	attribution, recorded, previousFingerprint, err := s.readPolicyAttributionMetaWith(ctx, tx)
	if err != nil {
		return err
	}
	fingerprint, err := s.conversationPolicySelfFingerprintWith(ctx, tx)
	if err != nil {
		return err
	}
	if _, err = s.bumpIdentityRevisionContext(ctx, tx); err != nil {
		return err
	}
	if attribution == recorded && previousFingerprint != "" && fingerprint == previousFingerprint {
		attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, tx)
		if err != nil {
			return err
		}
		return s.setConversationPolicyMetadataTx(ctx, tx, "conversation_policy_attribution_revision", attribution)
	}
	return nil
}

// refreshConversationPolicy refreshes ids, or the whole archive when ids is
// nil, following each room's pending hints.
func (s *Store) refreshConversationPolicy(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	return s.refreshConversationPolicyRooms(ctx, ids, now, nil)
}

// refreshConversationPolicyRooms refreshes ids, or the whole archive when ids
// is nil. Rooms follow their pending hints, and fullIDs are recomputed in full.
func (s *Store) refreshConversationPolicyRooms(ctx context.Context, ids []int64, now time.Time, fullIDs map[int64]bool) (ConversationPolicyRefresh, error) {
	if writableSnapshot(ctx, s.db.DB) != nil {
		var result ConversationPolicyRefresh
		err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
			settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			dirty, err := claimConversationPolicyActivityDirtyTx(ctx, tx, ids)
			if err != nil {
				return err
			}
			plan := conversationPolicyRefreshPlan{ids: ids, dirtyHints: dirty, fullIDs: fullIDs}
			var backfill bool
			if ids == nil {
				if plan.fullIDs, backfill, err = s.conversationPolicyFutureBackfillWith(ctx, tx, settings, now); err != nil {
					return err
				}
			}
			result, err = s.refreshConversationPolicyTx(ctx, tx, settings, now, plan)
			if err != nil || ids != nil {
				return err
			}
			if backfill {
				if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyFutureActivityBackfillKey, "1"); err != nil {
					return err
				}
			}
			if err = s.backfillSlackOwnerRevisionTx(ctx, tx); err != nil {
				return err
			}
			return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
		})
		return result, err
	}

	// Each pass computes activity outside the exclusive lock. Rooms that a
	// concurrent writer changed after that read keep their dirty hints, and
	// the next pass reads only them again.
	var total ConversationPolicyRefresh
	for range maxPolicySnapshotAttempts {
		result, skipped, err := s.refreshConversationPolicyPass(ctx, ids, now, fullIDs)
		total = mergeConversationPolicyRefresh(total, result)
		if err != nil || len(skipped) == 0 {
			return total, err
		}
		// A skipped room that needed a full recompute now carries a full hint.
		ids, fullIDs = skipped, nil
	}
	// Rooms still contended keep their hints for the next refresh.
	return total, nil
}

func (s *Store) refreshConversationPolicyPass(ctx context.Context, ids []int64, now time.Time, fullIDs map[int64]bool) (ConversationPolicyRefresh, []int64, error) {
	var snap policyRefreshSnapshot
	readSnapshot := true
	if ids != nil {
		// Inspect a scoped refresh without opening a transaction: clean rooms
		// return with no transaction, and tier-only work goes straight to the
		// write transaction.
		var err error
		snap.settings, snap.settingsRaw, err = s.conversationPolicySettingsWith(ctx, s.db)
		if err != nil {
			return ConversationPolicyRefresh{}, nil, err
		}
		snap.attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, s.db)
		if err != nil {
			return ConversationPolicyRefresh{}, nil, err
		}
		if snap.dirtyHints, err = loadConversationPolicyDirtyHintsWith(ctx, s.db, ids); err != nil {
			return ConversationPolicyRefresh{}, nil, err
		}
		snap.fullIDs = fullIDs
		if _, _, err = s.planPolicySnapshotRoomsWith(ctx, s.db, ids, snap.settings, now, false, false, &snap); err != nil {
			return ConversationPolicyRefresh{}, nil, err
		}
		if !snap.hasWork {
			revision, err := conversationPolicyRevisionWith(ctx, s.db)
			return ConversationPolicyRefresh{Revision: revision}, nil, err
		}
		readSnapshot = len(snap.rooms) > 0
	}

	if readSnapshot {
		snap = policyRefreshSnapshot{}
		var fastReturn bool
		var fastRevision int64
		err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
			var err error
			snap.settings, snap.settingsRaw, err = s.conversationPolicySettingsTx(ctx, tx)
			if err != nil {
				return err
			}
			snap.attribution, _, _, err = s.readPolicyAttributionMetaWith(ctx, tx)
			if err != nil {
				return err
			}
			if snap.dirtyHints, err = loadConversationPolicyDirtyHintsWith(ctx, tx, ids); err != nil {
				return err
			}
			snap.fullIDs = fullIDs
			if ids == nil {
				if snap.fullIDs, snap.backfill, err = s.conversationPolicyFutureBackfillWith(ctx, tx, snap.settings, now); err != nil {
					return err
				}
			}
			if err = s.preparePolicySnapshotWith(ctx, tx, ids, snap.settings, now, false, false, &snap); err != nil {
				return err
			}
			if ids != nil && !snap.hasWork {
				fastReturn = true
				fastRevision, err = conversationPolicyRevisionWith(ctx, tx)
				return err
			}
			return nil
		})
		if err != nil || fastReturn {
			return ConversationPolicyRefresh{Revision: fastRevision}, nil, err
		}
	}

	var result ConversationPolicyRefresh
	var skipped []int64
	err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		settings, settingsRaw, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		attribution, _, _, err := s.readPolicyAttributionMetaWith(ctx, tx)
		if err != nil {
			return err
		}
		// Settings do not change activity. A self-attribution change can, so
		// then no precomputed room is trusted. The snapshot's work set holds
		// only while settings and attribution are unchanged; otherwise the
		// commit falls back to every managed room.
		attributionChanged := attribution != snap.attribution
		scopeToWork := settingsRaw == snap.settingsRaw && !attributionChanged
		result, skipped, err = s.commitPolicySnapshotTx(ctx, tx, ids, settings, now, false, false, &snap, attributionChanged, scopeToWork)
		if err != nil || ids != nil {
			return err
		}
		if snap.backfill && slices.ContainsFunc(skipped, func(id int64) bool { return snap.fullIDs[id] }) {
			// The backfill bounds its scan by the expiry checkpoint. Advancing
			// the checkpoint now would hide the skipped rooms' activity from
			// the next backfill pass.
			return nil
		}
		if snap.backfill {
			if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyFutureActivityBackfillKey, "1"); err != nil {
				return err
			}
		}
		if err = s.backfillSlackOwnerRevisionTx(ctx, tx); err != nil {
			return err
		}
		return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyActivityExpiryKey, now.UTC().Format(time.RFC3339Nano))
	})
	return result, skipped, err
}

// conversationPolicyFutureBackfillWith returns the rooms the one-time
// future-activity backfill must recompute, and whether the backfill is still
// pending. Archives classified before future-activity keys existed have no
// record of activity dated after their last expiry check: neither the
// future-dated activity they still need a key for, nor activity that became
// current while an earlier version kept the archive. A full recompute of every
// classified room with a message after that checkpoint records both. Without
// a usable checkpoint the bound falls back to the activity window. The scan
// runs once per archive, and widening the bound by a second can only add
// rooms, never miss one.
func (s *Store) conversationPolicyFutureBackfillWith(
	ctx context.Context, q accountIdentityQuerier, settings conversationpolicy.Settings, now time.Time,
) (map[int64]bool, bool, error) {
	var done bool
	var checkpointRaw string
	if err := q.QueryRowContext(ctx, s.Rebind(`SELECT
		EXISTS(SELECT 1 FROM archive_metadata WHERE key=?),
		COALESCE((SELECT value FROM archive_metadata WHERE key=?),'')`),
		conversationPolicyFutureActivityBackfillKey, conversationPolicyActivityExpiryKey).Scan(&done, &checkpointRaw); err != nil {
		return nil, false, err
	}
	if done {
		return nil, false, nil
	}
	since := now.Add(-time.Duration(settings.ActivityWindowDays) * 24 * time.Hour)
	if checkpointRaw != "" {
		checkpoint, err := parseConversationPolicyActivityExpiryCheckpoint(checkpointRaw)
		if err != nil {
			return nil, false, err
		}
		if !checkpoint.After(now) {
			since = checkpoint
		}
	}
	const timestamp = "COALESCE(m.sent_at,m.received_at,m.internal_date)"
	after := timestamp + " > ?"
	if !s.IsPostgreSQL() {
		after = "julianday(" + timestamp + ") > julianday(?)"
	}
	rows, err := q.QueryContext(ctx, s.Rebind(`SELECT c.id FROM conversations c
		JOIN sources src ON src.id=c.source_id
		JOIN conversation_policy policy ON policy.conversation_id=c.id
		WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams')
		  AND EXISTS(SELECT 1 FROM messages m WHERE m.conversation_id=c.id AND m.source_id=c.source_id AND `+after+`)`),
		since.Add(-time.Second).UTC())
	if err != nil {
		return nil, false, fmt.Errorf("find conversation activity since the expiry checkpoint: %w", err)
	}
	defer func() { _ = rows.Close() }()
	full := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		full[id] = true
	}
	return full, true, rows.Err()
}

func mergeConversationPolicyRefresh(a, b ConversationPolicyRefresh) ConversationPolicyRefresh {
	changed := append(slices.Clone(a.ChangedConversationIDs), b.ChangedConversationIDs...)
	slices.Sort(changed)
	return ConversationPolicyRefresh{Revision: max(a.Revision, b.Revision), ChangedConversationIDs: slices.Compact(changed)}
}

// RefreshConversationPolicy recomputes ids in full and re-evaluates their
// tiers. Each room's activity is read outside the exclusive policy lock.
func (s *Store) RefreshConversationPolicy(ctx context.Context, ids []int64, now time.Time) (ConversationPolicyRefresh, error) {
	if len(ids) == 0 {
		revision, err := s.ConversationPolicyRevision(ctx)
		return ConversationPolicyRefresh{Revision: revision}, err
	}
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	roomIDs := slices.Clone(ids)
	slices.Sort(roomIDs)
	roomIDs = slices.Compact(roomIDs)
	full := make(map[int64]bool, len(roomIDs))
	for _, id := range roomIDs {
		full[id] = true
	}
	return s.refreshConversationPolicyRooms(ctx, roomIDs, now, full)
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
		return s.ReconfigureConversationPolicy(ctx, now)
	}
	if len(need.ids) == 0 {
		return ConversationPolicyRefresh{Revision: need.revision}, nil
	}
	return s.refreshConversationPolicyRooms(ctx, need.ids, now, need.fullScan)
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
		if err := queryInChunksContext(ctx, q, keys, nil, `SELECT key, value FROM archive_metadata WHERE key IN (%s)`, func(rows *sqltrace.Rows) error {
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

type candidateActivityAction uint8

const (
	candidateActivityKeep candidateActivityAction = iota
	candidateActivityIncremental
	candidateActivityFull
)

// policyRefreshSnapshot is the state a refresh reads, and the activity it
// computes, outside the exclusive policy lock.
type policyRefreshSnapshot struct {
	settings    conversationpolicy.Settings
	settingsRaw string
	attribution string
	dirtyHints  map[int64]activityDirtyState
	future      map[int64]time.Time
	// fullIDs are rooms recomputed in full whatever their hints, such as the
	// one-time future-activity backfill; backfill reports that it is pending.
	fullIDs     map[int64]bool
	backfill    bool
	actions     map[int64]candidateActivityAction
	precomputed map[int64]conversationPolicyActivityResult
	rooms       map[int64]conversationPolicyActivityRoom
	// saved is each computed room's policy row as the snapshot read it. A
	// refresh that commits in between can publish newer activity and claim
	// the room's hint, leaving the hint unchanged; the commit compares this
	// instead.
	saved   map[int64]policySavedActivity
	hasWork bool
	// workIDs are the rooms a whole-archive pass must touch: rooms it
	// recomputes, rooms whose tier changes, rooms with a pending hint, and
	// rooms whose future-activity key outlived them. Rooms outside it need no
	// write, and a writer that changes one after the snapshot leaves a hint
	// for the next refresh, so the exclusive commit reloads only these rooms.
	workIDs []int64
}

func (s *Store) planPolicySnapshotRoomsWith(
	ctx context.Context,
	q accountIdentityQuerier,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
) ([]conversationPolicyActivityRoom, map[int64]conversationPolicyCandidate, error) {
	var err error
	snap.future, err = loadConversationPolicyFutureActivityWith(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, q, settings, ids)
	if err != nil {
		return nil, nil, err
	}
	plan := conversationPolicyRefreshPlan{
		ids:             ids,
		settingsChanged: settingsChanged,
		recomputeAll:    recomputeAll,
		dirtyHints:      snap.dirtyHints,
		future:          snap.future,
		fullIDs:         snap.fullIDs,
	}
	snap.actions = make(map[int64]candidateActivityAction, len(candidates))
	snap.rooms = make(map[int64]conversationPolicyActivityRoom)
	snap.saved = make(map[int64]policySavedActivity)
	var activityRooms []conversationPolicyActivityRoom
	candidateByID := make(map[int64]conversationPolicyCandidate, len(candidates))
	snap.hasWork = len(snap.dirtyHints) > 0 || settingsChanged
	wholeArchive := ids == nil
	var work []int64
	for _, c := range candidates {
		id := c.row.ConversationID
		candidateByID[id] = c
		action := planCandidateActivity(c, now, plan)
		snap.actions[id] = action
		switch action {
		case candidateActivityFull, candidateActivityIncremental:
			snap.hasWork = true
			room := c.activityRoom()
			snap.rooms[id] = room
			snap.saved[id] = c.savedPolicy()
			if action == candidateActivityIncremental {
				room.sinceID = snap.dirtyHints[id].sinceID
			}
			activityRooms = append(activityRooms, room)
			work = append(work, id)
		case candidateActivityKeep:
			if !snap.hasWork || wholeArchive {
				_, changed, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
				if evalErr != nil {
					return nil, nil, evalErr
				}
				if changed {
					snap.hasWork = true
					work = append(work, id)
				}
			}
		}
	}
	if wholeArchive {
		for id := range snap.dirtyHints {
			work = append(work, id)
		}
		for id := range snap.future {
			if _, exists := candidateByID[id]; !exists {
				work = append(work, id)
			}
		}
		slices.Sort(work)
		snap.workIDs = slices.Compact(work)
	}
	return activityRooms, candidateByID, nil
}

func (s *Store) preparePolicySnapshotWith(
	ctx context.Context,
	q accountIdentityQuerier,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
) error {
	activityRooms, candidateByID, err := s.planPolicySnapshotRoomsWith(ctx, q, ids, settings, now, settingsChanged, recomputeAll, snap)
	if err != nil || len(activityRooms) == 0 {
		return err
	}
	snap.precomputed, err = s.computeCandidateActivitiesWith(ctx, q, activityRooms, snap.actions, candidateByID, snap.future, now)
	return err
}

// computeCandidateActivitiesWith computes the planned rooms' activity. An
// incremental room read only its new messages, so its result starts from its
// saved activity and future-activity time.
func (s *Store) computeCandidateActivitiesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	rooms []conversationPolicyActivityRoom,
	actions map[int64]candidateActivityAction,
	candidateByID map[int64]conversationPolicyCandidate,
	future map[int64]time.Time,
	now time.Time,
) (map[int64]conversationPolicyActivityResult, error) {
	computed, err := s.computeConversationActivitiesWith(ctx, q, rooms, now)
	if err != nil {
		return nil, err
	}
	results := make(map[int64]conversationPolicyActivityResult, len(rooms))
	for _, room := range rooms {
		id := room.id
		res := computed[id]
		if actions[id] == candidateActivityIncremental {
			base := conversationPolicyActivityResult{latest: candidateByID[id].row.LastActivity, future: future[id]}
			res = mergeActivityResult(base, res)
		}
		results[id] = res
	}
	return results, nil
}

// commitPolicySnapshotTx publishes activity computed in snap under the
// exclusive policy lock and never reads room history itself. A room whose
// precomputed activity no longer matches its dirty hint, its activity inputs,
// its saved activity, or the action the current state requires is skipped:
// it keeps its tier, saved activity, and dirty hint (or gains a full hint),
// and its ID is returned so the caller can read it again outside the lock.
// invalidate distrusts every precomputed room.
func (s *Store) commitPolicySnapshotTx(
	ctx context.Context,
	tx *loggedTx,
	ids []int64,
	settings conversationpolicy.Settings,
	now time.Time,
	settingsChanged, recomputeAll bool,
	snap *policyRefreshSnapshot,
	invalidate bool,
	scopeToWork bool,
) (ConversationPolicyRefresh, []int64, error) {
	// A whole-archive pass keeps whole-archive planning (plan.ids stays nil)
	// but reloads only the rooms its snapshot found work for, so the exclusive
	// commit is bounded by changed rooms rather than archive size.
	loadIDs := ids
	if ids == nil && scopeToWork {
		loadIDs = snap.workIDs
		if loadIDs == nil {
			loadIDs = []int64{}
		}
	}
	curDirty, err := loadConversationPolicyDirtyHintsWith(ctx, tx, loadIDs)
	if err != nil {
		return ConversationPolicyRefresh{}, nil, err
	}
	curFuture, err := loadConversationPolicyFutureActivityWith(ctx, tx, loadIDs)
	if err != nil {
		return ConversationPolicyRefresh{}, nil, err
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, loadIDs)
	if err != nil {
		return ConversationPolicyRefresh{}, nil, err
	}
	plan := conversationPolicyRefreshPlan{
		ids:             ids,
		settingsChanged: settingsChanged,
		recomputeAll:    recomputeAll,
		dirtyHints:      curDirty,
		future:          curFuture,
		fullIDs:         snap.fullIDs,
	}

	expected := make(map[int64]string, len(curDirty))
	valid := make(map[int64]conversationPolicyActivityResult, len(snap.precomputed))
	skipped := make(map[int64]bool)
	// needFull are skipped rooms this pass meant to recompute in full. The
	// reason can be transient (a settings or identity change, the upgrade
	// backfill), so a pending tier or incremental hint alone would let the
	// next refresh read too little. They get a full hint.
	var needFull []int64
	fullPlanned := make(map[int64]bool)
	candidateByID := make(map[int64]conversationPolicyCandidate, len(candidates))
	for _, c := range candidates {
		id := c.row.ConversationID
		candidateByID[id] = c
		curHint := curDirty[id]
		drifted := curHint.raw != snap.dirtyHints[id].raw
		action := planCandidateActivity(c, now, plan)
		if action == candidateActivityFull {
			fullPlanned[id] = true
		}
		if action == candidateActivityFull || action == candidateActivityIncremental {
			pre, ok := snap.precomputed[id]
			snapAction := snap.actions[id]
			if ok && !invalidate && !drifted &&
				sameActivityRoom(snap.rooms[id], c.activityRoom(), now) &&
				curFuture[id].Equal(snap.future[id]) &&
				c.savedPolicy().equal(snap.saved[id]) &&
				(snapAction == action || snapAction == candidateActivityFull) {
				valid[id] = pre
				if curHint.raw != "" {
					expected[id] = curHint.raw
				}
				continue
			}
			// Computing the room here would read its history under the
			// exclusive lock. Leave it dirty for a later pass instead.
			skipped[id] = true
			if curHint.raw == "" || (action == candidateActivityFull && curHint.kind != activityDirtyFull) {
				needFull = append(needFull, id)
			}
			continue
		}
		if drifted && curHint.raw != "" {
			skipped[id] = true
			continue
		}
		if curHint.raw != "" {
			expected[id] = curHint.raw
		}
	}
	// Claim dirty keys whose room was deleted before commit.
	for id, hint := range curDirty {
		if _, exists := candidateByID[id]; !exists {
			expected[id] = hint.raw
		}
	}

	if s.policyCommitBeforeClaimHook != nil {
		s.policyCommitBeforeClaimHook()
	}
	claimed, err := claimConversationPolicyDirtyValuesTx(ctx, tx, expected)
	if err != nil {
		return ConversationPolicyRefresh{}, nil, err
	}
	for id := range expected {
		if _, exists := candidateByID[id]; exists && !claimed[id] {
			// A writer replaced this room's hint between the read and the
			// delete. Its newer hint survives.
			skipped[id] = true
			delete(valid, id)
			if fullPlanned[id] {
				needFull = append(needFull, id)
			}
		}
	}
	if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, needFull); err != nil {
		return ConversationPolicyRefresh{}, nil, err
	}
	result, err := s.applyConversationPolicyCandidatesTx(ctx, tx, settings, now, candidates, plan, valid, skipped)
	return result, slices.Sorted(maps.Keys(skipped)), err
}

type conversationPolicyRefreshPlan struct {
	ids             []int64
	settingsChanged bool
	recomputeAll    bool
	// tierOnly re-evaluates tiers from saved activity and never reads history.
	tierOnly           bool
	nonPolicyLifecycle bool
	dirtyHints         map[int64]activityDirtyState
	future             map[int64]time.Time
	fullIDs            map[int64]bool
}

type conversationPolicyCandidate struct {
	row               ConversationPolicy
	old               string
	conversationType  string
	metadata          string
	routeFailure      string
	savedActivity     nullableTimestamp
	parentProviderID  string
	inheritedOverride conversationpolicy.Tier
}

// policySavedActivity is the part of a room's policy row that a concurrent
// refresh changes when it publishes activity.
type policySavedActivity struct {
	classified bool
	activity   time.Time
}

func (c conversationPolicyCandidate) savedPolicy() policySavedActivity {
	return policySavedActivity{classified: c.old != "", activity: c.row.LastActivity}
}

func (a policySavedActivity) equal(b policySavedActivity) bool {
	return a.classified == b.classified && a.activity.Equal(b.activity)
}

func (c conversationPolicyCandidate) activityRoom() conversationPolicyActivityRoom {
	return conversationPolicyActivityRoom{
		id:               c.row.ConversationID,
		sourceID:         c.row.SourceID,
		sourceType:       c.row.SourceType,
		identifier:       c.row.SourceIdentifier,
		providerID:       c.row.ProviderID,
		conversationType: c.conversationType,
		metadata:         c.metadata,
		failure:          c.routeFailure,
	}
}

// planCandidateActivity decides how much of a room's history a refresh reads.
// Every automatically classified room keeps current activity whatever its
// tier, so a later settings, roster, or override change needs no history scan.
func planCandidateActivity(
	c conversationPolicyCandidate,
	now time.Time,
	plan conversationPolicyRefreshPlan,
) candidateActivityAction {
	if !conversationpolicy.Supported(c.row.SourceType) || plan.tierOnly {
		return candidateActivityKeep
	}
	id := c.row.ConversationID
	hint := plan.dirtyHints[id]
	future, hasFuture := plan.future[id]
	futureDue := hasFuture && !future.After(now)
	// Activity later than now means the clock moved backward. Only a full
	// rescan can lower it to what is eligible now.
	clockBackward := c.old != "" && !c.row.LastActivity.IsZero() && c.row.LastActivity.After(now)
	// Expiry still classifies a quiet room that has no policy row as cold
	// without reading its history; an explicit or settings refresh reads it.
	unclassified := c.old == "" && (plan.settingsChanged || plan.ids != nil || hint.kind >= activityDirtySince)
	if plan.recomputeAll || hint.kind == activityDirtyFull || plan.fullIDs[id] || unclassified || clockBackward || futureDue {
		return candidateActivityFull
	}
	if hint.kind == activityDirtySince {
		return candidateActivityIncremental
	}
	return candidateActivityKeep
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
			// Keep prior non-full exceptions discoverable after config removal.
			var filterBuilder strings.Builder
			filterBuilder.WriteString(` WHERE c.id IN (
				SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
				WHERE owner.source_type IN ('beeper','slack','slackdump','discord','teams')
				UNION SELECT conversation_id FROM conversation_policy WHERE COALESCE(override_tier,'')<>'' OR effective_tier<>'full'`)
			for _, override := range settings.Overrides {
				filterBuilder.WriteString(` UNION SELECT managed.id FROM conversations managed JOIN sources owner ON owner.id=managed.source_id
					WHERE owner.source_type=? AND owner.identifier=? AND managed.source_conversation_id=?`)
				args = append(args, override.SourceType, override.SourceIdentifier, override.ConversationID)
			}
			filterBuilder.WriteByte(')')
			filter = filterBuilder.String()
		}
		rows, err := q.QueryContext(ctx, s.Rebind(`SELECT c.id,c.source_id,src.source_type,src.identifier,COALESCE(c.source_conversation_id,''),c.conversation_type,COALESCE(c.participant_count,0),(SELECT COUNT(DISTINCT cp.participant_id) FROM conversation_participants cp WHERE cp.conversation_id=c.id),COALESCE(CAST(c.metadata AS TEXT),''),COALESCE(srf.failure,''),COALESCE(p.effective_tier,''),COALESCE(p.override_tier,''),p.last_activity_at FROM conversations c JOIN sources src ON src.id=c.source_id LEFT JOIN conversation_policy p ON p.conversation_id=c.id LEFT JOIN source_messaging_route_failures srf ON srf.source_id=c.source_id`+filter+` ORDER BY c.id`), args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var c conversationPolicyCandidate
			var observed int
			if err := rows.Scan(&c.row.ConversationID, &c.row.SourceID, &c.row.SourceType, &c.row.SourceIdentifier, &c.row.ProviderID, &c.conversationType, &c.row.Participants, &observed, &c.metadata, &c.routeFailure, &c.old, &c.row.Override, &c.savedActivity); err != nil {
				_ = rows.Close()
				return err
			}
			record := decodeMembershipRecord(c.metadata)
			c.row.KnownSize = record.counted && !record.unknown && !record.repairPending && record.memberCount >= 0
			c.row.Participants = max(0, attachmentPolicyParticipantCount(c.row.SourceType, max(c.row.Participants, observed), c.metadata))
			if c.savedActivity.Valid {
				c.row.LastActivity = c.savedActivity.Time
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
	} else {
		roomIDs := slices.Clone(ids)
		slices.Sort(roomIDs)
		roomIDs = slices.Compact(roomIDs)
		for start := 0; start < len(roomIDs); start += conversationPolicyRoomBatchSize {
			end := min(start+conversationPolicyRoomBatchSize, len(roomIDs))
			if err := queryCandidates(roomIDs[start:end]); err != nil {
				return nil, err
			}
		}
	}
	if err := s.populateInheritedPolicyOverridesWith(ctx, q, candidates); err != nil {
		return nil, err
	}
	return candidates, nil
}

func (s *Store) populateInheritedPolicyOverridesWith(
	ctx context.Context,
	q accountIdentityQuerier,
	candidates []conversationPolicyCandidate,
) error {
	type parentKey struct {
		sourceID   int64
		providerID string
	}
	parentKeys := make(map[parentKey]struct{})
	for i := range candidates {
		candidates[i].parentProviderID = decodeParentConversationID(candidates[i].metadata)
		if candidates[i].parentProviderID != "" && candidates[i].row.Override == "" {
			parentKeys[parentKey{
				sourceID:   candidates[i].row.SourceID,
				providerID: candidates[i].parentProviderID,
			}] = struct{}{}
		}
	}
	if len(parentKeys) == 0 {
		return nil
	}
	bySource := make(map[int64][]string)
	for k := range parentKeys {
		bySource[k.sourceID] = append(bySource[k.sourceID], k.providerID)
	}
	parentOverrides := make(map[parentKey]conversationpolicy.Tier, len(parentKeys))
	for sourceID, providerIDs := range bySource {
		slices.Sort(providerIDs)
		if err := queryInChunksContext(ctx, q, providerIDs, []any{sourceID},
			`SELECT c.source_conversation_id, COALESCE(p.override_tier, '')
			 FROM conversations c
			 JOIN conversation_policy p ON p.conversation_id = c.id
			 WHERE c.source_id = ? AND c.source_conversation_id IN (%s) AND COALESCE(p.override_tier, '') <> ''`,
			func(rows *sqltrace.Rows) error {
				var providerID, override string
				if err := rows.Scan(&providerID, &override); err != nil {
					return err
				}
				parentOverrides[parentKey{sourceID: sourceID, providerID: providerID}] = conversationpolicy.Tier(override)
				return nil
			},
		); err != nil {
			return err
		}
	}
	for i := range candidates {
		if candidates[i].parentProviderID != "" && candidates[i].row.Override == "" {
			candidates[i].inheritedOverride = parentOverrides[parentKey{
				sourceID:   candidates[i].row.SourceID,
				providerID: candidates[i].parentProviderID,
			}]
		}
	}
	return nil
}

// explicitOverride returns the tier that the user chose for the room, or for the
// room it belongs to. It is empty without such a choice.
func (c conversationPolicyCandidate) explicitOverride(settings conversationpolicy.Settings) conversationpolicy.Tier {
	configured := func(providerID string) conversationpolicy.Tier {
		for _, o := range settings.Overrides {
			if o.SourceType == c.row.SourceType && o.SourceIdentifier == c.row.SourceIdentifier && o.ConversationID == providerID {
				return o.Tier
			}
		}
		return ""
	}
	override := cmp.Or(c.row.Override, configured(c.row.ProviderID))
	if override == "" && c.parentProviderID != "" {
		override = cmp.Or(c.inheritedOverride, configured(c.parentProviderID))
	}
	return override
}

func evaluateConversationPolicyCandidate(
	c conversationPolicyCandidate,
	settings conversationpolicy.Settings,
	now time.Time,
) (conversationpolicy.Tier, bool, error) {
	tier := conversationpolicy.Full
	override := c.explicitOverride(settings)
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

// refreshConversationPolicyTx re-evaluates tiers inside the caller's exclusive
// policy transaction and never reads room history there. A room whose activity
// needs a read gets a full dirty hint instead, and the next refresh computes
// it in a read snapshot outside the lock. Until then it keeps its tier and
// saved activity; a room with no policy row is classified from its roster
// alone. plan.ids narrows the rooms; nil is whole-archive maintenance.
func (s *Store) refreshConversationPolicyTx(ctx context.Context, tx *loggedTx, settings conversationpolicy.Settings, now time.Time, plan conversationPolicyRefreshPlan) (ConversationPolicyRefresh, error) {
	if now.IsZero() {
		return ConversationPolicyRefresh{}, errors.New("policy time must be set")
	}
	var err error
	if plan.future == nil {
		plan.future, err = loadConversationPolicyFutureActivityWith(ctx, tx, plan.ids)
		if err != nil {
			return ConversationPolicyRefresh{}, err
		}
	}
	candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, plan.ids)
	if err != nil {
		return ConversationPolicyRefresh{}, err
	}
	var deferred []int64
	keepTier := make(map[int64]bool)
	for _, c := range candidates {
		if planCandidateActivity(c, now, plan) == candidateActivityKeep {
			continue
		}
		id := c.row.ConversationID
		deferred = append(deferred, id)
		if c.old != "" {
			keepTier[id] = true
		}
	}
	if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, deferred); err != nil {
		return ConversationPolicyRefresh{}, err
	}
	return s.applyConversationPolicyCandidatesTx(ctx, tx, settings, now, candidates, plan, nil, keepTier)
}

func (s *Store) applyConversationPolicyCandidatesTx(
	ctx context.Context,
	tx *loggedTx,
	settings conversationpolicy.Settings,
	now time.Time,
	candidates []conversationPolicyCandidate,
	plan conversationPolicyRefreshPlan,
	activityResults map[int64]conversationPolicyActivityResult,
	skippedActivity map[int64]bool,
) (ConversationPolicyRefresh, error) {
	result := ConversationPolicyRefresh{}
	contextualEnabled, err := s.embeddingChangeJournalEnabledTx(ctx, tx)
	if err != nil {
		return result, err
	}
	var selfIDs []int64
	var selfDisplayBefore map[int64]string
	if contextualEnabled {
		var changing []conversationPolicyCandidate
		for _, c := range candidates {
			id := c.row.ConversationID
			if skippedActivity[id] && !plan.settingsChanged {
				continue
			}
			if res, ok := activityResults[id]; ok && !skippedActivity[id] {
				c.row.LastActivity = res.latest
			}
			tier, tierChanged, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
			if evalErr != nil {
				return result, evalErr
			}
			if !tierChanged {
				continue
			}
			oldEffective := conversationpolicy.Tier(c.old)
			if oldEffective == "" {
				if conversationpolicy.Supported(c.row.SourceType) {
					oldEffective = conversationpolicy.Cold
				} else {
					oldEffective = conversationpolicy.Full
				}
			}
			if oldEffective != tier {
				changing = append(changing, c)
			}
		}
		if len(changing) > 0 {
			selfIDs, err = s.conversationPolicySelfParticipantsTx(ctx, tx, changing, now)
			if err != nil {
				return result, err
			}
			selfDisplayBefore, err = s.participantFullDisplaysTx(ctx, tx, selfIDs)
			if err != nil {
				return result, err
			}
		}
	}
	var effectiveChangedIDs []int64
	present := make(map[int64]bool, len(candidates))
	for _, c := range candidates {
		id := c.row.ConversationID
		present[id] = true
		// A skipped room's saved activity is stale by definition: its pending
		// hint has not been applied. Re-evaluating it could demote an active
		// room, so only a settings or override change re-evaluates it.
		if skippedActivity[id] && !plan.settingsChanged {
			continue
		}
		activityChanged := false
		if res, ok := activityResults[id]; ok && !skippedActivity[id] {
			activityChanged = !conversationActivityUnchanged(c.savedActivity, res.latest)
			c.row.LastActivity = res.latest
			if !plan.future[id].Equal(res.future) {
				if err := s.setConversationPolicyFutureActivityTx(ctx, tx, id, res.future); err != nil {
					return result, err
				}
			}
		}

		tier, tierChanged, evalErr := evaluateConversationPolicyCandidate(c, settings, now)
		if evalErr != nil {
			return result, evalErr
		}
		var activity any
		if !c.row.LastActivity.IsZero() {
			activity = c.row.LastActivity
		}
		if !tierChanged {
			if c.old != "" && activityChanged {
				if _, err := tx.ExecContext(ctx, `UPDATE conversation_policy SET last_activity_at=? WHERE conversation_id=?`, activity, id); err != nil {
					return result, err
				}
			}
			continue
		}
		var err error
		if c.old == "" || activityChanged {
			_, err = tx.ExecContext(ctx, `INSERT INTO conversation_policy(conversation_id,effective_tier,last_activity_at) VALUES(?,?,?) ON CONFLICT(conversation_id) DO UPDATE SET effective_tier=excluded.effective_tier, last_activity_at=excluded.last_activity_at`, id, tier, activity)
		} else {
			_, err = tx.ExecContext(ctx, `UPDATE conversation_policy SET effective_tier=? WHERE conversation_id=?`, tier, id)
		}
		if err != nil {
			return result, err
		}
		oldEffective := conversationpolicy.Tier(c.old)
		if oldEffective == "" {
			if conversationpolicy.Supported(c.row.SourceType) {
				oldEffective = conversationpolicy.Cold
			} else {
				oldEffective = conversationpolicy.Full
			}
		}
		effectiveChanged := oldEffective != tier
		// Only invalidate stored message vectors when an existing policy tier
		// changes or an implicitly-Full non-chat room is overridden. Initial
		// classification of a chat room without a policy row (c.old == "")
		// must not touch messages under the exclusive policy lock.
		if c.old != "" || !conversationpolicy.Supported(c.row.SourceType) {
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1 WHERE conversation_id=?`, id); err != nil {
				return result, err
			}
		}
		if err := s.enqueueConversationActivityProjectionTx(ctx, tx, id); err != nil {
			return result, fmt.Errorf("queue activity for policy conversation %d: %w", id, err)
		}
		result.ChangedConversationIDs = append(result.ChangedConversationIDs, id)
		if effectiveChanged {
			effectiveChangedIDs = append(effectiveChangedIDs, id)
		}
		if effectiveChanged && tier == conversationpolicy.Full {
			if err := s.reconcilePromotedConversationConflictsTx(ctx, tx, id); err != nil {
				return result, err
			}
		}
	}
	if plan.ids == nil {
		// Whole-archive candidates include every automatically classified room,
		// so a future-activity key outside them belongs to a deleted room.
		for _, id := range slices.Sorted(maps.Keys(plan.future)) {
			if !present[id] {
				if err := s.setConversationPolicyFutureActivityTx(ctx, tx, id, time.Time{}); err != nil {
					return result, err
				}
			}
		}
	}
	if plan.settingsChanged || len(result.ChangedConversationIDs) > 0 {
		if plan.settingsChanged || len(effectiveChangedIDs) > 0 {
			// Eligibility may have changed: withdraw or restore generated matches.
			if err := s.reconcileCurrentObservationIdentityMatchesTxContext(ctx, tx); err != nil {
				return result, err
			}
		}
		if err := s.bumpConversationPolicyRevision(ctx, tx); err != nil {
			return result, err
		}
		if plan.nonPolicyLifecycle {
			if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
				return result, err
			}
		} else {
			if err := s.bumpPolicyDerivedDataRevisionContext(ctx, tx); err != nil {
				return result, err
			}
		}
		// A first policy row can leave a room cold. Only a change in
		// eligibility warrants looking up contacts in the room's history.
		// Follow the message's current room, as the Directory does, even if
		// the activity projector has not caught up with a move. CROSS JOIN
		// keeps SQLite looking up links by message instead of scanning them.
		const affectedContacts = `person_id IN (
			SELECT aep.person_id FROM messages m CROSS JOIN activity_event_persons aep
			WHERE m.conversation_id IN (%s) AND aep.message_id=m.id AND aep.evidence='direct'
		)`
		if err := execInChunksContext(ctx, tx, effectiveChangedIDs, nil, `UPDATE person_contact_state
			SET dirty_at=`+s.dialect.Now()+` WHERE dirty_at IS NULL AND `+affectedContacts); err != nil {
			return result, err
		}
		// Already-dirty rows fire no update trigger. A second demotion still
		// needs to refresh their Directory contact before the projector runs.
		if s.withoutSyncScope().directoryProjectionReady {
			if err := execInChunksContext(ctx, tx, effectiveChangedIDs, nil, `INSERT INTO directory_projection_dirty(person_id)
				SELECT person_id FROM person_contact_state WHERE `+affectedContacts+`
				ON CONFLICT(person_id) DO NOTHING`); err != nil {
				return result, err
			}
		}
		if _, err := tx.ExecContext(ctx, advanceConversationPolicyCleanupSQL); err != nil {
			return result, err
		}
	}
	result.Revision, err = conversationPolicyRevisionWith(ctx, tx)
	if err != nil {
		return result, err
	}
	if len(effectiveChangedIDs) > 0 {
		participants, participantsErr := s.conversationPolicyRoomParticipantsTx(ctx, tx, effectiveChangedIDs)
		if participantsErr != nil {
			return result, participantsErr
		}
		if err = s.queueConversationPolicyPeopleRefreshTx(ctx, tx, effectiveChangedIDs, participants, result.Revision); err != nil {
			return result, err
		}
		if contextualEnabled {
			contextualParticipants := participants
			if len(selfDisplayBefore) > 0 {
				selfDisplayAfter, displayErr := s.participantFullDisplaysTx(ctx, tx, selfIDs)
				if displayErr != nil {
					return result, displayErr
				}
				contextualParticipants = make([]int64, 0, len(participants))
				for _, pid := range participants {
					if before, isSelf := selfDisplayBefore[pid]; isSelf && before == selfDisplayAfter[pid] {
						continue
					}
					contextualParticipants = append(contextualParticipants, pid)
				}
			}
			err = s.invalidateContextualParticipantMessagesTx(ctx, tx, contextualParticipants)
		}
	}
	return result, err
}

// ConversationPolicyCleanupRevision returns the durable reconciliation target.
func (s *Store) ConversationPolicyCleanupRevision(ctx context.Context) (int64, error) {
	return readArchiveMetadataRevisionContext(ctx, s.db, conversationPolicyCleanupKey, "conversation-policy cleanup")
}

// AcknowledgeConversationPolicyCleanup acknowledges only the exact completed pass.
func (s *Store) AcknowledgeConversationPolicyCleanup(ctx context.Context, expected int64) (bool, error) {
	acknowledged := false
	err := s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		var current int64
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_cleanup_revision'`).Scan(&current)
		if err != nil {
			return err
		}
		if current != expected {
			return nil
		}
		if err = s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyCleanedKey, strconv.FormatInt(expected, 10)); err != nil {
			return err
		}
		acknowledged = true
		return nil
	})
	return acknowledged, err
}

// sameActivityRoom reports whether a room's activity inputs match: its
// identity and the room-scoped self proof derived from its metadata. Other
// metadata, such as a refreshed Beeper observation time, does not change the
// computed activity.
func sameActivityRoom(a, b conversationPolicyActivityRoom, now time.Time) bool {
	return a.id == b.id &&
		a.sourceID == b.sourceID &&
		a.sourceType == b.sourceType &&
		a.identifier == b.identifier &&
		a.providerID == b.providerID &&
		a.conversationType == b.conversationType &&
		a.failure == b.failure &&
		slices.Equal(roomSelfProofIDs(a, now), roomSelfProofIDs(b, now)) &&
		roomSelfProofEligibleAt(a, now).Equal(roomSelfProofEligibleAt(b, now))
}
