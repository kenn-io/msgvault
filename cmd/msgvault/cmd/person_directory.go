package cmd

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newPersonDirectoryCommand() *cobra.Command {
	var after, before, sort, cursor, queryText, address, cadence string
	var dueWithinDays int64
	var jsonOutput bool
	var organization, category, contactState string
	var organizationID, limit int64
	command := &cobra.Command{
		Use:   "directory",
		Short: "Find saved people by name, address, location, or last contact",
		Long: `Find durable people without semantic search or changing profiles.
--query uses lexical matching over current curated names, contact points,
and organizations. --address matches a literal, case-insensitive substring
of current bound participant addresses and identifiers or curated contact
points. Observed participants without a saved person are not returned.
Use --locality for an exact city or --near with --radius-km for a circle.
No metro expansion or geocoding. Filters combine to narrow the Directory page.`,
		Example: `  msgvault person directory --query "Alex Example"
  msgvault person directory --address alex@example.test --json
  msgvault person directory --locality Toronto --region Ontario --country CA
  msgvault person directory --near 43.6532,-79.3832 --radius-km 40`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			query, err := personDirectoryQuery(cmd, after, before, sort, cursor, queryText, address)
			if err != nil {
				return err
			}
			location, err := personDirectoryLocation(cmd)
			if err != nil {
				return usageErr(cmd, err)
			}
			switch cadence {
			case "", store.CadenceOverdue, "due", "no_list", store.CadenceUnknown:
			default:
				return usageErr(cmd, errors.New("--cadence: must be overdue, due, no_list, or unknown"))
			}
			if cmd.Flags().Changed("due-within-days") {
				if cadence != "due" || dueWithinDays < 0 || dueWithinDays > 3660 {
					return usageErr(cmd, errors.New("--due-within-days requires --cadence due and a value from 0 to 3660"))
				}
				query.DueWithinDays = &dueWithinDays
			}
			if cadence != "" {
				query.Cadence = &cadence
			}
			if cmd.Flags().Changed("limit") {
				query.Limit = &limit
			}
			if organizationID != 0 {
				query.OrganizationID = &organizationID
			}
			if organization != "" {
				query.Organization = &organization
			}
			if category != "" {
				query.Category = &category
			}
			if contactState != "" {
				query.ContactState = &contactState
			}
			client, _, err := OpenHTTPStore(cmd.Context())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			page, err := client.DirectoryPeople(cmd.Context(), *query, location)
			if err != nil {
				return err
			}
			return writePersonDirectoryPage(cmd, page, jsonOutput)
		},
	}
	command.Flags().Int64Var(&limit, "limit", 50, "Rows per page, maximum 100")
	command.Flags().Int64Var(&organizationID, "organization-id", 0, "Exact canonical organization ID; current employment only")
	command.Flags().StringVar(&organization, "organization", "", "Current canonical organization name")
	command.Flags().StringVar(&category, "category", "", "Current person category")
	command.Flags().StringVar(&contactState, "contact-state", "", "Archived contact state: active or inactive")
	command.Flags().StringVar(&queryText, "query", "", "Lexical query over current curated names, contact points, and organizations")
	command.Flags().StringVar(&address, "address", "", "Literal case-insensitive address or identifier substring (saved people only)")
	command.Flags().String("locality", "", "Exact saved city or locality")
	command.Flags().String("region", "", "Exact region with --locality")
	command.Flags().String("country", "", "Country name or code with --locality")
	command.Flags().String("near", "", "Circle center LAT,LON with --radius-km")
	command.Flags().Float64("radius-km", 0, "Positive radius in km with --near (max 20000)")
	command.Flags().String("present-from", "", "Window start with --present-until (YYYY-MM-DD or RFC3339)")
	command.Flags().String("present-until", "", "Inclusive window end (whole UTC date or RFC3339)")
	command.Flags().StringVar(&cadence, "cadence", "", "Filter: overdue, due, no_list, or unknown")
	command.Flags().Int64Var(&dueWithinDays, "due-within-days", 0, "UTC days ahead for --cadence due (0..3660)")
	command.Flags().StringVar(&after, "last-contact-after", "", "Contacted at or after this inclusive date (YYYY-MM-DD or RFC3339)")
	command.Flags().StringVar(&before, "last-contact-before", "", "Contacted at or before this inclusive date (YYYY-MM-DD or RFC3339)")
	command.Flags().StringVar(&sort, "sort", string(generated.LastContactDesc), "Directory order: name, last_contact_desc, last_contact_asc, most_overdue, or next_due")
	command.Flags().StringVar(&cursor, "cursor", "", "Opaque cursor from the previous page")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output the Directory page as JSON")
	return command
}

func personDirectoryLocation(cmd *cobra.Command) (*store.DirectoryLocationFilter, error) {
	flags := cmd.Flags()
	near, _ := flags.GetString("near")
	lat, lon, ok := strings.Cut(near, ",")
	if flags.Changed("near") && !ok {
		return nil, errors.New("--near requires LAT,LON")
	}
	return store.ParseDirectoryLocation(func(key string) (string, bool) {
		switch key {
		case "near_latitude":
			return lat, flags.Changed("near")
		case "near_longitude":
			return lon, flags.Changed("near")
		default:
			flag := flags.Lookup(strings.ReplaceAll(key, "_", "-"))
			return flag.Value.String(), flag.Changed
		}
	})
}

func personDirectoryQuery(cmd *cobra.Command, after, before, sort, cursor, queryText, address string) (*generated.ListDirectoryPeopleQuery, error) {
	lower, err := parsePersonSearchDate(after)
	if err != nil {
		return nil, usageErr(cmd, fmt.Errorf("--last-contact-after: %w", err))
	}
	upper, err := parsePersonSearchDate(before)
	if err != nil {
		return nil, usageErr(cmd, fmt.Errorf("--last-contact-before: %w", err))
	}
	if sort == "" {
		sort = string(generated.LastContactDesc)
	}
	order := generated.ListDirectoryPeopleQuerySort(sort)
	if err := order.Validate(); err != nil {
		return nil, usageErr(cmd, errors.New("--sort: must be name, last_contact_desc, last_contact_asc, most_overdue, or next_due"))
	}
	query := &generated.ListDirectoryPeopleQuery{LastContactAfter: lower, LastContactBefore: upper, Sort: &order}
	if queryText != "" {
		query.Q = &queryText
	}
	if address = strings.TrimSpace(address); address != "" {
		query.Address = &address
	}
	if cursor != "" {
		query.Cursor = &cursor
	}
	return query, nil
}

func writePersonDirectoryPage(cmd *cobra.Command, page *generated.DirectoryPeopleResponse, jsonOutput bool) error {
	if page == nil {
		return errors.New("person directory response was empty")
	}
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), page, json.Deterministic(true))
	}
	writer := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	header := "ID\tDISPLAY NAME\tLIST\tLAST CONTACT\tDUE\tSTATUS"
	if page.LocationCoverage != nil {
		header += "\tLOCALITY\tDIST\tKIND\tPRESENCE"
	}
	_, _ = fmt.Fprintln(writer, header)
	for _, person := range page.People {
		list, due, status := "-", "-", store.CadenceUnknown
		if cadence := person.Cadence; cadence != nil {
			if cadence.List != nil && *cadence.List != "" {
				list = textutil.SanitizeTerminal(*cadence.List)
			} else if cadence.FrequencyDays != nil {
				list = fmt.Sprintf("%d days", *cadence.FrequencyDays)
			}
			due = personDirectoryLastContact(cadence.DueAt)
			if cadence.Status != "" {
				status = textutil.SanitizeTerminal(cadence.Status)
			}
		}
		row := fmt.Sprintf("%d\t%s\t%s\t%s\t%s\t%s", person.ID, personDisplayName(person.DisplayName), list, personDirectoryLastContact(person.LastContactAt), due, status)
		if len(person.LocationMatches) == 0 {
			_, _ = fmt.Fprintln(writer, row)
		}
		for _, match := range person.LocationMatches {
			locality := optionalCLIString(match.Locality)
			for _, component := range []string{pointerString(match.Region), cmp.Or(pointerString(match.CountryCode), pointerString(match.CountryName))} {
				if component != "" {
					locality += ", " + component
				}
			}
			if match.Conflicting != nil && *match.Conflicting {
				locality += " (conflict)"
			}
			distance := "-"
			if match.DistanceKm != nil {
				distance = fmt.Sprintf("%.1f km", *match.DistanceKm)
			}
			_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n", row, textutil.SanitizeTerminal(locality), distance, textutil.SanitizeTerminal(match.Kind), textutil.SanitizeTerminal(match.Presence))
		}
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("write person directory: %w", err)
	}
	if c := page.LocationCoverage; c != nil {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Location: %d of %d matched, %d missing coordinates, %d missing locality, %d without address, %d past only\n", c.Matched, c.Total, c.NoCoordinates, c.NoLocality, c.NoAddress, c.PastOnly); err != nil {
			return err
		}
	}
	if page.NextCursor != nil && *page.NextCursor != "" {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Next cursor: %s\n", textutil.SanitizeTerminal(*page.NextCursor)); err != nil {
			return fmt.Errorf("write person directory cursor: %w", err)
		}
	}
	return nil
}

func personDirectoryLastContact(value *time.Time) string {
	if value == nil {
		return "-"
	}
	return value.UTC().Format(time.RFC3339)
}

func parsePersonSearchDate(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil //nolint:nilnil // An omitted optional date has no value and no error.
	}
	for _, layout := range []string{"2006-01-02", time.RFC3339} {
		parsed, err := time.Parse(layout, value)
		if err == nil {
			parsed = parsed.UTC()
			return &parsed, nil
		}
	}
	return nil, errors.New("must be YYYY-MM-DD or RFC3339")
}
