package personcard

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"time"
)

var markdownEscaper = strings.NewReplacer(
	`\`, `\\`,
	"`", "\\`",
	`*`, `\*`,
	`_`, `\_`,
	`[`, `\[`,
	`]`, `\]`,
	`(`, `\(`,
	`)`, `\)`,
	`#`, `\#`,
	`<`, `\<`,
	`>`, `\>`,
	`|`, `\|`,
	"\r", " ",
	"\n", " ",
)

// EscapeMarkdown neutralizes Markdown structural syntax in untrusted archive text.
func EscapeMarkdown(s string) string {
	return markdownEscaper.Replace(s)
}

// RenderMarkdown formats a Card as a compact, cited Markdown brief.
func RenderMarkdown(card Card) string {
	var b strings.Builder

	name := card.Person.UntrustedText.DisplayName
	if name == "" {
		name = fmt.Sprintf("person:%d", card.Person.PersonID)
	}
	b.WriteString("# ")
	b.WriteString(EscapeMarkdown(name))
	var roleParts []string
	if card.Person.UntrustedText.Title != "" {
		roleParts = append(roleParts, EscapeMarkdown(card.Person.UntrustedText.Title))
	}
	if card.Person.UntrustedText.OrganizationName != "" {
		roleParts = append(roleParts, EscapeMarkdown(card.Person.UntrustedText.OrganizationName))
	}
	if len(roleParts) > 0 {
		b.WriteString(" — ")
		b.WriteString(strings.Join(roleParts, ", "))
	}
	b.WriteByte('\n')

	if len(card.Person.Emails) > 0 {
		escaped := make([]string, len(card.Person.Emails))
		for i, email := range card.Person.Emails {
			escaped[i] = EscapeMarkdown(email)
		}
		fmt.Fprintf(&b, "Emails: %s\n", strings.Join(escaped, ", "))
	}

	if li := card.LastInteraction; li != nil && li.At != nil {
		fmt.Fprintf(&b, "Last interaction: %s", formatDate(*li.At))
		if li.Channel != "" {
			fmt.Fprintf(&b, " · %s", li.Channel)
		}
		if li.Direction != "" && li.Direction != "unknown" {
			fmt.Fprintf(&b, " (%s)", li.Direction)
		}
		if li.Ref != "" {
			fmt.Fprintf(&b, " [%s]", li.Ref)
		}
		if li.CadenceOverdueAtAsOf {
			b.WriteString(" · cadence overdue")
		}
		if li.ProjectionStale {
			b.WriteString(" · contact state stale")
		}
		b.WriteByte('\n')
	} else if li != nil && li.ProjectionStale {
		b.WriteString("Last interaction: pending · contact state stale\n")
	}

	if card.Brief != nil && card.Brief.Text != "" {
		b.WriteString("\n## Brief\n")
		b.WriteString(EscapeMarkdown(card.Brief.Text))
		refs := make([]string, 0, len(card.Brief.Citations)+len(card.Brief.Evidence))
		refs = append(refs, card.Brief.Citations...)
		for _, ev := range card.Brief.Evidence {
			if !slices.Contains(refs, ev) {
				refs = append(refs, ev)
			}
		}
		if len(refs) > 0 {
			fmt.Fprintf(&b, " (v%d, %s) [%s]\n", card.Brief.Version, formatDate(card.Brief.GeneratedAt), strings.Join(refs, ", "))
		} else {
			fmt.Fprintf(&b, " (v%d, %s)\n", card.Brief.Version, formatDate(card.Brief.GeneratedAt))
		}
	}

	if len(card.Items) > 0 {
		b.WriteString("\n## Follow-ups\n")
		for _, item := range card.Items {
			label := item.Kind
			if item.Subkind != "" {
				label += "/" + item.Subkind
			}
			flags := ""
			if item.Overdue {
				flags += " [overdue]"
			}
			if item.Stale {
				flags += " [stale]"
			}
			text := EscapeMarkdown(item.UntrustedText.Text)
			if item.UntrustedText.Label != "" {
				text = EscapeMarkdown(item.UntrustedText.Label) + ": " + text
			}
			meta := item.Date
			if item.Kind == "action" {
				assignee := "unassigned"
				if item.UntrustedText.Assignee != "" {
					assignee = EscapeMarkdown(item.UntrustedText.Assignee)
				}
				text += fmt.Sprintf(" (assignee: %s)", assignee)
				if item.DateRole == "due" || item.DateRole == "recorded" {
					meta = item.DateRole + " " + item.Date
				}
			}
			fmt.Fprintf(&b, "- (%s%s) %s [%s · %s]\n", label, flags, text, meta, item.Cite.Ref)
		}
		if card.ItemsDroppedByRank > 0 {
			fmt.Fprintf(&b, "_%d more follow-up(s) omitted by rank limit; increase max_items (1-10) to see more._\n", card.ItemsDroppedByRank)
		}
	}

	if card.Meetings.Count > 0 {
		b.WriteString("\n## Meetings (last 365d)\n")
		if card.Coverage.MeetingsTruncated {
			fmt.Fprintf(&b, "Total: %d+ (capped)", card.Meetings.Count)
		} else {
			fmt.Fprintf(&b, "Total: %d", card.Meetings.Count)
		}
		if card.Meetings.LastMetAt != nil {
			fmt.Fprintf(&b, " · last participated: %s", formatDate(*card.Meetings.LastMetAt))
		}
		if card.Meetings.LastInvitedAt != nil {
			fmt.Fprintf(&b, " · last invited: %s", formatDate(*card.Meetings.LastInvitedAt))
		}
		b.WriteByte('\n')
		for _, m := range card.Meetings.Recent {
			title := EscapeMarkdown(m.Title)
			if title == "" {
				title = "(untitled)"
			}
			fmt.Fprintf(&b, "- %s · %s · %s [%s]\n", formatDate(m.Start), m.Basis, title, m.Ref)
		}
	}

	var capped []string
	if card.Coverage.LoopsTruncated {
		capped = append(capped, "open loops")
	}
	if card.Coverage.ActionsTruncated {
		capped = append(capped, "actions")
	}
	if card.Coverage.AgendaTruncated {
		capped = append(capped, "agenda")
	}
	if card.Coverage.MeetingsTruncated {
		capped = append(capped, "meetings")
	}
	if slices.Contains(card.Gaps, "facts_truncated") {
		capped = append(capped, "facts")
	}
	if len(capped) > 0 {
		fmt.Fprintf(&b, "\nPartial reads (capped): %s\n", strings.Join(capped, ", "))
	}

	if slices.Contains(card.Gaps, "open_loops_unparseable_skipped") {
		b.WriteString("\nWarning: some archived messages could not be parsed; a reply in one may have answered a listed open loop.\n")
	}
	if slices.Contains(card.Gaps, "actions_incomplete") {
		b.WriteString("\nWarning: some meeting action item projections were partial, unsupported, or unavailable.\n")
	}

	if len(card.Gaps) > 0 {
		labels := make([]string, 0, len(card.Gaps))
		for _, g := range card.Gaps {
			if g == "contact_state_none" || g == "facts_truncated" || g == "open_loops_unparseable_skipped" || g == "actions_incomplete" {
				continue
			}
			if label, ok := gapLabels[g]; ok && !slices.Contains(labels, label) {
				labels = append(labels, label)
			}
		}
		if len(labels) > 0 {
			b.WriteString("\nNo data: ")
			b.WriteString(strings.Join(labels, "; "))
			b.WriteByte('\n')
		}
	}

	return b.String()
}

// Budget sheds complete optional units until the rendered payload fits within maxBytes.
func Budget(card Card, format Format, maxBytes int) (Card, Omitted) {
	c := card
	c.Items = slices.Clone(card.Items)
	c.Meetings.Recent = slices.Clone(card.Meetings.Recent)
	if c.Brief != nil {
		b := *c.Brief
		c.Brief = &b
	}

	var omitted Omitted
	fits := func() bool {
		size, err := PayloadBytes(c, format)
		return err == nil && size <= maxBytes
	}
	if fits() {
		return c, omitted
	}
	if c.Brief != nil && c.Brief.Text != "" {
		c.Brief.Text = ""
		omitted.Brief = true
	}
	for !fits() && len(c.Items) > 0 {
		c.Items = c.Items[:len(c.Items)-1]
		omitted.Items++
	}
	for !fits() && len(c.Meetings.Recent) > 0 {
		c.Meetings.Recent = c.Meetings.Recent[:len(c.Meetings.Recent)-1]
		omitted.Meetings++
	}
	return c, omitted
}

// PayloadBytes returns the exact byte length of the rendered card payload:
// Markdown content bytes for FormatMarkdown, or deterministic Card JSON bytes for FormatJSON.
func PayloadBytes(card Card, format Format) (int, error) {
	if format == FormatMarkdown {
		return len(RenderMarkdown(card)), nil
	}
	b, err := json.Marshal(card,
		json.FormatNilSliceAsNull(false),
		jsontext.AllowInvalidUTF8(true),
		json.Deterministic(true),
	)
	if err != nil {
		return 0, fmt.Errorf("encode person card: %w", err)
	}
	return len(b), nil
}

// BuildResult enforces the payload byte budget and produces the shared response envelope.
func BuildResult(ref string, card Card, opts Options) (PersonCardResult, error) {
	if opts.Format == "" {
		opts.Format = FormatJSON
	}
	if opts.MaxBytes == 0 {
		opts.MaxBytes = DefaultMaxBytes
	}
	card, omitted := Budget(card, opts.Format, opts.MaxBytes)
	size, err := PayloadBytes(card, opts.Format)
	if err != nil {
		return PersonCardResult{}, err
	}
	if size > opts.MaxBytes {
		return PersonCardResult{}, ErrBudgetTooSmall
	}
	result := PersonCardResult{
		SchemaVersion: 1,
		Status:        "ok",
		Ref:           ref,
		AsOf:          card.AsOf,
		CollectedAt:   card.CollectedAt,
		Format:        opts.Format,
		ContentBytes:  size,
		Truncated:     omitted.Any(),
		Omitted:       omitted,
		Gaps:          card.Gaps,
		Candidates:    []Candidate{},
	}
	if opts.Format == FormatMarkdown {
		content := RenderMarkdown(card)
		result.Content = &content
	} else {
		result.Card = &card
	}
	return result, nil
}

// ResultForStatus returns a non-ok envelope for ambiguous, observed_only, or unknown refs.
func ResultForStatus(status, ref string, collected time.Time, opts Options, candidates []Candidate, participantID *int64) PersonCardResult {
	if opts.Format == "" {
		opts.Format = FormatJSON
	}
	if opts.AsOf.IsZero() {
		opts.AsOf = collected
	}
	r := PersonCardResult{
		SchemaVersion: 1,
		Status:        status,
		Ref:           ref,
		AsOf:          opts.AsOf.UTC(),
		CollectedAt:   collected.UTC(),
		Format:        opts.Format,
		Gaps:          []string{},
		Candidates:    []Candidate{},
	}
	switch status {
	case "observed_only":
		r.Gaps = []string{"not_a_saved_profile"}
		r.ParticipantID = participantID
	case StatusUnknown:
		r.Gaps = []string{"not_in_archive"}
	case "ambiguous":
		list := slices.Clone(candidates)
		slices.SortFunc(list, func(a, b Candidate) int {
			aIsPerson, bIsPerson := a.PersonID > 0, b.PersonID > 0
			if aIsPerson != bIsPerson {
				if aIsPerson {
					return -1
				}
				return 1
			}
			if c := cmp.Compare(a.PersonID, b.PersonID); c != 0 {
				return c
			}
			return cmp.Compare(a.ParticipantID, b.ParticipantID)
		})
		r.Truncated = len(list) > 5
		for _, c := range list[:min(5, len(list))] {
			c.ContentTrust = contentTrustSourceControlled
			c.DisplayName = cleanText(c.DisplayName, 120)
			r.Candidates = append(r.Candidates, c)
		}
	}
	return r
}
