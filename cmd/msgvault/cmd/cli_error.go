package cmd

import (
	"errors"
	"io/fs"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
)

const (
	cliNotFoundKind    = "not_found"
	cliUnavailableKind = "unavailable"
)

type hintedError struct {
	err  error
	hint string
}

func (e *hintedError) Error() string { return e.err.Error() }
func (e *hintedError) Unwrap() error { return e.err }
func (e *hintedError) Hint() string  { return e.hint }

func withHint(err error, hint string) error {
	if err == nil {
		return nil
	}
	return &hintedError{err: err, hint: hint}
}

func notFoundMessageErr(ref string, cause error) error {
	if errors.Is(cause, visibility.ErrMessageHidden) {
		return &cliError{
			Kind:     cliNotFoundKind,
			Code:     "message_hidden",
			Message:  "message " + ref + " is hidden as a duplicate",
			Hint:     "if deduplication hid this copy, restore it with 'msgvault deduplicate --undo <batch-id>'",
			ExitCode: 4,
			Err:      cause,
		}
	}
	return &cliError{
		Kind:     cliNotFoundKind,
		Code:     "message_not_found",
		Message:  "message not found: " + ref,
		Hint:     "find message IDs with 'msgvault search <query> --json'",
		ExitCode: 4,
		Err:      store.ErrMessageNotFound,
	}
}

func validationErr(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	return &cliError{
		Kind:     "validation",
		Code:     "validation",
		Message:  err.Error(),
		Hint:     commandHelpHint(cmd),
		ExitCode: 3,
		Err:      err,
	}
}

func commandHelpHint(cmd *cobra.Command) string {
	path := "msgvault"
	if cmd != nil {
		if suffix := strings.TrimSpace(strings.TrimPrefix(cmd.CommandPath(), "msgvault")); suffix != "" {
			path += " " + strings.Join(cligrammar.Canonical(strings.Fields(suffix)), " ")
		}
	}
	return "run '" + path + " --help' for flags and examples"
}

// ExitCode and the diagnostic renderer use the same classification precedence.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	return classifyCLIError(nil, err).ExitCode
}

func classifyCLIError(cmd *cobra.Command, err error) *cliError {
	return classifyCommandError(cmd, err, isBackupScanner())
}

func classifyCommandError(cmd *cobra.Command, err error, inDaemon bool) *cliError {
	result := &cliError{Kind: "internal", Code: "internal", Message: err.Error(), ExitCode: 1, Err: err}
	if explicit, ok := errors.AsType[*cliError](err); ok {
		*result = *explicit
		// Keep contextual wrappers and every errors.Join branch reachable.
		result.Err = err
		if result.Message == "" {
			result.Message = err.Error()
		}
	} else if errors.Is(err, ErrSyncPaused) {
		result.Kind = "sync_paused"
		result.Code = "sync_paused"
		result.ExitCode = ExitCodeSyncPaused
		result.Hint = "retry the same sync command later; inspect sources with 'msgvault account list'"
	} else if code, ok := explicitExitCode(err); ok {
		result.ExitCode = code
		result.Kind = kindForExit(code)
		result.Code = result.Kind
	} else {
		code := ""
		if coded, ok := errors.AsType[interface {
			error
			APIErrorCode() string
		}](err); ok {
			code = coded.APIErrorCode()
		}
		if exit, known := apiExitCodes[code]; known {
			result.ExitCode = exit
			result.Kind = kindForExit(exit)
			result.Code = code
		} else if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok {
			result.ExitCode = exitForHTTPStatus(apiErr.Status)
			result.Kind = kindForExit(result.ExitCode)
			result.Code = apiErr.Code
		} else if code != "" {
			result.Code = code
		} else if errors.Is(err, store.ErrCollectionNotFound) {
			result.Kind = cliNotFoundKind
			result.Code = "collection_not_found"
			result.ExitCode = 4
		} else if errors.Is(err, store.ErrMessageNotFound) {
			result.Kind = cliNotFoundKind
			result.Code = "message_not_found"
			result.ExitCode = 4
			result.Hint = "find message IDs with 'msgvault search <query> --json'"
		} else if errors.Is(err, errLocalDaemonAutoStartDisabled) {
			result.Kind = cliUnavailableKind
			result.Code = cliUnavailableKind
			result.ExitCode = 7
			result.Hint = "check 'msgvault daemon status' before retrying"
		} else if isNetworkError(err) {
			// Check network errors before fs.ErrNotExist so a missing Unix
			// socket (*net.OpError wrapping ENOENT) stays unavailable (exit 7).
			result.Kind = cliUnavailableKind
			result.Code = cliUnavailableKind
			result.ExitCode = 7
			// A network failure inside the daemon is an upstream error.
			if !inDaemon {
				result.Hint = "check 'msgvault daemon status'; start a local daemon with 'msgvault daemon start', or check [remote].url in config.toml"
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			result.Kind = cliNotFoundKind
			result.Code = cliNotFoundKind
			result.ExitCode = 4
		} else if kind := opserr.KindOf(err); kind == opserr.KindInvalid || kind == opserr.KindNotFound {
			result.ExitCode = 3
			if kind == opserr.KindNotFound {
				result.ExitCode = 4
			}
			result.Kind = kindForExit(result.ExitCode)
			result.Code = result.Kind
		}
		if result.Hint == "" {
			result.Hint = hintForAPICode(code)
		}
	}
	if hint := recoveryHint(err); hint != "" {
		result.Hint = hint
	}
	if result.Hint == "" && (result.ExitCode == 2 || result.ExitCode == 3) {
		result.Hint = commandHelpHint(cmd)
	}
	if result.ExitCode <= 0 {
		result.ExitCode = 1
	}
	if result.Kind == "" {
		result.Kind = kindForExit(result.ExitCode)
	}
	if result.Code == "" {
		result.Code = result.Kind
	}
	return result
}

// isNetworkError reports whether err carries a network error rather than a
// local OS errno. syscall.Errno implements Timeout and Temporary, so it
// satisfies net.Error even inside local filesystem PathErrors (e.g. ENOENT).
func isNetworkError(err error) bool {
	if _, ok := errors.AsType[*net.OpError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*net.AddrError](err); ok {
		return true
	}
	if netErr, ok := errors.AsType[net.Error](err); ok {
		if _, isErrno := netErr.(syscall.Errno); !isErrno {
			return true
		}
	}
	return false
}

func explicitExitCode(err error) (int, bool) {
	if exit, ok := errors.AsType[interface {
		error
		ExitCode() int
	}](err); ok {
		code := exit.ExitCode()
		return code, code > 0 && code <= 255
	}
	return 0, false
}

// Walk in outer-to-inner order so an explicit CLI hint wins over an API hint.
func recoveryHint(err error) string {
	if err == nil {
		return ""
	}
	if hinted, ok := errors.AsType[interface {
		error
		Hint() string
	}](err); ok && hinted.Hint() != "" {
		return hinted.Hint()
	}
	if cli, ok := errors.AsType[*cliError](err); ok && cli.Hint != "" {
		return cli.Hint
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, cause := range joined.Unwrap() {
			if hint := recoveryHint(cause); hint != "" {
				return hint
			}
		}
		return ""
	}
	if single, ok := err.(interface{ Unwrap() error }); ok {
		return recoveryHint(single.Unwrap())
	}
	return ""
}

var apiExitCodes = map[string]int{
	"invalid_args": 2, "from_ambiguous": 2,
	"invalid_from": 3, "invalid_source": 3, "invalid_parent": 3, "invalid_mailbox": 3, "index_scope_mismatch": 3,
	"message_not_found": 4, "raw_message_not_found": 4, "draft_not_found": 4, "source_not_found": 4, "person_not_found": 4,
	"vector_not_enabled": 5, "draft_disabled": 5,
	"index_stale": 6, "index_building": 6, "revision_mismatch": 6, "draft_exists": 6, "draft_conflict": 6, "sync_active": 6, "agent_read_busy": 6,
	"unsupported_provider": 7, "unsupported_keywords": 7, "archive_unsupported": 7,
	"not_permitted": 7, "permission_denied": 7, "insufficient_scope": 7, "embedding_timeout": 7, "engine_unavailable": 7, "source_scope_unavailable": 7,
}

func exitForHTTPStatus(status int) int {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return 3
	case http.StatusNotFound:
		return 4
	case http.StatusConflict:
		return 6
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return 7
	}
	return 1
}

// usageErr marks invocation mistakes at their Cobra/command validation boundary.
func usageErr(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	if cmd != nil {
		cmd.SilenceUsage = true
	}
	if _, ok := errors.AsType[*cliError](err); ok {
		return err
	}
	hint := recoveryHint(err)
	if hint == "" {
		hint = commandHelpHint(cmd)
	}
	return &cliError{
		Kind:     "usage",
		Code:     "usage",
		Message:  err.Error(),
		Hint:     hint,
		ExitCode: 2,
		Err:      err,
	}
}

func hintForAPICode(code string) string {
	switch code {
	case "message_not_found", "raw_message_not_found":
		return "find message IDs with 'msgvault search <query> --json'; read available content with 'msgvault show <id> --json'"
	case "draft_not_found":
		return "check the draft ID returned by 'msgvault draft reply' or 'msgvault draft compose'"
	case "vector_not_enabled":
		return "run 'msgvault setup providers' and check 'msgvault embeddings status'"
	case "index_stale", "index_building", "index_scope_mismatch":
		return "check 'msgvault embeddings status'; build the search index with 'msgvault embeddings build'"
	case "draft_disabled", "invalid_mailbox":
		return "ask the archive owner to check the source's draft grant in config.toml, then run 'msgvault daemon restart'"
	case "revision_mismatch":
		return "reload the current draft and its revision with 'msgvault draft get <draft-id> --json' before retrying"
	case "invalid_from", "from_ambiguous":
		return "list confirmed senders with 'msgvault identity list --json' and select one with --from"
	case "draft_exists", "draft_conflict":
		return "inspect the existing provider draft before retrying"
	case "unsupported_provider":
		return "choose a message from a connected Gmail, IMAP, or Microsoft Graph account; check account types with 'msgvault account list'"
	case "unsupported_keywords":
		return "choose a keyword from available_tags in 'msgvault message tags <id> --json'; if none are listed, check which custom keywords the mail server allows in this mailbox"
	case "archive_unsupported":
		return "choose a Gmail message, or a Beeper chat that reports its archive state; check account types with 'msgvault account list'"
	case "insufficient_scope":
		return "check the provider account authorization and required permissions"
	case "not_permitted":
		return "ask the archive owner to check the source and sender permissions with 'msgvault agent-token list'"
	}
	return ""
}

func cliFlagError(cmd *cobra.Command, err error) error {
	if strings.HasPrefix(err.Error(), "invalid argument ") || strings.HasPrefix(err.Error(), "invalid boolean value ") {
		return validationErr(cmd, err)
	}
	return usageErr(cmd, err)
}

func kindForExit(code int) string {
	switch code {
	case 2:
		return "usage"
	case 3:
		return "validation"
	case 4:
		return cliNotFoundKind
	case 5:
		return "not_initialized"
	case 6:
		return "conflict"
	case 7:
		return cliUnavailableKind
	case ExitCodeSyncPaused:
		return "sync_paused"
	case ExitCodeInterrupted:
		return "interrupted"
	}
	return "internal"
}
