package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/textutil"
)

func (a *storeAPIAdapter) gmailArchive(ctx context.Context) syncer.GmailArchive {
	state := invocationFromContext(ctx)
	cfg := state.cfg
	return syncer.GmailArchive{
		Store:   a.store,
		Logger:  a.logger,
		Options: syncer.Options{AttachmentsDir: cfg.AttachmentsDir(), RelayedSenders: cfg.RelayedSenders},
		OpenClient: func(ctx context.Context, email string, src *store.Source) (gmail.API, error) {
			if !cfg.OAuth.HasAnyConfig() {
				return nil, errOAuthNotConfigured(cfg)
			}
			client, _, err := newDaemonGmailClient(ctx, email, src, oauthManagerCache(state), state, oauth.Scopes)
			return client, err
		},
		RefreshCache: func(ctx context.Context) error { return refreshCacheAfterDaemonWrite(ctx, cfg) },
	}
}

// refreshCacheAfterDaemonWrite publishes committed changes before a command
// finishes, even if its caller disconnected. A canceled command gets
// canceledRefreshGrace, because it holds the archive meanwhile; a later refresh
// then finishes the work. The build runs in a separate process to keep DuckDB's
// SQLite out of the daemon.
func refreshCacheAfterDaemonWrite(ctx context.Context, cfg *config.Config) error {
	ctx, cancel := withCancelGrace(ctx, canceledRefreshGrace)
	defer cancel()
	if !cachebuild.NeedsBuildContext(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild {
		return nil
	}
	if err := buildCacheSubprocessForRun(ctx, false); err != nil {
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	return nil
}

// canceledRefreshGrace matches the time a canceled child process gets to stop.
const canceledRefreshGrace = 30 * time.Second

// withCancelGrace returns a context that ends grace after ctx is canceled.
func withCancelGrace(ctx context.Context, grace time.Duration) (context.Context, context.CancelFunc) {
	graced, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-graced.Done():
		}
	})
	return graced, func() { stop(); cancel() }
}

type archiveOutput func(data string) error

func (out archiveOutput) Write(p []byte) (int, error) {
	if err := out(string(p)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (a *storeAPIAdapter) RunCLIRepairMessage(ctx context.Context, req api.CLIRepairMessageRequest, emit func(api.CLIRepairMessageEvent) error) error {
	out := archiveOutput(func(data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIRepairMessageEvent{Type: cliStreamStdout, Data: data})
	})
	if req.Audit {
		encoder := jsontext.NewEncoder(out, jsontext.EscapeForHTML(false))
		return syncer.New(nil, a.store, nil).AuditGmailMessages(ctx, req.SourceID, func(result syncer.RepairAuditResult) error {
			if req.JSON {
				return json.MarshalEncode(encoder, result, json.Deterministic(true))
			}
			return writeRepairAuditHuman(out, result)
		})
	}
	ctx = a.invocationContext(ctx)
	if invocationFromContext(ctx).cfg == nil {
		return errors.New("configuration is unavailable")
	}
	return a.repairGmailMessage(ctx, a.gmailArchive(ctx), req, out)
}

func (a *storeAPIAdapter) repairGmailMessage(ctx context.Context, archive syncer.GmailArchive, req api.CLIRepairMessageRequest, out io.Writer) error {
	return attachmentjobs.Ingest(ctx, a.attachmentMaintenance, func(ctx context.Context) error {
		result, err := archive.Repair(ctx, syncer.RepairRequest{Reference: req.Reference, SourceID: req.SourceID})
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "Repaired message %d (source %d, Gmail %s): %s\n",
			result.InternalID, result.SourceID, result.SourceMessageID, textutil.SanitizeTerminal(result.Subject))
		if err != nil {
			return fmt.Errorf("write repair-message result: %w", err)
		}
		return nil
	})
}

func (a *storeAPIAdapter) RunCLIVerify(ctx context.Context, req api.CLIVerifyRequest, emit func(api.CLIVerifyEvent) error) error {
	ctx = a.invocationContext(ctx)
	if invocationFromContext(ctx).cfg == nil {
		return errors.New("configuration is unavailable")
	}
	out := archiveOutput(func(data string) error {
		if emit == nil {
			return nil
		}
		return emit(api.CLIVerifyEvent{Type: cliStreamStdout, Data: data})
	})
	progress := verifyOutput{email: req.Email, out: out}
	if req.JSON {
		progress.out = func(string) error { return nil }
	}
	result, err := a.gmailArchive(ctx).Verify(ctx, req.Email, req.SampleSize, req.SkipDBCheck, progress)
	if result == nil {
		return err
	}
	if req.JSON {
		if writeErr := clioutput.WriteIndentedJSON(out, result); writeErr != nil {
			return writeErr
		}
	} else if result.ArchiveAccountFound {
		if writeErr := progress.complete(result); writeErr != nil {
			return writeErr
		}
	}
	return err
}

type verifyOutput struct {
	email string
	out   archiveOutput
}

func (v verifyOutput) CheckingIntegrity(postgres bool) error {
	if postgres {
		return v.out("Skipping database integrity check (PostgreSQL — use pg_amcheck out-of-band).\n\n")
	}
	return v.out("Running database integrity check...\n")
}

func (v verifyOutput) IntegrityChecked(problems []string) error {
	if len(problems) == 0 {
		return v.out("  Database integrity: OK\n\n")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "  Database integrity: FAILED (%d errors)\n", len(problems))
	for _, problem := range problems[:min(len(problems), 10)] {
		fmt.Fprintf(&b, "  - %s\n", problem)
	}
	if len(problems) > 10 {
		fmt.Fprintf(&b, "  ... and %d more errors\n", len(problems)-10)
	}
	printIntegrityRecoveryHint(&b, problems)
	b.WriteByte('\n')
	return v.out(b.String())
}

func (v verifyOutput) Sampling(r syncer.Verification) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Verifying archive for %s...\n\n", r.Email)
	if !r.ArchiveAccountFound {
		fmt.Fprintf(&b, "Gmail account %s not found in database.\nRun 'sync-full' first to populate the archive.\n", v.email)
	} else {
		fmt.Fprintf(&b, "Gmail messages:      %10d\nArchived messages:   %10d\n", r.GmailMessagesTotal, r.ArchivedMessages)
		switch {
		case r.Difference > 0:
			fmt.Fprintf(&b, "Missing:             %10d\n", r.Difference)
		case r.Difference < 0:
			fmt.Fprintf(&b, "Extra in archive:    %10d\n", -r.Difference)
		default:
			fmt.Fprintf(&b, "Difference:          %10d\n", r.Difference)
		}
		fmt.Fprintf(&b, "\nWith raw MIME:       %10d (%.1f%%)\n\n", r.RawMIMEMessages, r.RawMIMECoveragePct)
		if r.SampleSize > 0 {
			fmt.Fprintf(&b, "Sampling %d messages...\n", r.SampleSize)
		}
	}
	return v.out(b.String())
}

func (v verifyOutput) complete(r *syncer.Verification) error {
	var b strings.Builder
	if r.SampleInterrupted {
		b.WriteString("\nVerification interrupted.\n")
	}
	if r.SampleErrors > 0 {
		fmt.Fprintf(&b, "Sample verified:     %10d of %d\nSample errors:       %10d\n", r.SampleVerified, r.SampleSize, r.SampleErrors)
		for _, detail := range r.Details {
			fmt.Fprintf(&b, "  - %s\n", detail)
		}
		if more := r.SampleErrors - len(r.Details); more > 0 {
			fmt.Fprintf(&b, "  ... and %d more\n", more)
		}
	} else if r.SampleSize > 0 {
		fmt.Fprintf(&b, "Sample verified:     %10d (all OK)\n", r.SampleVerified)
	}
	b.WriteString("\nVerification complete.\n")
	return v.out(b.String())
}

// printIntegrityRecoveryHint prints repair guidance tailored to the kind of
// corruption reported. FTS5 shadow-table corruption is fixable with the
// lightweight `rebuild-fts` command; core B-tree corruption needs `.recover`,
// which requires free disk roughly equal to the database size.
func printIntegrityRecoveryHint(b *strings.Builder, integrityErrors []string) {
	var ftsErrs, coreErrs int
	for _, e := range integrityErrors {
		if isFTSIntegrityError(e) {
			ftsErrs++
		} else {
			coreErrs++
		}
	}

	b.WriteByte('\n')
	fmt.Fprintln(b, "  Back up msgvault.db before attempting any repair.")
	b.WriteByte('\n')

	if ftsErrs > 0 {
		fmt.Fprintln(b, "  Search index (FTS5) corruption:")
		fmt.Fprintln(b, "    Run: msgvault rebuild-fts")
		fmt.Fprintln(b, "    Drops and recreates messages_fts from the core tables.")
		fmt.Fprintln(b, "    SQLite's 'rebuild' pragma reads from the corrupt shadow")
		fmt.Fprintln(b, "    tables and cannot clear this state.")
		b.WriteByte('\n')
	}

	if coreErrs > 0 {
		fmt.Fprintln(b, "  Core table corruption (e.g., Rowid out of order in messages")
		fmt.Fprintln(b, "  or message_bodies):")
		fmt.Fprintln(b, "    Run: sqlite3 msgvault.db '.recover' | sqlite3 recovered.db")
		fmt.Fprintln(b, "    (requires free disk roughly equal to the database size)")
		fmt.Fprintln(b, "    Alternative: sqlite3 msgvault.db .dump | sqlite3 new.db")
	}
}

// isFTSIntegrityError reports whether an integrity-check line describes
// corruption in the FTS5 search index rather than the core tables.
func isFTSIntegrityError(msg string) bool {
	return strings.Contains(msg, "messages_fts") ||
		strings.Contains(msg, "FTS5")
}

func writeRepairAuditHuman(w io.Writer, result syncer.RepairAuditResult) error {
	fields := make([]string, 0, len(result.Fields))
	for name := range result.Fields {
		fields = append(fields, name)
	}
	sort.Strings(fields)
	parts := make([]string, 0, len(fields)+1)
	for _, name := range fields {
		parts = append(parts, name+"="+string(result.Fields[name]))
	}
	if result.Error != "" {
		parts = append(parts, "error="+strconv.Quote(result.Error))
	}
	_, err := fmt.Fprintf(w, "%s message %d (source %d, Gmail %s): %s\n",
		result.Status, result.InternalID, result.SourceID, result.SourceMessageID, strings.Join(parts, ", "))
	if err != nil {
		return fmt.Errorf("write repair-message audit result: %w", err)
	}
	return nil
}
