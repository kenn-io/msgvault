package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (r Runtime) Agenda() *cobra.Command {
	agenda := &cobra.Command{
		Use:   "agenda",
		Short: "Manage a person's live Kata agenda",
	}
	// This flag only lets --json come before the subcommand name. Each
	// subcommand has its own --json, which Cobra sets instead of this one.
	agenda.PersistentFlags().Bool(flagJSON, false, "Output as JSON")

	list := &cobra.Command{
		Use:   "list <person-id>",
		Short: "List open Kata items linked to a person",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(list, func(cmd *cobra.Command, args []string) (generated.PersonAgendaResult, error) {
		personID, err := r.PositiveID(cmd, args[0], personValue)
		if err != nil {
			return generated.PersonAgendaResult{}, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return generated.PersonAgendaResult{}, err
		}
		defer func() { _ = client.Close() }()
		return client.ListPersonAgenda(cmd.Context(), personID)
	}, clioutput.WriteCompactJSON, func(w io.Writer, result generated.PersonAgendaResult) error {
		writer := textutil.NewTableWriter(w)
		_, _ = fmt.Fprintln(writer, "LIST\tREF\tSTATE\tPRIORITY\tTITLE")
		for _, item := range result.Items {
			priority := "-"
			if item.Priority != nil {
				priority = strconv.FormatInt(*item.Priority, 10)
			}
			_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n",
				textutil.SanitizeTerminal(item.List), textutil.SanitizeTerminal(item.Ref),
				textutil.SanitizeTerminal(item.State), priority, textutil.SanitizeTerminal(item.Title))
		}
		if err := writer.Flush(); err != nil {
			return fmt.Errorf("write agenda: %w", err)
		}
		if result.Truncated {
			_, err := fmt.Fprintln(list.ErrOrStderr(), "More open tasks are linked to this person. View the full list in Kata.")
			if err != nil {
				return fmt.Errorf("write agenda notice: %w", err)
			}
		}
		return nil
	})

	var createTitle, createBody, createList, idempotencyKey string
	var createPriority int64
	var createLabels []string
	create := &cobra.Command{
		Use:   "create <person-id>",
		Short: "Create and link a Kata item",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(create, func(cmd *cobra.Command, args []string) (generated.PersonAgendaItem, error) {
		personID, err := r.PositiveID(cmd, args[0], personValue)
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		if strings.TrimSpace(createTitle) == "" {
			return generated.PersonAgendaItem{}, r.UsageError(cmd, errors.New("--title is required"))
		}
		request := generated.PersonAgendaCreateRequest{Title: createTitle, Labels: createLabels}
		if cmd.Flags().Changed("body") {
			request.Body = &createBody
		}
		if cmd.Flags().Changed("list") {
			request.List = &createList
		}
		if cmd.Flags().Changed("priority") {
			if err := validPersonAgendaPriority(createPriority); err != nil {
				return generated.PersonAgendaItem{}, r.UsageError(cmd, err)
			}
			request.Priority = &createPriority
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		defer func() { _ = client.Close() }()
		key := strings.TrimSpace(idempotencyKey)
		if key == "" {
			id, err := uuid.NewRandom()
			if err != nil {
				return generated.PersonAgendaItem{}, fmt.Errorf("generate retry key: %w", err)
			}
			key = id.String()
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Idempotency key for retries: %s\n", key); err != nil {
				return generated.PersonAgendaItem{}, fmt.Errorf("write retry key: %w", err)
			}
		}
		return client.CreatePersonAgendaItem(cmd.Context(), personID, key, request)
	}, clioutput.WriteCompactJSON, writePersonAgendaItem)
	create.Flags().StringVar(&createTitle, "title", "", "Task title")
	create.Flags().StringVar(&createBody, "body", "", "Task body")
	create.Flags().StringVar(&createList, "list", "", "Virtual list")
	create.Flags().Int64Var(&createPriority, "priority", 0, "Kata priority from 0 through 4")
	create.Flags().StringSliceVar(&createLabels, "label", nil, "Kata label (repeatable)")
	create.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Retry key (generated when omitted; reuse for retries)")

	var linkList string
	link := &cobra.Command{
		Use:   "link <person-id> <ref>",
		Short: "Link an existing Kata item to a person",
		Args:  cobra.ExactArgs(2),
	}
	clioutput.BindResult(link, func(cmd *cobra.Command, args []string) (generated.PersonAgendaItem, error) {
		personID, ref, err := r.personAgendaTarget(cmd, args)
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		request := generated.PersonAgendaLinkRequest{Ref: ref}
		if cmd.Flags().Changed("list") {
			request.List = &linkList
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		defer func() { _ = client.Close() }()
		return client.LinkPersonAgendaItem(cmd.Context(), personID, request)
	}, clioutput.WriteCompactJSON, writePersonAgendaItem)
	link.Flags().StringVar(&linkList, "list", "", "Virtual list")

	var editList string
	edit := &cobra.Command{
		Use:   "edit <person-id> <ref>",
		Short: "Move a linked Kata item to another list",
		Args:  cobra.ExactArgs(2),
	}
	clioutput.BindResult(edit, func(cmd *cobra.Command, args []string) (generated.PersonAgendaItem, error) {
		personID, ref, err := r.personAgendaTarget(cmd, args)
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		if !cmd.Flags().Changed("list") {
			return generated.PersonAgendaItem{}, r.UsageError(cmd, errors.New("--list is required; edit task content in Kata"))
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		defer func() { _ = client.Close() }()
		return client.UpdatePersonAgendaItem(cmd.Context(), personID, ref, generated.PersonAgendaUpdateRequest{List: editList})
	}, clioutput.WriteCompactJSON, writePersonAgendaItem)
	edit.Flags().StringVar(&editList, "list", "", "Replacement virtual list")

	unlink := &cobra.Command{
		Use:   "unlink <person-id> <ref>",
		Short: "Unlink a Kata item without deleting it",
		Args:  cobra.ExactArgs(2),
	}
	clioutput.BindResult(unlink, func(cmd *cobra.Command, args []string) (generated.PersonAgendaItem, error) {
		personID, ref, err := r.personAgendaTarget(cmd, args)
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		client, err := r.Open(cmd.Context())
		if err != nil {
			return generated.PersonAgendaItem{}, err
		}
		defer func() { _ = client.Close() }()
		return client.UnlinkPersonAgendaItem(cmd.Context(), personID, ref)
	}, clioutput.WriteCompactJSON, writePersonAgendaItem)

	agenda.AddCommand(list, create, link, edit, unlink)
	return agenda
}

func (r Runtime) personAgendaTarget(cmd *cobra.Command, args []string) (int64, string, error) {
	personID, err := r.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return 0, "", err
	}
	ref := strings.TrimSpace(args[1])
	if ref == "" {
		return 0, "", r.UsageError(cmd, errors.New("kata ref must not be blank"))
	}
	return personID, ref, nil
}

func validPersonAgendaPriority(priority int64) error {
	if priority < 0 || priority > 4 {
		return errors.New("priority must be from 0 through 4")
	}
	return nil
}

func writePersonAgendaItem(w io.Writer, item generated.PersonAgendaItem) error {
	_, err := fmt.Fprintf(w, "%s\t%s\n", textutil.SanitizeTerminal(item.Ref), textutil.SanitizeTerminal(item.Title))
	if err != nil {
		return fmt.Errorf("write person agenda item: %w", err)
	}
	return nil
}
