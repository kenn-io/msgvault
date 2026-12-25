package cmd

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/twilio"
)

const (
	purgeExcludedMediaCommandName   = "purge-excluded-media"
	purgeExcludedMediaConfirmedFlag = "confirmed"
	purgeExcludedMediaYesFlag       = "--yes"
)

type purgeExcludedMediaDeps struct {
	bind       func(context.Context) purgeExcludedMediaDeps
	openStore  func() (*store.Store, func(), error)
	config     func() *config.Config
	removeFile func(string) error
}

func defaultPurgeExcludedMediaDeps(contexts ...context.Context) purgeExcludedMediaDeps {
	if len(contexts) > 0 {
		deps := defaultPurgeExcludedMediaDeps()
		if deps.bind != nil {
			return deps.bind(contexts[0])
		}
	}
	return purgeExcludedMediaDeps{
		bind: func(ctx context.Context) purgeExcludedMediaDeps {
			deps := defaultPurgeExcludedMediaDeps()
			if state := invocationFromContext(ctx); state != nil && state.cfg != nil {
				deps.config = func() *config.Config { return state.cfg }
				deps.openStore = func() (*store.Store, func(), error) {
					return openInitializedStoreForInvocation(ctx, state)
				}
			}
			return deps
		},
		openStore: func() (*store.Store, func(), error) {
			return nil, nil, errors.New("configuration is unavailable")
		},
		config:     func() *config.Config { return nil },
		removeFile: os.Remove,
	}
}

func newPurgeExcludedMediaCmd() *cobra.Command {
	cmd := newPurgeExcludedMediaLocalCmd(defaultPurgeExcludedMediaDeps())
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if isDaemonCLISubprocess() {
			return runLocal(cmd, args)
		}
		dryRun, err := cmd.Flags().GetBool("dry-run")
		if err != nil {
			return fmt.Errorf("read --dry-run flag: %w", err)
		}
		yes, err := cmd.Flags().GetBool("yes")
		if err != nil {
			return fmt.Errorf("read --yes flag: %w", err)
		}
		if !dryRun && !yes {
			confirmed, err := confirmExcludedMediaPurge(cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if !confirmed {
				return nil
			}
			if err := cmd.Flags().Set(purgeExcludedMediaConfirmedFlag, "true"); err != nil {
				return fmt.Errorf("record purge confirmation: %w", err)
			}
		}
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	return cmd
}

func newPurgeExcludedMediaLocalCmd(deps purgeExcludedMediaDeps) *cobra.Command {
	cmd := &cobra.Command{
		Use:   purgeExcludedMediaCommandName,
		Short: "Reclaim locally stored media excluded by current policy",
		Long: `Replace locally stored provider attachment occurrences that the current
media policy excludes with typed skip markers. Shared blobs remain live while
any retained occurrence references them. Packed dead bytes are reclaimed by
the daemon's normal attachment repack maintenance.

Run with --dry-run to preview occurrence, blob, and logical byte counts.
Applying the purge requires an interactive confirmation or --yes. This command
never deletes media from a provider.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if invocationFromContext(cmd.Context()) != nil && deps.bind != nil {
				deps = deps.bind(cmd.Context())
			}
			dryRun, err := cmd.Flags().GetBool("dry-run")
			if err != nil {
				return fmt.Errorf("read --dry-run flag: %w", err)
			}
			yes, err := cmd.Flags().GetBool("yes")
			if err != nil {
				return fmt.Errorf("read --yes flag: %w", err)
			}
			confirmed, err := cmd.Flags().GetBool(purgeExcludedMediaConfirmedFlag)
			if err != nil {
				return fmt.Errorf("read --%s flag: %w", purgeExcludedMediaConfirmedFlag, err)
			}
			return runPurgeExcludedMedia(cmd, deps, dryRun, yes || confirmed)
		},
	}
	cmd.Flags().Bool("dry-run", false, "preview exclusions without changing the archive")
	cmd.Flags().BoolP("yes", "y", false, "apply without an interactive confirmation")
	cmd.Flags().Bool(purgeExcludedMediaConfirmedFlag, false, "Internal: confirmation was accepted by the frontend CLI")
	if err := cmd.Flags().MarkHidden(purgeExcludedMediaConfirmedFlag); err != nil {
		panic(err)
	}
	return cmd
}

func confirmExcludedMediaPurge(in io.Reader, out io.Writer) (bool, error) {
	_, _ = fmt.Fprint(out, "Purge locally stored media excluded by the current config? [y/N] ")
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("read purge confirmation: %w", err)
		}
		return false, errors.New("no confirmation input (stdin closed); use --dry-run or --yes")
	}
	if !isYesAnswer(strings.TrimSpace(strings.ToLower(scanner.Text()))) {
		_, _ = fmt.Fprintln(out, "Aborted.")
		return false, nil
	}
	return true, nil
}

type excludedMediaPlan struct {
	Exclusions   []store.AttachmentExclusion
	Paths        map[string]string
	LogicalBytes int64
	BlobCount    int
	ByReason     map[attachmentpolicy.SkipReason]int
	// UnresolvedRosters counts occurrences left in place because a participant
	// limit is configured but no authoritative roster is archived for their
	// conversation, so the limit could not be evaluated.
	UnresolvedRosters int
}

func buildExcludedMediaPlan(candidates []store.AttachmentPolicyCandidate, cfg *config.Config) excludedMediaPlan {
	plan := excludedMediaPlan{
		Paths:    make(map[string]string),
		ByReason: make(map[attachmentpolicy.SkipReason]int),
	}
	seenBlobs := make(map[string]struct{})
	for _, candidate := range candidates {
		policy, ok := mediaPolicyForAttachment(cfg, candidate)
		if !ok {
			continue
		}
		unresolvedLimit := candidate.RosterUnresolved && policy.MaxParticipants > 0
		if unresolvedLimit {
			// No authoritative roster is archived, so the accumulated participant
			// count is not one to delete on. Excluding deletes blobs, so retain
			// rather than fail closed; scope, account, and size rules still apply.
			policy.MaxParticipants = 0
		}
		conversation := attachmentpolicy.Conversation{
			Type: candidate.ConversationType, ParticipantCount: candidate.ParticipantCount,
		}
		if candidate.SourceType == sourceTypeMatrix {
			conversation = store.MediaConversation(conversation)
		}
		reason := policy.Evaluate(conversation, candidate.Size)
		if reason == "" {
			if unresolvedLimit {
				plan.UnresolvedRosters++
			}
			continue
		}
		plan.Exclusions = append(plan.Exclusions, store.AttachmentExclusion{
			AttachmentID: candidate.AttachmentID, Reason: reason,
			SourceAttachmentID: candidate.SourceAttachmentID,
		})
		plan.LogicalBytes += candidate.Size
		plan.ByReason[reason]++
		addExcludedMediaBlob(&plan, seenBlobs, candidate.StoragePath, candidate.ContentHash)
		addExcludedMediaBlob(&plan, seenBlobs, candidate.ThumbnailPath, candidate.ThumbnailHash)
	}
	plan.BlobCount = len(seenBlobs)
	return plan
}

func addExcludedMediaBlob(plan *excludedMediaPlan, seen map[string]struct{}, storagePath, hash string) {
	if storagePath == "" || hash == "" {
		return
	}
	plan.Paths[storagePath] = hash
	seen[hash] = struct{}{}
}

func mediaPolicyForAttachment(cfg *config.Config, candidate store.AttachmentPolicyCandidate) (attachmentpolicy.Policy, bool) {
	if cfg == nil {
		return attachmentpolicy.Policy{}, false
	}
	identifier := candidate.SourceIdentifier
	switch candidate.SourceType {
	case sourceTypeBeeper:
		return cfg.Beeper.MediaPolicy(identifier), true
	case sourceTypeInline:
		return cfg.Inline.MediaPolicy(identifier), true
	case sourceTypeMatrix:
		return matrixMediaPolicy(cfg, candidate), true
	case sourceTypeSlack, sourceTypeSlackdump:
		teamID, _, ok := splitSlackIdentifier(identifier)
		if !ok {
			return attachmentpolicy.Policy{}, false
		}
		return cfg.Slack.MediaPolicy(teamID), true
	case sourceTypeDiscord:
		return cfg.Discord.MediaPolicy(identifier), true
	case sourceTypeTeams:
		return cfg.Teams.MediaPolicy(identifier), true
	case chatwoot.SourceType:
		baseURL, accountID, _, ok := chatwoot.ParseSourceIdentifier(identifier)
		if ok {
			for _, source := range cfg.Chatwoot {
				canonical, err := chatwoot.CanonicalURL(source.URL)
				if err == nil && canonical == baseURL && source.AccountID == accountID {
					policy := source.MediaPolicy()
					// Call audio is archived on both the meeting and its linked chat message.
					isCall := candidate.MessageType == "meeting_transcript" ||
						store.RelatedMessageCandidate(candidate.MessageID, candidate.MessageType, candidate.MessageMetadata) != nil
					isAudio := candidate.MediaType == "audio" || strings.HasPrefix(candidate.MIMEType, "audio/")
					if isAudio && isCall {
						policy.MaxBytes = source.EffectiveRecordingMaxBytes()
					}
					return policy, true
				}
			}
		}
		return attachmentpolicy.Policy{}, false
	case sourceTypeAppleMessages:
		return imessageMediaPolicy(0, cfg), true
	case twilio.SourceType:
		source := cfg.GetTwilioSource(identifier)
		if source == nil {
			return attachmentpolicy.Policy{}, false
		}
		return source.MediaPolicy(), true
	case bland.SourceType:
		source := cfg.GetBlandSource(identifier)
		if source == nil {
			return attachmentpolicy.Policy{}, false
		}
		return source.MediaPolicy(), true
	default:
		return attachmentpolicy.Policy{}, false
	}
}

// matrixMediaPolicy returns the policy that decides a Matrix attachment. Bridged
// WhatsApp media names no Matrix account, so any account that would keep the file
// decides; with no registered account the base [matrix] settings apply.
func matrixMediaPolicy(cfg *config.Config, candidate store.AttachmentPolicyCandidate) attachmentpolicy.Policy {
	policy := cfg.Matrix.MediaPolicy(candidate.SourceIdentifier)
	conversation := store.MediaConversation(attachmentpolicy.Conversation{
		Type: candidate.ConversationType, ParticipantCount: candidate.ParticipantCount,
	})
	for _, account := range candidate.BridgeAccounts {
		policy = cfg.Matrix.MediaPolicy(account)
		check := policy
		if candidate.RosterUnresolved {
			check.MaxParticipants = 0
		}
		if check.Evaluate(conversation, candidate.Size) == "" {
			break
		}
	}
	return policy
}

func runPurgeExcludedMedia(cmd *cobra.Command, deps purgeExcludedMediaDeps, dryRun, confirmed bool) error {
	if deps.openStore == nil || deps.config == nil {
		return errors.New("purge-excluded-media dependencies are unavailable")
	}
	st, cleanup, err := deps.openStore()
	if err != nil {
		return err
	}
	defer cleanup()
	candidates, err := st.ListAttachmentPolicyCandidates(cmd.Context())
	if err != nil {
		return err
	}
	currentConfig := deps.config()
	plan := buildExcludedMediaPlan(candidates, currentConfig)
	if dryRun {
		writeExcludedMediaPlan(cmd.OutOrStdout(), plan, true)
		return nil
	}
	if !confirmed {
		accepted, err := confirmExcludedMediaPurge(cmd.InOrStdin(), cmd.OutOrStdout())
		if err != nil {
			return err
		}
		if !accepted {
			return nil
		}
	}
	if len(plan.Exclusions) > 0 {
		if err := st.ExcludeAttachmentOccurrences(cmd.Context(), plan.Exclusions); err != nil {
			return err
		}
	}
	writeExcludedMediaPlan(cmd.OutOrStdout(), plan, false)
	removeFile := deps.removeFile
	if removeFile == nil {
		removeFile = os.Remove
	}
	removed, cleanupErr := sweepUnreferencedLooseMedia(
		cmd.Context(), st, currentConfig.AttachmentsDir(), removeFile,
	)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"Removed %d unreferenced loose blob file(s); packed dead bytes are eligible for attachment repack.\n", removed)
	return cleanupErr
}

func writeExcludedMediaPlan(out io.Writer, plan excludedMediaPlan, dryRun bool) {
	verb := "Excluded"
	if dryRun {
		verb = "Would exclude"
	}
	_, _ = fmt.Fprintf(out, "%s %d stored attachment occurrence(s), %s logical bytes across %d unique blob(s).\n",
		verb, len(plan.Exclusions), cliprogress.FormatSize(plan.LogicalBytes), plan.BlobCount)
	reasons := make([]string, 0, len(plan.ByReason))
	for reason := range plan.ByReason {
		reasons = append(reasons, string(reason))
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		_, _ = fmt.Fprintf(out, "  %s: %d\n", reason, plan.ByReason[attachmentpolicy.SkipReason(reason)])
	}
	if plan.UnresolvedRosters > 0 {
		_, _ = fmt.Fprintf(out, "%d stored attachment occurrence(s) left in place: conversation membership is not archived, "+
			"so the participant limit could not be evaluated. Run a sync to record rosters, then purge again.\n",
			plan.UnresolvedRosters)
	}
	if dryRun && len(plan.Exclusions) > 0 {
		_, _ = fmt.Fprintln(out, "No changes made. Re-run with --yes to apply this local-only purge.")
	}
}

type attachmentFileCandidate struct {
	path string
	hash string
}

type attachmentSweepCounts struct {
	removed, missing, preserved int
}

func sweepAttachmentCandidates(ctx context.Context, st *store.Store, attachmentsDir string, candidates []attachmentFileCandidate, removeFile func(string) error) (counts attachmentSweepCounts, err error) {
	cleanDir, err := filepath.Abs(attachmentsDir)
	if err != nil {
		return counts, fmt.Errorf("resolve attachments directory: %w", err)
	}
	var cleanupErrors []error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return counts, errors.Join(append(cleanupErrors, err)...)
		}
		absPath := filepath.Join(cleanDir, candidate.path)
		rel, err := filepath.Rel(cleanDir, absPath)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("attachment path %q escapes attachments directory", candidate.path))
			continue
		}
		referenced, err := st.AttachmentBlobReferenced(ctx, candidate.hash, candidate.path)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("check attachment %s: %w", candidate.path, err))
			continue
		}
		if referenced {
			counts.preserved++
			continue
		}
		switch err := removeFile(absPath); {
		case err == nil:
			counts.removed++
		case errors.Is(err, os.ErrNotExist):
			counts.missing++
		default:
			cleanupErrors = append(cleanupErrors, fmt.Errorf("remove unreferenced attachment %s: %w", candidate.path, err))
		}
	}
	return counts, errors.Join(cleanupErrors...)
}

func sweepUnreferencedLooseMedia(
	ctx context.Context, st *store.Store, attachmentsDir string, removeFile func(string) error,
) (int, error) {
	topEntries, err := os.ReadDir(attachmentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("scan loose attachments: %w", err)
	}
	removed := 0
	var cleanupErrors []error
	for _, topEntry := range topEntries {
		if err := ctx.Err(); err != nil {
			return removed, errors.Join(append(cleanupErrors, err)...)
		}
		prefix := topEntry.Name()
		if !topEntry.IsDir() || !isLowerHex(prefix, 2) {
			continue
		}
		dirPath := filepath.Join(attachmentsDir, prefix)
		blobEntries, err := os.ReadDir(dirPath)
		if err != nil {
			cleanupErrors = append(cleanupErrors, fmt.Errorf("scan attachment directory %s: %w", prefix, err))
			continue
		}
		var candidates []attachmentFileCandidate
		for _, blobEntry := range blobEntries {
			hash := blobEntry.Name()
			storagePath := prefix + "/" + hash
			if !blobEntry.Type().IsRegular() || !isCanonicalAttachmentPath(storagePath, hash) {
				continue
			}
			candidates = append(candidates, attachmentFileCandidate{path: storagePath, hash: hash})
		}
		counts, err := sweepAttachmentCandidates(ctx, st, attachmentsDir, candidates, removeFile)
		removed += counts.removed
		if err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			return removed, errors.Join(cleanupErrors...)
		}
	}
	return removed, errors.Join(cleanupErrors...)
}

func isCanonicalAttachmentPath(storagePath, hash string) bool {
	if !isLowerHex(hash, 64) || storagePath != hash[:2]+"/"+hash {
		return false
	}
	decoded, err := hex.DecodeString(hash)
	return err == nil && len(decoded) == 32
}

func isLowerHex(value string, length int) bool {
	if len(value) != length || value != strings.ToLower(value) {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func init() {
	rootCmd.AddCommand(newPurgeExcludedMediaCmd())
}
