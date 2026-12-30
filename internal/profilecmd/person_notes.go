package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/clisearch"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/store"
)

type personNotesCommands struct {
	Runtime

	personNotesText       string
	personNotesExpectedID int64
}

func (r Runtime) Notes() *cobra.Command {
	c := &personNotesCommands{Runtime: r}
	personNotesCmd := &cobra.Command{
		Use:   "notes",
		Short: "Read and update private person notes",
		Long: "Read and update private user-curated notes for a durable person profile. " +
			"Observed contacts must be promoted before notes can be written.",
	}
	personNotesGetCmd := &cobra.Command{
		Use:   "get <person-id>",
		Short: "Get a person's notes",
		Args:  cobra.ExactArgs(1),
	}
	personNotesSetCmd := &cobra.Command{
		Use:   "set <person-id>",
		Short: "Replace a person's notes",
		Args:  cobra.ExactArgs(1),
	}
	personNotesAppendCmd := &cobra.Command{
		Use:   "append <person-id>",
		Short: "Atomically append to a person's notes",
		Args:  cobra.ExactArgs(1),
	}

	personNotesCmd.AddCommand(personNotesGetCmd, personNotesSetCmd, personNotesAppendCmd)
	clioutput.BindResult(personNotesGetCmd, c.runGet, clioutput.WriteCompactJSON, writePersonNotes)
	clioutput.BindResult(personNotesSetCmd, c.runSet, clioutput.WriteCompactJSON, writePersonNotesResult)
	clioutput.BindResult(personNotesAppendCmd, c.runAppend, clioutput.WriteCompactJSON, writePersonNotesResult)
	for _, command := range []*cobra.Command{personNotesSetCmd, personNotesAppendCmd} {
		command.Flags().StringVar(&c.personNotesText, "text", "",
			"Notes text, @path, or - for standard input")
	}
	personNotesSetCmd.Flags().Int64Var(&c.personNotesExpectedID,
		"expected-value-id", 0,
		"Compare-and-swap: the current notes value ID expected to be superseded")
	clisearch.SetKeywords(personNotesAppendCmd, "log note person")
	return personNotesCmd
}

func (c *personNotesCommands) runGet(cmd *cobra.Command, args []string) (*store.PersonAttributeValue, error) {
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	backend, closeBackend, err := c.openPersonNotesBackend(cmd)
	if err != nil {
		return nil, err
	}
	defer closeBackend()
	attributes, err := backend.ListAttributesByUniversalID(
		cmd.Context(), personID, store.AttributeUniversalIDNotes,
	)
	if err != nil {
		return nil, err
	}
	group, value := personNotesAttribute(attributes)
	if group == nil {
		return nil, errors.New("notes attribute definition is unavailable")
	}
	return value, nil
}

// writePersonNotes prints only the notes text, or nothing for a person without notes.
func writePersonNotes(w io.Writer, value *store.PersonAttributeValue) error {
	if value == nil {
		return nil
	}
	if value.Value.Text == nil {
		return errors.New("notes attribute response was not text")
	}
	if _, err := io.WriteString(w, *value.Value.Text); err != nil {
		return fmt.Errorf("write person notes: %w", err)
	}
	if !strings.HasSuffix(*value.Value.Text, "\n") {
		if _, err := fmt.Fprintln(w); err != nil {
			return fmt.Errorf("finish person notes output: %w", err)
		}
	}
	return nil
}

func (c *personNotesCommands) runSet(cmd *cobra.Command, args []string) (*store.PersonAttributeWrite, error) {
	personID, text, err := c.personNotesWriteInput(cmd, args)
	if err != nil {
		return nil, err
	}
	var expectedValueID *int64
	if cmd.Flags().Changed("expected-value-id") {
		if c.personNotesExpectedID < 1 {
			return nil, c.UsageError(cmd, errors.New(
				"--expected-value-id must be a positive integer"))
		}
		expectedValueID = &c.personNotesExpectedID
	}
	backend, closeBackend, err := c.openPersonNotesBackend(cmd)
	if err != nil {
		return nil, err
	}
	defer closeBackend()
	attributes, err := backend.ListAttributesByUniversalID(
		cmd.Context(), personID, store.AttributeUniversalIDNotes,
	)
	if err != nil {
		return nil, err
	}
	group, _ := personNotesAttribute(attributes)
	if group == nil {
		return nil, errors.New("notes attribute definition is unavailable")
	}
	write, err := backend.SetAttribute(cmd.Context(), peoplebrowser.SetAttributeRequest{
		PersonID: personID, Slug: group.Definition.Slug,
		Value:           store.AttributeValue{Type: store.AttributeValueText, Text: &text},
		ExpectedValueID: expectedValueID,
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(write, "person notes response was empty")
}

func (c *personNotesCommands) runAppend(cmd *cobra.Command, args []string) (*store.PersonAttributeWrite, error) {
	personID, text, err := c.personNotesWriteInput(cmd, args)
	if err != nil {
		return nil, err
	}
	backend, closeBackend, err := c.openPersonNotesBackend(cmd)
	if err != nil {
		return nil, err
	}
	defer closeBackend()
	write, err := backend.AppendNote(cmd.Context(), peoplebrowser.AppendNoteRequest{
		PersonID: personID, Text: text,
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(write, "person notes response was empty")
}

func (c *personNotesCommands) openPersonNotesBackend(
	cmd *cobra.Command,
) (*daemonclient.PeopleBrowser, func(), error) {
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, nil, err
	}
	return daemonclient.NewPeopleBrowser(daemonclient.NewEngineAdapter(client)),
		func() { _ = client.Close() }, nil
}

func (c *personNotesCommands) personNotesWriteInput(cmd *cobra.Command, args []string) (int64, string, error) {
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return 0, "", err
	}
	if !cmd.Flags().Changed("text") {
		return 0, "", c.UsageError(cmd, errors.New("--text is required"))
	}
	if strings.TrimSpace(c.personNotesText) == "" {
		return 0, "", c.UsageError(cmd, errors.New("notes text must not be blank"))
	}
	document, err := c.readCLIDocument(cmd, c.personNotesText)
	if err != nil {
		return 0, "", err
	}
	text := string(document)
	if strings.TrimSpace(text) == "" {
		return 0, "", c.UsageError(cmd, errors.New("notes text must not be blank"))
	}
	return personID, text, nil
}

func personNotesAttribute(attributes *peoplebrowser.Attributes) (
	*peoplebrowser.AttributeGroup, *store.PersonAttributeValue,
) {
	if attributes == nil {
		return nil, nil
	}
	for i := range attributes.Groups {
		group := &attributes.Groups[i]
		if group.Definition.UniversalID != store.AttributeUniversalIDNotes {
			continue
		}
		if len(group.Current) == 0 {
			return group, nil
		}
		return group, &group.Current[0]
	}
	return nil, nil
}

func writePersonNotesResult(w io.Writer, write *store.PersonAttributeWrite) error {
	if write.Value == nil || write.Value.Value.Text == nil {
		return errors.New("person notes response contained no text value")
	}
	_, err := fmt.Fprintf(w, "Updated notes value %d\n", write.Value.ID)
	if err != nil {
		return fmt.Errorf("write person notes result: %w", err)
	}
	return nil
}
