package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
)

var (
	verifySampleSize  int
	verifySkipDBCheck bool
	verifyJSON        bool
)

// verifyResult is the machine-readable form of a verify run, emitted when
// --json is set. Difference is gmailTotal-archived: a positive value means
// Gmail reports more messages than the archive holds; a negative value means
// the archive holds more than Gmail's profile total reports. Gmail's profile
// total and the archive policy are not guaranteed to cover identical message
// sets, so the delta is reported as a signed number rather than as "missing".
type verifyResult struct {
	Email                    string `json:"email"`
	ArchiveAccountFound      bool   `json:"archive_account_found"`
	DatabaseIntegrityChecked bool   `json:"database_integrity_checked"`
	DatabaseIntegrityOK      *bool  `json:"database_integrity_ok,omitzero"`

	GmailMessagesTotal int64   `json:"gmail_messages_total"`
	ArchivedMessages   int64   `json:"archived_messages"`
	Difference         int64   `json:"difference"`
	RawMIMEMessages    int64   `json:"raw_mime_messages"`
	RawMIMECoveragePct float64 `json:"raw_mime_coverage_percent"`

	SampleSize        int  `json:"sample_size"`
	SampleVerified    int  `json:"sample_verified"`
	SampleErrors      int  `json:"sample_errors"`
	SampleInterrupted bool `json:"sample_interrupted"`
}

// newVerifyResult assembles the machine-readable summary from the counts
// gathered during a run. It is separated from the Gmail/database plumbing so
// the difference and coverage math can be unit-tested without network or
// database access.
func newVerifyResult(email string, archiveAccountFound bool, integrityOK *bool, gmailTotal, archived, withRaw int64, sampleSize, sampleVerified, sampleErrors int, sampleInterrupted bool) verifyResult {
	rawPct := float64(0)
	if archived > 0 {
		rawPct = float64(withRaw) / float64(archived) * 100
	}
	return verifyResult{
		Email:                    email,
		ArchiveAccountFound:      archiveAccountFound,
		DatabaseIntegrityChecked: integrityOK != nil,
		DatabaseIntegrityOK:      integrityOK,
		GmailMessagesTotal:       gmailTotal,
		ArchivedMessages:         archived,
		Difference:               gmailTotal - archived,
		RawMIMEMessages:          withRaw,
		RawMIMECoveragePct:       rawPct,
		SampleSize:               sampleSize,
		SampleVerified:           sampleVerified,
		SampleErrors:             sampleErrors,
		SampleInterrupted:        sampleInterrupted,
	}
}

var verifyCmd = &cobra.Command{
	Use:   "verify <email>",
	Short: "Verify archive integrity against Gmail",
	Long: `Verify the local archive by comparing message counts with Gmail
and sampling messages to ensure raw MIME data is intact.

This command:
1. On SQLite: runs PRAGMA integrity_check on the database (unless --skip-db-check).
   On PostgreSQL: prints a notice that the in-engine check is skipped — use
   pg_amcheck out-of-band to validate the cluster.
2. Compares local message count with Gmail's reported total
3. Checks how many messages have raw MIME data stored
4. Samples random messages and verifies their raw MIME is nonempty and parses as MIME

Exits 1 if a sampled copy is missing, empty, or unreadable. Malformed MIME
alone does not change the exit status.

Examples:
  msgvault verify you@gmail.com
  msgvault verify you@gmail.com --sample 200
  msgvault verify you@gmail.com --skip-db-check
  msgvault verify you@gmail.com --json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDaemonCLISubprocess() {
			return runVerifyLocal(cmd, args)
		}
		return runVerifyHTTP(cmd, args[0])
	},
}

func runVerifyLocal(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	email := args[0]

	release, err := acquireDirectSQLiteWriteLock(cmd.Context(), cfg, state)
	if err != nil {
		return err
	}
	defer release()

	// In --json mode, suppress all human-readable progress so stdout
	// carries only the final JSON object. Failures still surface as
	// returned errors, which Cobra prints to stderr.
	emitf := func(format string, a ...any) {
		if !verifyJSON {
			fmt.Printf(format, a...)
		}
	}
	emitln := func(a ...any) {
		if !verifyJSON {
			fmt.Println(a...)
		}
	}

	// Open database
	dbPath := cfg.DatabaseDSN()
	s, err := store.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.InitSchema(); err != nil {
		return fmt.Errorf("init schema: %w", err)
	}
	if err := runStartupMigrationsContext(cmd.Context(), s, state); err != nil {
		return fmt.Errorf("startup migrations: %w", err)
	}

	// Run SQLite integrity check before any Gmail work. Users with a
	// corrupt database should see the repair hint even if their OAuth
	// token is expired or the network is down. PostgreSQL has no
	// in-engine integrity_check; print a notice so users know the
	// check was skipped intentionally and point them at the right
	// out-of-band tool.
	var dbCorrupt bool
	var dbIntegrityOK *bool
	if !verifySkipDBCheck {
		if s.IsPostgreSQL() {
			emitln("Skipping database integrity check (PostgreSQL — use pg_amcheck out-of-band).")
			emitln()
		} else {
			emitln("Running database integrity check...")
			integrityErrors, err := runIntegrityCheck(cmd.Context(), s)
			if err != nil {
				return fmt.Errorf("integrity check failed: %w", err)
			}
			if len(integrityErrors) == 0 {
				ok := true
				dbIntegrityOK = &ok
				emitln("  Database integrity: OK")
			} else {
				dbCorrupt = true
				ok := false
				dbIntegrityOK = &ok
				emitf("  Database integrity: FAILED (%d errors)\n", len(integrityErrors))
				for i, ie := range integrityErrors {
					if i >= 10 {
						emitf("  ... and %d more errors\n", len(integrityErrors)-10)
						break
					}
					emitf("  - %s\n", ie)
				}
				if !verifyJSON {
					printIntegrityRecoveryHint(integrityErrors)
				}
			}
			emitln()
		}
	}

	// Look up source to get OAuth app binding
	appName := ""
	src, srcErr := findGmailSource(s, email)
	if srcErr != nil && !errors.Is(srcErr, errGmailSourceNotFound) {
		return fmt.Errorf("look up source for %s: %w", email, srcErr)
	}
	if src != nil {
		appName = sourceOAuthApp(src)
	}

	if !cfg.OAuth.HasAnyConfig() {
		return errOAuthNotConfigured(cfg)
	}

	// Set up context with cancellation
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	// Handle Ctrl+C gracefully
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		emitln("\nInterrupted.")
		cancel()
	}()

	// Resolve a Gmail token source. Service-account-bound sources mint
	// a fresh JWT-based token on demand; browser-OAuth sources reuse
	// the stored refresh token (and may prompt for re-auth in TTY).
	var tokenSource oauth2.TokenSource
	if saKeyPath := cfg.OAuth.ServiceAccountKeyFor(appName); saKeyPath != "" {
		saMgr, saErr := oauth.NewServiceAccountManager(saKeyPath, oauth.Scopes)
		if saErr != nil {
			return fmt.Errorf("service account: %w", saErr)
		}
		tokenSource, err = saMgr.TokenSource(ctx, email)
		if err != nil {
			return fmt.Errorf("service account token for %s: %w", email, err)
		}
	} else {
		clientSecretsPath, secretsErr := cfg.OAuth.CredentialsFor(appName)
		if secretsErr != nil {
			return secretsErr
		}
		oauthMgr, mgrErr := oauth.NewManagerWithCredentials(ctx, clientSecretsPath, cfg.TokensDir(), cfg.OAuth.Tokens, logger, oauth.Scopes)
		if mgrErr != nil {
			return wrapOAuthError(fmt.Errorf("create oauth manager: %w", mgrErr), cfg)
		}
		// Machine-readable mode must not enter an interactive OAuth
		// flow that writes prompts to stdout before the JSON object.
		interactive := false
		if !verifyJSON {
			interactive = isatty.IsTerminal(os.Stdin.Fd()) ||
				isatty.IsCygwinTerminal(os.Stdin.Fd())
		}
		tokenSource, err = getTokenSourceWithReauth(ctx, oauthMgr, email, interactive, gmailReauthHint)
		if err != nil {
			return err
		}
	}

	// Create Gmail client (no rate limiter needed for single call)
	client := gmail.NewClient(tokenSource, gmail.WithLogger(logger))
	defer func() { _ = client.Close() }()

	// Get Gmail profile
	profile, err := client.GetProfile(ctx)
	if err != nil {
		return fmt.Errorf("get Gmail profile: %w", err)
	}

	emitf("Verifying archive for %s...\n\n", profile.EmailAddress)

	// Look up the Gmail source by the user-supplied identifier,
	// not the canonical profile address — the source is keyed
	// under the identifier from add-account. Filter to Gmail
	// specifically since the same identifier may exist for
	// other source types (mbox, imap).
	source, err := findGmailSource(s, email)
	if err != nil && !errors.Is(err, errGmailSourceNotFound) {
		return fmt.Errorf("get source: %w", err)
	}
	if source == nil {
		if verifyJSON {
			if err := printJSON(newVerifyResult(
				profile.EmailAddress, false, dbIntegrityOK, profile.MessagesTotal, 0, 0,
				0, 0, 0, false,
			)); err != nil {
				return err
			}
			if dbCorrupt {
				return errors.New("database integrity check failed")
			}
			return nil
		}
		fmt.Printf("Gmail account %s not found in database.\n", email)
		fmt.Println("Run 'sync-full' first to populate the archive.")
		if dbCorrupt {
			return errors.New("database integrity check failed")
		}
		return nil
	}

	// Count local messages
	archiveCount, err := s.CountNativeMessagesForSource(source.ID)
	if err != nil {
		return fmt.Errorf("count messages: %w", err)
	}

	withRaw, err := s.CountMessagesWithRaw(source.ID)
	if err != nil {
		return fmt.Errorf("count messages with raw: %w", err)
	}

	// Print summary
	gmailTotal := profile.MessagesTotal
	emitf("Gmail messages:      %10d\n", gmailTotal)
	emitf("Archived messages:   %10d\n", archiveCount)
	diff := gmailTotal - archiveCount
	if diff > 0 {
		emitf("Missing:             %10d\n", diff)
	} else if diff < 0 {
		emitf("Extra in archive:    %10d\n", -diff)
	} else {
		emitf("Difference:          %10d\n", diff)
	}
	emitln()

	rawPct := float64(0)
	if archiveCount > 0 {
		rawPct = float64(withRaw) / float64(archiveCount) * 100
	}
	emitf("With raw MIME:       %10d (%.1f%%)\n", withRaw, rawPct)
	emitln()

	// Sample verification.
	sampleSize := 0
	sampleVerified := 0
	sampleErrorCount := 0
	unreadable := 0
	sampleInterrupted := false
	if archiveCount > 0 && verifySampleSize > 0 {
		actualSampleSize := verifySampleSize
		if int64(actualSampleSize) > archiveCount {
			actualSampleSize = int(archiveCount)
		}

		sampleIDs, err := s.GetRandomMessageIDs(source.ID, actualSampleSize)
		if err != nil {
			return fmt.Errorf("get sample IDs: %w", err)
		}
		sampleSize = len(sampleIDs)

		emitf("Sampling %d messages...\n", len(sampleIDs))

		verified := 0
		var sampleErrs, parseErrs []string

		for _, msgID := range sampleIDs {
			// Check context cancellation
			if ctx.Err() != nil {
				sampleInterrupted = true
				emitln("\nVerification interrupted.")
				break
			}

			// Get raw MIME
			rawData, err := s.GetMessageRaw(msgID)
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					sampleErrs = append(sampleErrs, fmt.Sprintf("msg %d: missing raw MIME", msgID))
				} else {
					sampleErrs = append(sampleErrs, fmt.Sprintf("msg %d: db error (%v)", msgID, err))
				}
				continue
			}
			if len(rawData) == 0 {
				sampleErrs = append(sampleErrs, fmt.Sprintf("msg %d: empty raw MIME", msgID))
				continue
			}

			// Verify it can be parsed as MIME
			_, err = mime.Parse(rawData)
			if err != nil {
				parseErrs = append(parseErrs, fmt.Sprintf("msg %d: corrupt MIME (%v)", msgID, err))
				continue
			}

			verified++
		}
		sampleVerified = verified
		unreadable = len(sampleErrs)
		sampleErrs = append(sampleErrs, parseErrs...)
		sampleErrorCount = len(sampleErrs)

		if len(sampleErrs) > 0 {
			emitf("Sample verified:     %10d of %d\n", verified, len(sampleIDs))
			emitf("Sample errors:       %10d\n", len(sampleErrs))
			for i, err := range sampleErrs {
				if i >= 5 {
					emitf("  ... and %d more\n", len(sampleErrs)-5)
					break
				}
				emitf("  - %s\n", err)
			}
		} else {
			emitf("Sample verified:     %10d (all OK)\n", verified)
		}
	}

	emitln()
	emitln("Verification complete.")

	if verifyJSON {
		if err := printJSON(newVerifyResult(
			profile.EmailAddress, true, dbIntegrityOK, gmailTotal, archiveCount, withRaw,
			sampleSize, sampleVerified, sampleErrorCount, sampleInterrupted,
		)); err != nil {
			return err
		}
	}

	if dbCorrupt {
		return errors.New("database integrity check failed")
	}
	if unreadable > 0 {
		checked := sampleVerified + sampleErrorCount
		if checked == 1 {
			return errors.New("1 checked message has no readable stored copy")
		}
		return fmt.Errorf("%d of %d checked messages %s no readable stored copy", unreadable, checked, clioutput.Plural(int64(unreadable), "has", "have"))
	}

	return nil
}

// runIntegrityCheck runs PRAGMA integrity_check on the database and returns
// any error strings. An empty slice means the database is healthy.
//
// PostgreSQL has no in-engine analogue; its corruption checks live in
// external admin tooling (pg_amcheck, pg_dump --section=data) that
// require server-side privileges this CLI does not assume. On PG we
// return no errors so the rest of `verify` (Gmail message round-trip)
// still runs — the user is expected to monitor PG health separately.
func runIntegrityCheck(ctx context.Context, s *store.Store) ([]string, error) {
	if s.IsPostgreSQL() {
		return nil, nil
	}
	rows, err := s.DB().QueryContext(ctx, "PRAGMA integrity_check(100)")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var integErrs []string
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return nil, err
		}
		if result != "ok" {
			integErrs = append(integErrs, result)
		}
	}
	return integErrs, rows.Err()
}

// printIntegrityRecoveryHint prints repair guidance tailored to the kind of
// corruption reported. FTS5 shadow-table corruption is fixable with the
// lightweight `rebuild-fts` command; core B-tree corruption needs `.recover`,
// which requires free disk roughly equal to the database size.
func printIntegrityRecoveryHint(integrityErrors []string) {
	var ftsErrs, coreErrs int
	for _, e := range integrityErrors {
		if isFTSIntegrityError(e) {
			ftsErrs++
		} else {
			coreErrs++
		}
	}

	fmt.Println()
	fmt.Println("  Back up msgvault.db before attempting any repair.")
	fmt.Println()

	if ftsErrs > 0 {
		fmt.Println("  Search index (FTS5) corruption:")
		fmt.Println("    Run: msgvault rebuild-fts")
		fmt.Println("    Drops and recreates messages_fts from the core tables.")
		fmt.Println("    SQLite's 'rebuild' pragma reads from the corrupt shadow")
		fmt.Println("    tables and cannot clear this state.")
		fmt.Println()
	}

	if coreErrs > 0 {
		fmt.Println("  Core table corruption (e.g., Rowid out of order in messages")
		fmt.Println("  or message_bodies):")
		fmt.Println("    Run: sqlite3 msgvault.db '.recover' | sqlite3 recovered.db")
		fmt.Println("    (requires free disk roughly equal to the database size)")
		fmt.Println("    Alternative: sqlite3 msgvault.db .dump | sqlite3 new.db")
	}
}

// isFTSIntegrityError reports whether an integrity-check line describes
// corruption in the FTS5 search index rather than the core tables.
func isFTSIntegrityError(msg string) bool {
	return strings.Contains(msg, "messages_fts") ||
		strings.Contains(msg, "FTS5")
}

func init() {
	verifyCmd.Flags().IntVar(&verifySampleSize, "sample", 100, "Number of messages to sample for MIME verification")
	verifyCmd.Flags().BoolVar(&verifySkipDBCheck, "skip-db-check", false, "Skip SQLite integrity check")
	verifyCmd.Flags().BoolVar(&verifyJSON, flagJSON, false, "Output as JSON")
	rootCmd.AddCommand(verifyCmd)
}
