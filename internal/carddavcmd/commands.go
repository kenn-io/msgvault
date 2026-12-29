// Package carddavcmd manages CardDAV connections, sync and person publication through the daemon.
package carddavcmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mscontacts"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// Commands supplies daemon access and local credential handling for CardDAV.
type Commands struct {
	Open               func(context.Context) (*daemonclient.Client, error)
	UsageError         func(*cobra.Command, error) error
	ReadPassword       func() (string, error)
	AuthorizeGoogle    func(cmd *cobra.Command, email, app string, manual bool) error
	AuthorizeMicrosoft func(cmd *cobra.Command, email string, headless, force bool) error
}

func (c Commands) Add() *cobra.Command {
	var schedule, connection string
	var disabled, google, msContacts, icloud, headless bool
	var oauthApp string
	cmd := &cobra.Command{Use: "add-carddav <base-url> <username> | --google <email> | --microsoft <email> | --icloud <apple-id>", Short: "Discover and configure a CardDAV account", Args: func(cmd *cobra.Command, args []string) error {
		if google || msContacts || icloud {
			return cobra.ExactArgs(1)(cmd, args)
		}
		return cobra.ExactArgs(2)(cmd, args)
	}}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		selector, err := c.connection(cmd, connection)
		if err != nil {
			return err
		}
		if !google && oauthApp != "" {
			return c.UsageError(cmd, errors.New("--oauth-app requires --google"))
		}
		if google && msContacts {
			return c.UsageError(cmd, errors.New("--google and --microsoft cannot be combined"))
		}
		if icloud && (google || msContacts) {
			return c.UsageError(cmd, errors.New("--icloud cannot be combined with --google or --microsoft"))
		}
		if headless && !msContacts {
			return c.UsageError(cmd, errors.New("--headless requires --microsoft"))
		}
		if msContacts {
			// The daemon looks the token up under the lowercased email.
			args[0] = strings.ToLower(strings.TrimSpace(args[0]))
			if err := c.AuthorizeMicrosoft(cmd, args[0], headless, false); err != nil {
				return err
			}
		}
		var password string
		if !google && !msContacts {
			password, err = c.ReadPassword()
			if err != nil {
				return err
			}
		}
		baseURL, username := carddav.GoogleDiscoveryURL, args[0]
		if msContacts {
			baseURL = mscontacts.GraphBaseURL
		} else if icloud {
			baseURL = carddav.ICloudDiscoveryURL
		} else if !google {
			baseURL, username = args[0], args[1]
		}
		client, err := c.Open(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		body := generated.SaveCardDAVAccountBody{BaseURL: baseURL, Username: username, Password: &password, Enabled: !disabled, Connection: selector}
		if google {
			provider := generated.Google
			body.Provider = &provider
			body.OauthApp = &oauthApp
			body.Password = nil
		}
		if msContacts {
			provider := generated.Microsoft
			body.Provider = &provider
			body.Password = nil
		}
		if schedule != "" {
			body.Schedule = &schedule
		}
		resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.SaveCardDAVAccountResp, error) {
			return api.SaveCardDAVAccountWithResponse(cmd.Context(), &generated.SaveCardDAVAccountRequestOptions{Body: &body})
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Configured CardDAV account %s with %d discovered address books\n",
			textutil.SanitizeTerminal(resp.JSON200.Username), resp.JSON200.Books)
		return nil
	}
	cmd.Flags().StringVar(&connection, "connection", "", "Connection name (default when omitted)")
	cmd.Flags().BoolVar(&google, "google", false, "Use Google Contacts with an authorized OAuth token")
	cmd.Flags().BoolVar(&icloud, "icloud", false, "Use iCloud Contacts with an Apple app-specific password")
	cmd.Flags().StringVar(&oauthApp, "oauth-app", "", "Named Google OAuth application")
	cmd.Flags().BoolVar(&msContacts, "microsoft", false, "Use Microsoft 365 or Outlook.com contacts through Microsoft Graph")
	cmd.Flags().BoolVar(&headless, "headless", false, "Sign in to Microsoft with a device code instead of a browser")
	cmd.Flags().StringVar(&schedule, "schedule", "", "cron schedule for background synchronization")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "save the connection without enabling synchronization")
	return cmd
}

func (c Commands) Sync() *cobra.Command {
	var full bool
	var connection string
	cmd := &cobra.Command{Use: "sync-carddav", Short: "Synchronize enabled CardDAV connections", Args: cobra.NoArgs}
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		selector, err := c.connection(cmd, connection)
		if err != nil {
			return err
		}
		client, err := c.Open(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		body := generated.SyncCardDAVBody{Full: &full, Connection: selector}
		resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.SyncCardDAVResp, error) {
			return api.SyncCardDAVWithResponse(cmd.Context(), &generated.SyncCardDAVRequestOptions{Body: &body})
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "CardDAV sync: %d books, %d created, %d updated, %d removed\n", resp.JSON200.Books, resp.JSON200.Created, resp.JSON200.Updated, resp.JSON200.Removed)
		if resp.JSON200.BindingConflicts != nil && *resp.JSON200.BindingConflicts > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "%d CardDAV binding conflicts archive-wide at this run. Run msgvault carddav bind-participants --dry-run for details.\n", *resp.JSON200.BindingConflicts)
		}
		if resp.JSON200.Status != nil && *resp.JSON200.Status != "succeeded" {
			for _, outcome := range resp.JSON200.Connections {
				if outcome.Status != "succeeded" {
					code := "sync_failed"
					if outcome.ErrorCode != nil {
						code = *outcome.ErrorCode
					}
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "CardDAV %s: %s\n", textutil.SanitizeTerminal(outcome.Connection), textutil.SanitizeTerminal(code))
				}
			}
			return fmt.Errorf("CardDAV sync %s", *resp.JSON200.Status)
		}
		return nil
	}
	cmd.Flags().StringVar(&connection, "connection", "", "Sync one saved connection, including disabled connections")
	cmd.Flags().BoolVar(&full, "full", false, "force a full address-book reconciliation")
	return cmd
}

func (c Commands) authorizeGoogle() *cobra.Command {
	var app string
	var manual bool
	cmd := &cobra.Command{
		Use:   "authorize-google <email>",
		Short: "Authorize Google Contacts for CardDAV",
		Long:  "Authorize Google Contacts on this machine. Reuse a matching Google authorization when available, or store separate CardDAV credentials. Then select Google Contacts in CardDAV settings. For a remote daemon, copy the token to that host using the same OAuth client configuration.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.AuthorizeGoogle(cmd, strings.ToLower(strings.TrimSpace(args[0])), app, manual)
		},
	}
	cmd.Flags().StringVar(&app, "oauth-app", "", "Named Google OAuth application")
	cmd.Flags().BoolVar(&manual, "no-browser", false, "Print the authorization URL without opening a browser")
	return cmd
}

// authorizeMicrosoft signs in without saving a connection, so
// an existing connection keeps its schedule and enabled state.
func (c Commands) authorizeMicrosoft() *cobra.Command {
	var headless bool
	cmd := &cobra.Command{
		Use:   "authorize-microsoft <email>",
		Short: "Authorize Microsoft contacts for CardDAV",
		Long:  "Sign in to Microsoft for contacts on this machine, without saving a connection. Then save the connection in CardDAV settings, or run add-carddav --microsoft with this email. For a remote daemon, copy the token to that host.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return c.AuthorizeMicrosoft(cmd, strings.ToLower(strings.TrimSpace(args[0])), headless, true)
		},
	}
	cmd.Flags().BoolVar(&headless, "headless", false, "Sign in with a device code instead of a browser")
	return cmd
}

func (c Commands) Manage() *cobra.Command {
	root := &cobra.Command{Use: "carddav", Short: "Manage CardDAV connections, books, and conflicts"}
	books := &cobra.Command{Use: "books", Short: "List discovered CardDAV address books", Args: cobra.NoArgs, RunE: c.books}
	books.Flags().String("connection", "", "List books for one saved connection")
	var writeTarget, subscribed, lookup, chatHandles bool
	var publishPolicy string
	setRole := &cobra.Command{Use: "set-role <book-id>", Short: "Set all roles for a CardDAV address book", Args: cobra.ExactArgs(1)}
	setRole.RunE = func(cmd *cobra.Command, args []string) error {
		id, err := c.positiveID(cmd, args[0])
		if err != nil {
			return err
		}
		body := generated.UpdateCardDAVBookRolesBody{WriteTarget: writeTarget, Subscribed: subscribed, LookupSource: lookup}
		if cmd.Flags().Changed("publish-policy") {
			policy := generated.CardDAVBookRolesRequestPublishPolicy(publishPolicy)
			body.PublishPolicy = &policy
		}
		if cmd.Flags().Changed("chat-handles") {
			body.ChatHandles = &chatHandles
		}
		client, err := c.Open(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.UpdateCardDAVBookRolesResp, error) {
			return api.UpdateCardDAVBookRolesWithResponse(cmd.Context(), &generated.UpdateCardDAVBookRolesRequestOptions{PathParams: &generated.UpdateCardDAVBookRolesPath{ID: id}, Body: &body})
		})
		if err != nil {
			return err
		}
		return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
	}
	setRole.Flags().BoolVar(&writeTarget, "write-target", false, "make this the subscribed publication target")
	setRole.Flags().BoolVar(&subscribed, "subscribed", false, "import unbound cards and synchronize changes")
	setRole.Flags().BoolVar(&lookup, "lookup-source", false, "retain cards for identity lookup")
	setRole.Flags().StringVar(&publishPolicy, "publish-policy", "", "manual (publish only people you choose) or all (publish every eligible saved person on each sync, including Private Notes and people you unpublished before upgrading); omit to keep the write target's policy")
	setRole.Flags().BoolVar(&chatHandles, "chat-handles", false, "publish linked public chat handles with --write-target --subscribed. Omitting --chat-handles preserves the current write target's sharing setting. Use --chat-handles=false to stop sharing. Repeat all current role flags because omitted roles are cleared")
	books.AddCommand(setRole)
	conflicts := &cobra.Command{Use: "conflicts", Short: "Inspect and resolve CardDAV conflicts"}
	conflicts.AddCommand(&cobra.Command{Use: "list", Short: "List unresolved CardDAV conflicts", Args: cobra.NoArgs, RunE: c.conflicts})
	conflicts.AddCommand(&cobra.Command{Use: "show <conflict-id>", Short: "Show safe base, local, and remote summaries for a CardDAV conflict", Args: cobra.ExactArgs(1), RunE: c.showConflict})
	resolve := &cobra.Command{Use: "resolve <conflict-id> <keep_local|keep_remote>", Short: "Resolve one CardDAV conflict", Args: cobra.ExactArgs(2), RunE: c.resolve}
	conflicts.AddCommand(resolve)
	root.AddCommand(c.participantBindings(), books, conflicts)
	root.AddCommand(c.authorizeGoogle(), c.authorizeMicrosoft())
	root.AddCommand(&cobra.Command{Use: "connections", Short: "List saved CardDAV connections", Args: cobra.NoArgs, RunE: c.connections})
	return root
}

func (c Commands) books(cmd *cobra.Command, _ []string) error {
	name, err := cmd.Flags().GetString("connection")
	if err != nil {
		return fmt.Errorf("read CardDAV connection flag: %w", err)
	}
	selector, err := c.connection(cmd, name)
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListCardDAVBooksResp, error) {
		return api.ListCardDAVBooksWithResponse(cmd.Context(), &generated.ListCardDAVBooksRequestOptions{Query: &generated.ListCardDAVBooksQuery{Connection: selector}})
	})
	if err != nil {
		return err
	}
	w := textutil.NewTableWriter(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(w, "ID\tCONNECTION\tNAME\tWRITE\tSUBSCRIBED\tLOOKUP\tRECONCILE\tCHAT HANDLES\tPOLICY")
	for _, b := range resp.JSON200.Books {
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%t\t%t\t%t\t%t\t%t\t%s\n", b.ID, optionalString(b.Connection),
			textutil.SanitizeTerminal(b.Name), b.WriteTarget, b.Subscribed,
			b.LookupSource, b.NeedsFullReconcile, b.ChatHandles != nil && *b.ChatHandles, textutil.SanitizeTerminal(string(b.PublishPolicy)))
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush CardDAV address books: %w", err)
	}
	return nil
}

func (c Commands) conflicts(cmd *cobra.Command, _ []string) error {
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListCardDAVConflictsResp, error) {
		return api.ListCardDAVConflictsWithResponse(cmd.Context())
	})
	if err != nil {
		return err
	}
	return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
}

func (c Commands) showConflict(cmd *cobra.Command, args []string) error {
	id, err := c.positiveID(cmd, args[0])
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetCardDAVConflictResp, error) {
		return api.GetCardDAVConflictWithResponse(cmd.Context(), &generated.GetCardDAVConflictRequestOptions{PathParams: &generated.GetCardDAVConflictPath{ID: id}})
	})
	if err != nil {
		return err
	}
	return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
}

func (c Commands) resolve(cmd *cobra.Command, args []string) error {
	id, err := c.positiveID(cmd, args[0])
	if err != nil {
		return err
	}
	choice := generated.CardDAVResolveRequestChoice(args[1])
	if err = choice.Validate(); err != nil {
		return c.UsageError(cmd, err)
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	body := generated.ResolveCardDAVConflictBody{Choice: choice}
	_, err = daemonclient.APIResponseWithStatuses(client, []int{http.StatusOK}, func(api *apiclient.Client) (*generated.ResolveCardDAVConflictResp, error) {
		return api.ResolveCardDAVConflictWithResponse(cmd.Context(), &generated.ResolveCardDAVConflictRequestOptions{PathParams: &generated.ResolveCardDAVConflictPath{ID: id}, Body: &body})
	})
	return err
}

func (c Commands) positiveID(cmd *cobra.Command, raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, c.UsageError(cmd, errors.New("ID must be a positive integer"))
	}
	return id, nil
}

func (c Commands) Person(action string, publish bool) *cobra.Command {
	direction := "from"
	if publish {
		direction = "to"
	}
	cmd := &cobra.Command{Use: action + " <person-id>", Short: strings.ToUpper(action[:1]) + action[1:] + " a person " + direction + " CardDAV", Args: cobra.ExactArgs(1)}
	var preview bool
	var approvalToken string
	if publish {
		cmd.Flags().BoolVar(&preview, "preview", false, "Print the exact vCard and approval token as JSON without publishing")
		cmd.Flags().StringVar(&approvalToken, "approve", "", "Approve a --preview token; conflicts also need explicit keep_local resolution")
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		id, err := c.positiveID(cmd, args[0])
		if err != nil {
			return err
		}
		if preview && approvalToken != "" {
			return c.UsageError(cmd, errors.New("--preview and --approve cannot be combined"))
		}
		client, err := c.Open(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		switch {
		case preview:
			resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.PreviewCardDAVPublicationResp, error) {
				return api.PreviewCardDAVPublicationWithResponse(cmd.Context(), &generated.PreviewCardDAVPublicationRequestOptions{PathParams: &generated.PreviewCardDAVPublicationPath{PersonID: id}})
			})
			if err != nil {
				return err
			}
			return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), resp.JSON200, json.Deterministic(true))
		case approvalToken != "":
			body := generated.ApproveCardDAVPublicationBody{ApprovalToken: approvalToken}
			_, err = daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ApproveCardDAVPublicationResp, error) {
				return api.ApproveCardDAVPublicationWithResponse(cmd.Context(), &generated.ApproveCardDAVPublicationRequestOptions{PathParams: &generated.ApproveCardDAVPublicationPath{PersonID: id}, Body: &body})
			})
		case publish:
			_, err = daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.PublishCardDAVPersonResp, error) {
				return api.PublishCardDAVPersonWithResponse(cmd.Context(), &generated.PublishCardDAVPersonRequestOptions{PathParams: &generated.PublishCardDAVPersonPath{PersonID: id}})
			})
		default:
			_, err = daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.UnpublishCardDAVPersonResp, error) {
				return api.UnpublishCardDAVPersonWithResponse(cmd.Context(), &generated.UnpublishCardDAVPersonRequestOptions{PathParams: &generated.UnpublishCardDAVPersonPath{PersonID: id}})
			})
		}
		if err == nil {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Person %d CardDAV publication updated\n", id)
		}
		return err
	}
	return cmd
}

func (c Commands) connection(cmd *cobra.Command, name string) (*string, error) {
	if name == "" && !cmd.Flags().Changed("connection") {
		return nil, nil //nolint:nilnil // A nil selector deliberately means aggregate sync or an unfiltered read.
	}
	if err := config.ValidateCardDAVConnectionName(name); err != nil {
		return nil, c.UsageError(cmd, fmt.Errorf("invalid CardDAV connection: %w", err))
	}
	return &name, nil
}

func optionalString(value *string) string {
	if value == nil {
		return ""
	}
	return textutil.SanitizeTerminal(*value)
}

func (c Commands) connections(cmd *cobra.Command, _ []string) error {
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	response, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListCardDAVConnectionsResp, error) {
		return api.ListCardDAVConnectionsWithResponse(cmd.Context())
	})
	if err != nil {
		return err
	}
	w := textutil.NewTableWriter(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(w, "CONNECTION\tENABLED\tAVAILABLE\tSTATE")
	for _, connection := range response.JSON200.Connections {
		state := "configured"
		if connection.Orphaned {
			state = "orphaned (restore configuration)"
		}
		_, _ = fmt.Fprintf(w, "%s\t%t\t%t\t%s\n", textutil.SanitizeTerminal(connection.Connection), connection.Status.Enabled, connection.Status.Available, state)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush CardDAV connections: %w", err)
	}
	return nil
}
