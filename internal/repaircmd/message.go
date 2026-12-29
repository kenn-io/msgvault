package repaircmd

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

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// MessageRuntime supplies the archive and Gmail access for one repair or audit.
type MessageRuntime struct {
	Runtime

	IsSubprocess   bool
	UsageError     func(*cobra.Command, error) error
	OpenDaemon     func(context.Context) (MessageDaemon, error)
	OpenReadOnly   func(context.Context) (*store.Store, func(), error)
	NewGmailClient func(context.Context, *store.Source) (gmail.API, error)
}

// MessageDaemon identifies whether the caller owns the daemon's Gmail credentials.
type MessageDaemon struct {
	Client    *daemonclient.Client
	Local     bool
	Preflight func(context.Context, int64) error
}

// Message repairs one Gmail message or audits archived MIME without writing.
func Message(resolve func(*cobra.Command) MessageRuntime) *cobra.Command {
	var (
		audit    bool
		jsonOut  bool
		sourceID int64
	)
	command := &cobra.Command{
		Use:   "repair-message <internal-id-or-gmail-id>",
		Short: "Repair one Gmail message snapshot or audit stored Gmail MIME",
		Args:  cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			rt := resolve(cmd)
			if audit {
				if len(args) != 0 {
					return rt.UsageError(cmd, errors.New("--audit does not accept a message reference"))
				}
			} else if len(args) != 1 {
				return rt.UsageError(cmd, errors.New("repair-message requires exactly one message reference unless --audit is set"))
			}
			if cmd.Flags().Changed("source-id") && sourceID <= 0 {
				return rt.UsageError(cmd, errors.New("--source-id must be a positive integer"))
			}
			if jsonOut && !audit {
				return rt.UsageError(cmd, errors.New("--json requires --audit"))
			}
			if !rt.IsSubprocess {
				return rt.runMessageHTTP(cmd, args, sourceID, audit, jsonOut)
			}
			if audit {
				return rt.runMessageAudit(cmd, sourceID, jsonOut)
			}
			return rt.runMessageLocal(cmd, args[0], sourceID)
		},
	}
	command.Flags().BoolVar(&audit, "audit", false, "audit stored Gmail MIME without changing the archive")
	command.Flags().Int64Var(&sourceID, "source-id", 0, "scope the operation to one positive source ID")
	command.Flags().BoolVar(&jsonOut, "json", false, "emit newline-delimited JSON audit results")
	return command
}

func (rt MessageRuntime) runMessageHTTP(
	cmd *cobra.Command,
	args []string,
	sourceID int64,
	audit bool,
	jsonOut bool,
) error {
	if rt.OpenDaemon == nil {
		return errors.New("repair message HTTP store is unavailable")
	}
	daemon, err := rt.OpenDaemon(cmd.Context())
	if err != nil {
		return err
	}
	client := daemon.Client
	defer func() { _ = client.Close() }()

	req := generated.CLIRepairMessageRequest{}
	if audit {
		req.Audit = new(true)
	} else {
		reference := args[0]
		req.Reference = &reference
	}
	if sourceID > 0 {
		req.SourceID = &sourceID
	}
	if jsonOut {
		req.JSON = new(true)
	}

	var preflight func(context.Context) error
	if !audit && daemon.Local {
		resolvedSourceID := sourceID
		if resolvedSourceID == 0 {
			if rt.OpenReadOnly == nil {
				return errors.New("repair message read-only store is unavailable")
			}
			st, cleanup, err := rt.OpenReadOnly(cmd.Context())
			if err != nil {
				return err
			}
			source, resolveErr := resolveRepairMessageSource(cmd.Context(), st, args[0], 0)
			cleanup()
			if resolveErr != nil {
				return resolveErr
			}
			resolvedSourceID = source.ID
			req.SourceID = &resolvedSourceID
		}
		if daemon.Preflight != nil {
			preflight = func(ctx context.Context) error {
				return daemon.Preflight(ctx, resolvedSourceID)
			}
		}
	}

	output := func(stream, data string) error {
		switch stream {
		case "stdout":
			if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
				return fmt.Errorf("write repair-message stdout: %w", err)
			}
		case "stderr":
			if _, err := fmt.Fprint(cmd.ErrOrStderr(), data); err != nil {
				return fmt.Errorf("write repair-message stderr: %w", err)
			}
		}
		return nil
	}
	if preflight != nil {
		return client.RunCLIRepairMessageWithPreflight(cmd.Context(), req, preflight, output)
	}
	return client.RunCLIRepairMessage(cmd.Context(), req, output)
}

func (rt MessageRuntime) runMessageLocal(
	cmd *cobra.Command, reference string, sourceID int64,
) error {
	if rt.OpenWritable == nil {
		return errors.New("repair message writable store is unavailable")
	}
	st, cleanup, err := rt.OpenWritable(cmd.Context())
	if err != nil {
		return err
	}
	defer func() {
		if cleanup != nil {
			cleanup()
		}
	}()

	source, err := resolveRepairMessageSource(cmd.Context(), st, reference, sourceID)
	if err != nil {
		return err
	}
	if rt.NewGmailClient == nil {
		return errors.New("repair message Gmail client is unavailable")
	}
	client, err := rt.NewGmailClient(cmd.Context(), source)
	if err != nil {
		return fmt.Errorf("open Gmail client for source %d: %w", source.ID, err)
	}
	if closer, ok := client.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	options := &syncer.Options{}
	if rt.Config != nil {
		options.AttachmentsDir = rt.Config.AttachmentsDir()
		options.RelayedSenders = rt.Config.RelayedSenders
	}
	service := syncer.New(client, st, options)
	if rt.Logger != nil {
		service = service.WithLogger(rt.Logger)
	}
	result, err := service.RepairMessage(cmd.Context(), syncer.RepairRequest{
		Reference: reference,
		SourceID:  sourceID,
	})
	if err != nil {
		return err
	}
	cleanup()
	cleanup = nil
	if rt.Refresh != nil {
		if err := rt.Refresh(cmd.Context()); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Repaired message %d (source %d, Gmail %s): %s\n",
		result.InternalID, result.SourceID, result.SourceMessageID, textutil.SanitizeTerminal(result.Subject))
	if err != nil {
		return fmt.Errorf("write repair-message result: %w", err)
	}
	return nil
}

func resolveRepairMessageSource(
	ctx context.Context, st *store.Store, reference string, sourceID int64,
) (*store.Source, error) {
	targets, err := st.FindRepairMessageTargetsContext(ctx, strings.TrimSpace(reference), sourceID)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("repair message %q not found", reference)
	}
	if len(targets) != 1 {
		return nil, fmt.Errorf("repair message reference %q is ambiguous across %d archive rows", reference, len(targets))
	}
	if targets[0].SourceType != "gmail" {
		return nil, fmt.Errorf("repair message source %d is %s, not gmail", targets[0].SourceID, targets[0].SourceType)
	}
	return st.GetSourceByIDContext(ctx, targets[0].SourceID)
}

func (rt MessageRuntime) runMessageAudit(
	cmd *cobra.Command, sourceID int64, jsonOut bool,
) error {
	if rt.OpenReadOnly == nil {
		return errors.New("repair message read-only store is unavailable")
	}
	st, cleanup, err := rt.OpenReadOnly(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	service := syncer.New(nil, st, &syncer.Options{})
	encoder := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.EscapeForHTML(false))

	return service.AuditGmailMessages(cmd.Context(), sourceID, func(result syncer.RepairAuditResult) error {
		if jsonOut {
			return json.MarshalEncode(encoder, result, json.Deterministic(true))
		}
		return writeRepairAuditHuman(cmd.OutOrStdout(), result)
	})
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
