package deletioncmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/store"
)

type ExecutionOptions struct {
	Permanent      bool
	ServiceAccount bool
	PromptScope    func(context.Context) error
	Refresh        func(context.Context) error
}

var ErrUserCanceled = errors.New("user canceled scope escalation")

// Execute claims only the planned manifests, after the caller has resolved
// the source and obtained a client with the required credentials.
func (opts ExecutionOptions) Execute(ctx context.Context, s *store.Store, plan Plan, target Target, client gmail.MessageDeleter, out io.Writer, logger *slog.Logger) error {
	manager, manifests := plan.Manager, plan.Manifests
	src, account := target.Source, target.Account
	progress := &deletionProgress{out: out}
	executor := deletion.NewExecutor(manager, s, client).
		WithSourceID(src.ID).
		WithLogger(logger).
		WithProgress(progress)
	method := deletion.MethodTrash
	if opts.Permanent {
		method = deletion.MethodDelete
	}

	return runExecution(func(markCacheDirty func()) (retErr error) {
		var retries []string
		defer func() {
			if progress.failed > 0 {
				retErr = errors.Join(retErr, fmt.Errorf("%d messages could not be deleted; retry with:\n%s", progress.failed, strings.Join(retries, "\n")))
			}
		}()
		// Claim each manifest immediately before its executor call. All
		// credential, scope, and client setup has completed by this point,
		// and a later batch is never left claimed if an earlier/later claim
		// fails.
		for i, plannedManifest := range manifests {
			if err := ctx.Err(); err != nil {
				return err
			}
			m, claimErr := manager.ClaimManifestWithDigest(
				plannedManifest.ID, method, plan.ManifestDigests[plannedManifest.ID], &deletion.SourceReference{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier},
			)
			if claimErr != nil {
				return fmt.Errorf("claim batch %s: %w", plannedManifest.ID, claimErr)
			}
			if i > 0 {
				_, _ = fmt.Fprintln(out)
			}
			_, _ = fmt.Fprintf(out, "  [%d/%d] %s (%d messages)\n", i+1, len(manifests), m.Description, MessageCount(plannedManifest))

			before := progress.failed
			var execErr error
			// The confirmed method wins: the summary, the confirmation, and
			// the OAuth scopes above all describe this flag. Planning already
			// refused a batch whose stored method disagrees, and the executor
			// refuses again before touching a message, so a batch resumed
			// through the wrong path fails loudly instead of silently
			// switching between trash and permanent deletion.
			useTrash := !opts.Permanent
			markCacheDirty()

			if useTrash {
				// Use individual trash calls (slower but recoverable)
				opts := deletion.DefaultExecuteOptions()
				opts.Method = deletion.MethodTrash
				execErr = executor.Execute(ctx, m.ID, opts)
			} else {
				// Use batch delete for permanent deletion (fast - 1 API call per 1000 messages)
				execErr = executor.ExecuteBatch(ctx, m.ID)
			}

			if progress.failed > before {
				retries = append(retries, FailureCommand(plannedManifest, m))
			}
			if execErr != nil {
				if ctx.Err() != nil {
					_, _ = fmt.Fprintln(out, "\nInterrupted. Run again to resume.")
					return ctx.Err()
				}

				// A concurrent cancel (e.g. from the web UI/daemon) moved this
				// batch out of in_progress. Report it plainly and move on to the
				// next batch rather than surfacing it as a failure.
				if errors.Is(execErr, deletion.ErrManifestCancelled) {
					_, _ = fmt.Fprintf(out, "  Cancelled: %s\n", m.ID)
					continue
				}

				if src.SourceType == "msmail" && isInsufficientScopeError(execErr) {
					return fmt.Errorf(
						"graph mail delete for %s was denied: add the delegated Mail.ReadWrite "+
							"permission to the app registration, grant consent, then run delete-staged again: %w",
						account, execErr,
					)
				}

				// Check if this is a scope error - offer to re-authorize (Gmail only)
				if src.SourceType == "gmail" && isInsufficientScopeError(execErr) {
					if opts.ServiceAccount {
						return fmt.Errorf(
							"service account lacks required Gmail deletion scope for %s: "+
								"authorize https://mail.google.com/ for the service account client "+
								"in Google Admin Console, then run delete-staged again",
							account,
						)
					}
					if err := opts.PromptScope(ctx); err != nil {
						if errors.Is(err, ErrUserCanceled) {
							return nil
						}
						return err
					}
					_, _ = fmt.Fprintln(out, "Run delete-staged again to continue.")
					return nil
				}

				logger.Warn("deletion failed", "batch", m.ID, "error", execErr)
				return fmt.Errorf("delete batch %s: %w", m.ID, execErr)
			}
		}

		if progress.failed == 0 {
			_, _ = fmt.Fprintln(out, "\nDeletion complete!")
		}
		return nil
	}, func() error {
		return opts.Refresh(ctx)
	})
}

func runExecution(work func(markCacheDirty func()) error, refreshCache func() error) error {
	cacheDirty := false
	workErr := work(func() { cacheDirty = true })
	if !cacheDirty {
		return workErr
	}
	return errors.Join(workErr, refreshCache())
}

// isInsufficientScopeError checks if an error is due to missing OAuth scopes.
func isInsufficientScopeError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "ACCESS_TOKEN_SCOPE_INSUFFICIENT") ||
		strings.Contains(msg, "insufficient authentication scopes") ||
		strings.Contains(msg, "Insufficient Permission") ||
		errors.Is(err, msgraph.ErrForbidden) // Graph mail without Mail.ReadWrite
}

// deletionProgress reports deletion progress to the terminal.
type deletionProgress struct {
	failed       int
	total        int
	resumeOffset int // messages already processed before this run
	startTime    time.Time
	lastPrint    time.Time
	out          io.Writer
}

func (p *deletionProgress) OnStart(total, alreadyProcessed int) {
	p.total = total
	p.resumeOffset = alreadyProcessed
	p.startTime = time.Now()
	p.lastPrint = time.Time{} // Force first print
	// Show initial progress immediately so it doesn't look like it's hanging
	p.OnProgress(alreadyProcessed, 0, 0)
}

func (p *deletionProgress) OnProgress(processed, succeeded, failed int) {
	if p.total <= 0 {
		return
	}
	if time.Since(p.lastPrint) < 500*time.Millisecond {
		return
	}
	p.lastPrint = time.Now()

	pct := float64(processed) / float64(p.total) * 100
	elapsed := time.Since(p.startTime)

	bar := p.progressBar(pct, 30)

	var eta string
	processedThisRun := processed - p.resumeOffset
	if processedThisRun > 0 && processed < p.total {
		remaining := time.Duration(float64(elapsed) / float64(processedThisRun) * float64(p.total-processed))
		eta = cliprogress.FormatDuration(remaining, cliprogress.DurationCompactMinutes) + " remaining"
	} else if processed >= p.total {
		eta = cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes) + " elapsed"
	} else {
		eta = "calculating..."
	}

	status := fmt.Sprintf("  %s %.1f%%  %d/%d", bar, pct, processed, p.total)
	if failed > 0 {
		status += fmt.Sprintf("  (%d failed)", failed)
	}
	status += "  " + eta
	_, _ = fmt.Fprintln(p.out, status)
}

func (p *deletionProgress) progressBar(pct float64, width int) string {
	style := cliprogress.DeletionStyle
	style.Width = width
	return cliprogress.FormatBar(pct, style)
}

func (p *deletionProgress) OnComplete(succeeded, failed int) {
	p.failed += failed
	elapsed := time.Since(p.startTime)
	if failed == 0 {
		_, _ = fmt.Fprintf(p.out, "  Done: %d deleted in %s\n",
			succeeded, cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes))
	} else {
		_, _ = fmt.Fprintf(p.out, "  Done: %d deleted, %d failed in %s\n",
			succeeded, failed, cliprogress.FormatDuration(elapsed, cliprogress.DurationCompactMinutes))
	}
}
