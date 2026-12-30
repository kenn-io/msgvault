// Package mediapurge applies local attachment policies and reclaims unreferenced loose files.
package mediapurge

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/twilio"
)

const (
	CommandName   = "purge-excluded-media"
	ConfirmedFlag = "confirmed"
)

// Runtime opens the invocation's archive and reads its media policies.
type Runtime struct {
	Open       func(context.Context) (*store.Store, *config.Config, func(), error)
	removeFile func(string) error
}

func (r Runtime) Command() *cobra.Command {
	cmd := &cobra.Command{
		Use:   CommandName,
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
			dryRun, err := cmd.Flags().GetBool("dry-run")
			if err != nil {
				return fmt.Errorf("read --dry-run flag: %w", err)
			}
			yes, err := cmd.Flags().GetBool("yes")
			if err != nil {
				return fmt.Errorf("read --yes flag: %w", err)
			}
			confirmed, err := cmd.Flags().GetBool(ConfirmedFlag)
			if err != nil {
				return fmt.Errorf("read --%s flag: %w", ConfirmedFlag, err)
			}
			return r.run(cmd, dryRun, yes || confirmed)
		},
	}
	cmd.Flags().Bool("dry-run", false, "preview exclusions without changing the archive")
	cmd.Flags().BoolP("yes", "y", false, "apply without an interactive confirmation")
	cmd.Flags().Bool(ConfirmedFlag, false, "Internal: confirmation was accepted by the frontend CLI")
	if err := cmd.Flags().MarkHidden(ConfirmedFlag); err != nil {
		panic(err)
	}
	return cmd
}

// Confirm asks the operator before either the local or proxied command applies a purge.
func Confirm(in io.Reader, out io.Writer) (bool, error) {
	_, _ = fmt.Fprint(out, "Purge locally stored media excluded by the current config? [y/N] ")
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("read purge confirmation: %w", err)
		}
		return false, errors.New("no confirmation input (stdin closed); use --dry-run or --yes")
	}
	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
	if answer != "y" && answer != "yes" {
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
		if candidate.SourceType == "matrix" {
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
	case "beeper":
		return cfg.Beeper.MediaPolicy(identifier), true
	case "inline":
		return cfg.Inline.MediaPolicy(identifier), true
	case "matrix":
		return matrixMediaPolicy(cfg, candidate), true
	case "slack", "slackdump":
		teamID, _, ok := slack.SplitIdentifier(identifier)
		if !ok {
			return attachmentpolicy.Policy{}, false
		}
		return cfg.Slack.MediaPolicy(teamID), true
	case "discord":
		return cfg.Discord.MediaPolicy(identifier), true
	case "teams":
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
	case "apple_messages":
		return cfg.IMessage.MediaPolicy(), true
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

func (r Runtime) run(cmd *cobra.Command, dryRun, confirmed bool) error {
	if r.Open == nil {
		return errors.New("purge-excluded-media dependencies are unavailable")
	}
	st, currentConfig, cleanup, err := r.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	candidates, err := st.ListAttachmentPolicyCandidates(cmd.Context())
	if err != nil {
		return err
	}
	plan := buildExcludedMediaPlan(candidates, currentConfig)
	if dryRun {
		writeExcludedMediaPlan(cmd.OutOrStdout(), plan, true)
		return nil
	}
	if !confirmed {
		accepted, err := Confirm(cmd.InOrStdin(), cmd.OutOrStdout())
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
	removeFile := r.removeFile
	if removeFile == nil {
		removeFile = os.Remove
	}
	removed, cleanupErr := SweepLoose(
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
		verb, len(plan.Exclusions), clioutput.FormatSize(plan.LogicalBytes), plan.BlobCount)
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
