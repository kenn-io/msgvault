package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var sweepUntrackedDiagnostic = regexp.MustCompile(`^Error: ` +
	strings.Replace(regexp.QuoteMeta(personSweepUntrackedDiagnostic), "%d", "[0-9]+", 1) + `$`)

type mcpSweepArgs struct {
	PersonID            *int64 `json:"person_id,omitempty"`
	Limit               *int   `json:"limit,omitempty"`
	Backstop            bool   `json:"backstop,omitempty"`
	Provider            string `json:"provider,omitempty"`
	ProviderFingerprint string `json:"provider_fingerprint,omitempty"`
}

func sweepCommand(name string, args map[string]any) (*cobra.Command, []string, mcpSweepArgs, error) {
	input, err := decodeMCPOperationArguments[mcpSweepArgs](args)
	if err != nil {
		return nil, nil, input, err
	}
	if _, provided := args["provider"]; provided && input.Provider == "" {
		return nil, nil, input, errors.New("invalid provider")
	}
	root := &cobra.Command{Use: "msgvault"}
	person := &cobra.Command{Use: "person"}
	root.AddCommand(person)
	person.AddCommand(newPersonSweepCommand(defaultPersonSweepCommandDeps()), newPersonProviderCommand(defaultPersonProviderCommandDeps()))
	var path, positional []string
	switch name {
	case "get_people_sweep_status":
		path = []string{"sweep", "status"}
	case "list_people_sweep_history":
		path = []string{"provider", "history"}
		if input.Provider != "" {
			positional = []string{input.Provider}
		}
	case "run_people_sweep":
		path = []string{"sweep", "run"}
		if input.Limit == nil || validatePersonProviderFingerprint(input.ProviderFingerprint) != nil {
			return nil, nil, input, errors.New("run requires provider_fingerprint and limit")
		}
	default:
		return nil, nil, input, errors.New("unsupported operation")
	}
	cmd, _, err := person.Find(path)
	if err != nil {
		return nil, nil, input, fmt.Errorf("find sweep command: %w", err)
	}
	if input.PersonID != nil {
		if err := cmd.Flags().Set("person", strconv.FormatInt(*input.PersonID, 10)); err != nil {
			return nil, nil, input, fmt.Errorf("set person flag: %w", err)
		}
	}
	if input.Limit != nil {
		if err := cmd.Flags().Set("limit", strconv.Itoa(*input.Limit)); err != nil {
			return nil, nil, input, fmt.Errorf("set limit flag: %w", err)
		}
	}
	if input.ProviderFingerprint != "" {
		if err := cmd.Flags().Set(personProviderIfFingerprintFlag, input.ProviderFingerprint); err != nil {
			return nil, nil, input, fmt.Errorf("set fingerprint flag: %w", err)
		}
	}
	if input.Backstop {
		if err := cmd.Flags().Set("backstop", "true"); err != nil {
			return nil, nil, input, fmt.Errorf("set backstop flag: %w", err)
		}
	}
	if err := cmd.Flags().Set("json", "true"); err != nil {
		return nil, nil, input, fmt.Errorf("set json flag: %w", err)
	}
	if err := cmd.ValidateArgs(positional); err != nil {
		return nil, nil, input, fmt.Errorf("validate sweep arguments: %w", err)
	}
	return cmd, positional, input, nil
}

// The disclosure reads the daemon's current sweep status, so the approval names
// the provider the run will use. Execution repeats the fingerprint check in the
// daemon before any work, and passes the approved limit explicitly.
func (b *daemonMCPOperations) peopleSweepDisclosure(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	if name != "run_people_sweep" {
		return "", false, nil
	}
	_, _, input, err := sweepCommand(name, args)
	if err != nil {
		return "", true, &mcpserver.OperationRefusalError{Code: invalidArguments}
	}
	output, code, _ := b.runPeopleSweepCLI(ctx, "get_people_sweep_status", nil)
	if code != "" {
		return "", true, &mcpserver.OperationRefusalError{Code: code}
	}
	status, ok := output.(*mcpserver.SweepStatus)
	switch {
	case !ok || status.Enabled && (status.Provider == "" || status.ProviderFingerprint == "" || status.WorkBatchSize < 1):
		return "", true, &mcpserver.OperationRefusalError{Code: "invalid_operation_response"}
	case !status.Enabled:
		return "", true, &mcpserver.OperationRefusalError{Code: "people_sweep_disabled"}
	case status.ProviderFingerprint != input.ProviderFingerprint:
		return "", true, &mcpserver.OperationRefusalError{Code: "provider_changed"}
	case *input.Limit < 1 || *input.Limit > status.WorkBatchSize:
		return "", true, &mcpserver.OperationRefusalError{Code: "invalid_limit"}
	}
	scope := "Queue due work for every tracked person, then process up to limit of them, using this provider and its existing consent."
	switch {
	case input.PersonID != nil:
		scope = "Process only this tracked person, using this provider and its existing consent."
	case input.Backstop:
		scope = "Make backstop work due now for every tracked person, then process up to limit of them, using this provider and its existing consent."
	}
	disclosure := struct {
		Operation           string `json:"operation"`
		Provider            string `json:"provider"`
		ProviderFingerprint string `json:"provider_fingerprint"`
		Limit               int    `json:"limit"`
		WorkBatchSize       int    `json:"work_batch_size"`
		PersonID            *int64 `json:"person_id"`
		Backstop            bool   `json:"backstop"`
		Scope               string `json:"scope"`
	}{name, status.Provider, status.ProviderFingerprint, *input.Limit, status.WorkBatchSize, input.PersonID, input.Backstop, scope}
	data, err := json.Marshal(disclosure, json.Deterministic(true))
	return string(data), true, err
}

func (b *daemonMCPOperations) executePeopleSweep(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, bool, error) {
	if name != "get_people_sweep_status" && name != "list_people_sweep_history" && name != "run_people_sweep" {
		return nil, false, nil
	}
	output, code, uncertain := b.runPeopleSweepCLI(ctx, name, args)
	if code != "" {
		return operationFailure(code, uncertain), true, nil
	}
	return &mcpserver.OperationResult{Output: output}, true, nil
}

// runPeopleSweepCLI returns the decoded output, or a safe failure code and
// whether the operation may have completed.
func (b *daemonMCPOperations) runPeopleSweepCLI(ctx context.Context, name string, args map[string]any) (any, string, bool) {
	writes := name == "run_people_sweep"
	cmd, positional, _, err := sweepCommand(name, args)
	if err != nil {
		return nil, invalidArguments, false
	}
	argv, err := daemonCLIArgsFromCobra(cmd, positional)
	if err != nil {
		return nil, invalidArguments, false
	}
	body := generated.RunCLIBody{Args: argv}
	response, err := b.client.DoGeneratedStreamingRequestWithContext(ctx, http.MethodPost, "/api/v1/cli/run", &generated.RunCLIRequestOptions{Body: &body})
	if err != nil {
		if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
			return nil, local.APIErrorCode(), false
		}
		return nil, "operation_failed", writes
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		data, readErr := io.ReadAll(io.LimitReader(response.Body, 65537))
		if readErr != nil || len(data) > 65536 {
			return nil, "operation_response_failed", writes
		}
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &failure)
		switch failure.Error {
		case "operation_in_progress", "command_not_allowed", "unauthorized", "forbidden",
			"server_busy", "rate_limit_exceeded", "cli_store_unavailable", "invalid_request":
			return nil, failure.Error, false
		}
		return nil, "operation_refused", writes
	}
	var stdout, stderr strings.Builder
	code, uncertain := "", false
	err = daemonclient.DecodeCLIStream(io.LimitReader(response.Body, (1<<20)+1), "people sweep", func(event api.CLIRunEvent) (bool, error) {
		switch event.Type {
		case "stdout":
			stdout.WriteString(event.Data)
		case "stderr":
			stderr.WriteString(event.Data)
		case "error":
			code, uncertain = "operation_refused", writes
			if event.Error == cliSubprocessExitSentinel {
				if refusal := sweepRefusalCode(stderr.String(), writes); refusal != "" {
					code, uncertain = refusal, false
				}
			}
			return false, errors.New("CLI refused")
		case "complete":
			return true, nil
		}
		return false, nil
	})
	if code != "" {
		return nil, code, uncertain
	}
	if err != nil {
		return nil, "operation_response_failed", writes
	}
	var output any
	switch name {
	case "get_people_sweep_status":
		output = &mcpserver.SweepStatus{}
	case "list_people_sweep_history":
		output = &mcpserver.SweepHistory{}
	default:
		output = &mcpserver.SweepRun{}
	}
	if err := json.Unmarshal(bytes.TrimSpace([]byte(stdout.String())), output); err != nil {
		return nil, "invalid_operation_response", writes
	}
	return output, "", false
}

// sweepRefusalCode maps the last CLI diagnostic to a code only when the CLI
// returns it before any sweep work starts. Anything else stays uncertain.
func sweepRefusalCode(stderr string, writes bool) string {
	diagnostic := ""
	for line := range strings.SplitSeq(stderr, "\n") {
		if strings.HasPrefix(line, "Error: ") {
			diagnostic = strings.TrimSuffix(line, "\r")
		}
	}
	switch {
	case diagnostic == "Error: "+errPersonSweepDisabled.Error():
		return "people_sweep_disabled"
	case !writes:
		return ""
	case diagnostic == "Error: "+errPersonSweepProviderChanged.Error():
		return "provider_changed"
	case strings.HasPrefix(diagnostic, "Error: "+personSweepLimitDiagnostic):
		return "invalid_limit"
	case sweepUntrackedDiagnostic.MatchString(diagnostic):
		return "person_not_tracked"
	}
	return ""
}
