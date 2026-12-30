package cmd

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

func draftRequest(cmd *cobra.Command, operation string, args []string) apiprotocol.DraftRequest {
	flags := cmd.Flags()
	text := func(name string) *string {
		if !flags.Changed(name) {
			return nil
		}
		v, _ := flags.GetString(name)
		return &v
	}
	id := func(name string) *int64 {
		if !flags.Changed(name) {
			return nil
		}
		v, _ := flags.GetInt64(name)
		return &v
	}
	r := apiprotocol.DraftRequest{
		Operation: operation, Account: text("account"), From: text("from"),
		Body: text("body"), Subject: text("subject"), SourceID: id("source-id"),
		Revision: id("revision"), Conversation: id("conversation"), ReplyTo: id("reply-to"),
	}
	r.To, _ = flags.GetStringArray("to")
	r.Cc, _ = flags.GetStringArray("cc")
	r.Bcc, _ = flags.GetStringArray("bcc")
	r.All, _ = flags.GetBool("all")
	r.Strict, _ = flags.GetBool("strict")
	r.ValidateOnly, _ = flags.GetBool("validate-only")
	r.JSON, _ = flags.GetBool("json")
	if len(args) > 0 {
		switch operation {
		case api.DraftReply, api.DraftForward:
			value := args[0]
			if operation == api.DraftForward {
				value = strings.TrimSpace(value)
			}
			if parsed, err := strconv.ParseInt(value, 10, 64); err == nil {
				r.MessageID = parsed
			}
		case api.DraftSendAs:
			r.Account = &args[0]
		default:
			r.DraftID = args[0]
		}
	}
	return r
}

func runDraftCommand(operation string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		req := draftRequest(cmd, operation, args)
		if cmd.ArgsLenAtDash() >= 0 || cmd.Flags().Changed("json") && !req.JSON || cmd.Flags().Changed("all") && !req.All {
			return &cliError{Kind: "usage", Code: "invalid_args", Message: "invalid_args", ExitCode: 2}
		}
		reported := false
		err = client.RunDraft(cmd.Context(), req, func(stream, data string) error {
			out := cmd.OutOrStdout()
			if stream == cliStreamStderr {
				out = cmd.ErrOrStderr()
				reported = data != ""
			}
			if _, err := fmt.Fprint(out, data); err != nil {
				return fmt.Errorf("write CLI %s: %w", stream, err)
			}
			return nil
		})
		if err != nil && reported {
			cmd.SilenceErrors = true
		}
		return err
	}
}
