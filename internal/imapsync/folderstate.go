// Package imapsync resumes IMAP syncs from the folder states saved in the
// archive and saves the states a clean sync observed.
package imapsync

import (
	"context"
	"fmt"
	"log/slog"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
)

const sourceTypeIMAP = "imap"

// configuredTrustedSentMailboxes exposes the explicit Sent-folder trust
// configured for exactly this IMAP source, keyed by its identifier (the
// ACCOUNT value printed by `msgvault list-accounts`). Trust never crosses
// accounts: another source with a same-named mailbox gets no entry. Nil-safe
// because several command tests run without a loaded global config; a
// missing entry means no explicit trust.
func configuredTrustedSentMailboxes(identifier string, cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	return cfg.Sync.TrustedIMAPSentMailboxes[identifier]
}

// loadFolderStates returns the saved per-mailbox states in the map
// form the IMAP client consumes.
func loadFolderStates(ctx context.Context, s *store.Store, sourceID int64) (map[string]imaplib.FolderState, error) {
	saved, err := s.GetIMAPFolderStates(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	knownUIDs, err := s.GetIMAPKnownUIDs(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	states := make(map[string]imaplib.FolderState, len(saved))
	for _, st := range saved {
		states[st.Mailbox] = imaplib.FolderState{
			UIDValidity:   st.UIDValidity,
			UIDNext:       st.UIDNext,
			HighestModSeq: st.HighestModSeq,
			KnownUIDs:     append([]uint32{}, knownUIDs[st.Mailbox]...),
		}
	}
	return states, nil
}

// FolderStateOptions retains saved UIDVALIDITY metadata for identity
// validation. forceRescan disables listing shortcuts without discarding it.
func FolderStateOptions(
	ctx context.Context,
	s *store.Store,
	src *store.Source,
	forceRescan bool,
	cfg *config.Config,
	logger *slog.Logger,
) []imaplib.Option {
	if src.SourceType != sourceTypeIMAP {
		return nil
	}

	var opts []imaplib.Option
	states, err := loadFolderStates(ctx, s, src.ID)
	if err != nil {
		logger.Warn("failed to load IMAP folder states", "source", src.Identifier, "error", err)
	} else if len(states) > 0 {
		opts = append(opts, imaplib.WithFolderStates(states))
	}
	opts = append(opts, imaplib.WithSourceMessageAliasLoader(
		func(mailbox string, uids []uint32) (map[string]string, error) {
			return s.GetIMAPSourceMessageAliases(ctx, src.ID, mailbox, uids)
		}), imaplib.WithStoredMembershipLoader(
		func(ctx context.Context, mailbox string, uidValidity uint32, uids []uint32) (map[uint32]imaplib.StoredMembership, error) {
			stored, err := s.GetIMAPStoredMemberships(ctx, src.ID, mailbox, uidValidity, uids)
			if err != nil {
				return nil, err
			}
			result := make(map[uint32]imaplib.StoredMembership, len(stored))
			for uid, membership := range stored {
				result[uid] = imaplib.StoredMembership{
					MessageID:       membership.MessageID,
					SourceMessageID: membership.SourceMessageID,
					Flags:           membership.Flags,
				}
			}
			return result, nil
		}), imaplib.WithRelocationCandidateLoader(
		func(ctx context.Context, lost []string) ([]imaplib.RelocationCandidate, error) {
			candidates, err := s.GetIMAPRelocationCandidatesContext(ctx, src.ID, lost)
			if err != nil {
				return nil, err
			}
			result := make([]imaplib.RelocationCandidate, 0, len(candidates))
			for _, candidate := range candidates {
				result = append(result, imaplib.RelocationCandidate{
					Target: gmail.MessageRelocationTarget{
						InternalID: candidate.ID, SourceID: candidate.SourceID,
						SourceMessageID: candidate.SourceMessageID,
						RFC822MessageID: candidate.RFC822MessageID,
					},
					Mailbox: candidate.Mailbox, UIDValidity: candidate.UIDValidity, UID: candidate.UID,
				})
			}
			return result, nil
		}),
		imaplib.WithTrustedSentMailboxes(configuredTrustedSentMailboxes(src.Identifier, cfg)))
	if forceRescan {
		opts = append(opts, imaplib.WithForceFullEnumeration())
	}
	return opts
}

func applyMailboxDeltas(
	ctx context.Context,
	s *store.Store,
	src *store.Source,
	syncRunID int64,
	deltas []imaplib.MailboxDelta,
	observations []imaplib.MembershipObservation,
	scannedOnly bool,
) error {
	type membershipKey struct {
		mailbox     string
		uidValidity uint32
		uid         uint32
	}
	normalizedObservations := make([]store.IMAPMembershipObservation, 0, len(observations))
	observationIndexes := make(map[membershipKey]int, len(observations))
	for _, observation := range observations {
		key := membershipKey{
			mailbox: observation.Mailbox, uidValidity: observation.UIDValidity, uid: observation.UID,
		}
		if index, exists := observationIndexes[key]; exists {
			existing := &normalizedObservations[index]
			if existing.CanonicalSourceMessageID == "" {
				existing.CanonicalSourceMessageID = observation.CanonicalSourceMessageID
			}
			if existing.ArchivedMessageID == 0 {
				existing.ArchivedMessageID = observation.ArchivedMessageID
			}
			if existing.RFC822MessageID == "" {
				existing.RFC822MessageID = observation.RFC822MessageID
			}
			if existing.RawSHA256 == ([32]byte{}) {
				existing.RawSHA256 = observation.RawSHA256
			}
			if existing.RawSize == 0 {
				existing.RawSize = observation.RawSize
			}
			continue
		}
		observationIndexes[key] = len(normalizedObservations)
		normalizedObservations = append(normalizedObservations, store.IMAPMembershipObservation{
			Mailbox: observation.Mailbox, UIDValidity: observation.UIDValidity, UID: observation.UID,
			SourceMessageID: observation.SourceMessageID, CanonicalSourceMessageID: observation.CanonicalSourceMessageID,
			RFC822MessageID: observation.RFC822MessageID, RawSHA256: observation.RawSHA256,
			RawSize: observation.RawSize, ArchivedMessageID: observation.ArchivedMessageID,
			Flags: append([]string(nil), observation.Flags...),
		})
	}
	byMailbox := make(map[string][]store.IMAPMembershipObservation)
	for _, observation := range normalizedObservations {
		byMailbox[observation.Mailbox] = append(byMailbox[observation.Mailbox], observation)
	}

	storeDeltas := make([]store.IMAPMailboxDelta, 0, len(deltas))
	seenMailboxes := make(map[string]struct{}, len(deltas))
	for _, delta := range deltas {
		if _, exists := seenMailboxes[delta.Mailbox]; exists {
			return fmt.Errorf("duplicate IMAP mailbox delta for %q", delta.Mailbox)
		}
		seenMailboxes[delta.Mailbox] = struct{}{}
		vanished := make([]uint32, len(delta.VanishedUIDs))
		for i, uid := range delta.VanishedUIDs {
			vanished[i] = uint32(uid)
		}
		storeDeltas = append(storeDeltas, store.IMAPMailboxDelta{
			Mailbox: delta.Mailbox,
			Trash:   delta.Trash,
			State: store.IMAPFolderState{
				Mailbox:       delta.Mailbox,
				UIDValidity:   delta.State.UIDValidity,
				UIDNext:       delta.State.UIDNext,
				HighestModSeq: delta.State.HighestModSeq,
			},
			Memberships:  byMailbox[delta.Mailbox],
			VanishedUIDs: vanished,
			KnownUIDs:    delta.State.KnownUIDs,
			Reset:        delta.Reset,
		})
		delete(byMailbox, delta.Mailbox)
	}
	for mailbox := range byMailbox {
		return fmt.Errorf("IMAP membership observation for mailbox %q has no mailbox delta", mailbox)
	}
	// A rebuilt snapshot in the saved UIDVALIDITY epoch still names the same
	// messages; a new epoch renumbers them.
	prior, err := s.GetIMAPFolderStates(ctx, src.ID)
	if err != nil {
		return fmt.Errorf("load IMAP folder states: %w", err)
	}
	epochs := make(map[string]uint32, len(prior))
	for _, state := range prior {
		epochs[state.Mailbox] = state.UIDValidity
	}
	apply := s.ApplyIMAPMailboxDeltasForSyncContext
	if scannedOnly {
		apply = s.ApplyIMAPScannedMailboxDeltasForSyncContext
	}
	if err := apply(ctx, src.ID, syncRunID, storeDeltas); err != nil {
		return err
	}
	// A failed download whose message a complete scan no longer finds is gone.
	scanned := make(map[string][]uint32, len(deltas))
	// A full topology lists every mailbox, so one it leaves out is gone.
	var current map[string]bool
	if !scannedOnly {
		current = make(map[string]bool, len(deltas))
	}
	for _, delta := range deltas {
		if current != nil {
			current[delta.Mailbox] = true
		}
		epoch, saved := epochs[delta.Mailbox]
		if delta.State.KnownUIDs != nil && (!delta.Reset || saved && epoch == delta.State.UIDValidity) {
			scanned[delta.Mailbox] = delta.State.KnownUIDs
		}
	}
	return s.SettleGoneIMAPFailuresContext(ctx, src.ID, syncRunID, scanned, current)
}

func canCommit(ctx context.Context, summary *gmail.SyncSummary, limit int) bool {
	return summary != nil &&
		ctx.Err() == nil &&
		summary.Errors == 0 &&
		!summary.WasResumed &&
		limit == 0
}

// SaveFolderStates atomically persists mailbox membership and cursor
// observations only after a clean, unlimited sync with complete mailbox evidence.
func SaveFolderStates(
	ctx context.Context,
	s *store.Store,
	src *store.Source,
	apiClient gmail.API,
	summary *gmail.SyncSummary,
	limit int,
) error {
	imapClient, ok := apiClient.(*imaplib.Client)
	if !ok || !canCommit(ctx, summary, limit) {
		return nil
	}
	scannedOnly := imapClient.ReconcilesFilteredDeletions()
	if !scannedOnly && !imapClient.LabelsSnapshotComplete() {
		return nil
	}
	deltas := imapClient.ObservedMailboxDeltas()
	if deltas == nil {
		return nil
	}
	if err := applyMailboxDeltas(
		ctx, s, src, summary.SyncRunID, deltas, imapClient.ObservedMemberships(), scannedOnly,
	); err != nil {
		return fmt.Errorf("apply IMAP mailbox deltas: %w", err)
	}
	return nil
}
