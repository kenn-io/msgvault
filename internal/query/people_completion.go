package query

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/textutil"
)

const (
	DefaultPeopleCompletionLimit  = 8
	MaxPeopleCompletionLimit      = 20
	MaxPeopleCompletionQueryRunes = 256
)

type PeopleCompletionKind string

const (
	PeopleCompletionName         PeopleCompletionKind = "name"
	PeopleCompletionPhone        PeopleCompletionKind = "phone"
	PeopleCompletionEmail        PeopleCompletionKind = "email"
	PeopleCompletionUsername     PeopleCompletionKind = "username"
	PeopleCompletionIMPP         PeopleCompletionKind = "impp"
	PeopleCompletionOrganization PeopleCompletionKind = "organization"
	PeopleCompletionTitle        PeopleCompletionKind = "title"
	PeopleCompletionRole         PeopleCompletionKind = "role"
)

func (k PeopleCompletionKind) Valid() bool {
	switch k {
	case PeopleCompletionName, PeopleCompletionPhone, PeopleCompletionEmail,
		PeopleCompletionUsername, PeopleCompletionIMPP,
		PeopleCompletionOrganization, PeopleCompletionTitle, PeopleCompletionRole:
		return true
	default:
		return false
	}
}

type PeopleCompletionRequest struct {
	Query string
	Limit int
}

type PeopleCompletion struct {
	ParticipantID                  int64
	DisplayLabel                   string
	Kind                           PeopleCompletionKind
	Value                          string
	MatchValue                     string
	Source                         string
	CurrentRelationshipTemperature int       `json:"-"`
	LastAt                         time.Time `json:"-"`
}

type PeopleCompletionResponse struct {
	Rows          []PeopleCompletion
	CacheRevision string
}

type PeopleCompleter interface {
	CompletePeople(ctx context.Context, request PeopleCompletionRequest) (*PeopleCompletionResponse, error)
}

func NormalizePeopleCompletionText(value string) string {
	return strings.ToLower(strings.Join(strings.Fields(value), " "))
}

func NormalizePeopleCompletionUsernameText(value string) string {
	return strings.TrimLeft(NormalizePeopleCompletionText(value), "@")
}

func PeopleCompletionMatchRank(
	kind PeopleCompletionKind, queryText, value string,
) (int, bool) {
	queryText = textutil.FoldAccents(NormalizePeopleCompletionText(queryText))
	value = textutil.FoldAccents(NormalizePeopleCompletionText(value))
	if kind == PeopleCompletionUsername {
		queryText = strings.TrimLeft(queryText, "@")
		value = strings.TrimLeft(value, "@")
	}
	if queryText == "" || value == "" {
		return 0, false
	}
	if kind == PeopleCompletionPhone {
		queryDigits := PeopleCompletionDigits(queryText)
		valueDigits := PeopleCompletionDigits(value)
		if queryDigits != "" && valueDigits != "" {
			switch {
			case valueDigits == queryDigits:
				return 0, true
			case strings.HasPrefix(valueDigits, queryDigits):
				return 1, true
			case strings.Contains(valueDigits, queryDigits):
				return 2, true
			}
		}
	}
	switch {
	case value == queryText:
		return 0, true
	case strings.HasPrefix(value, queryText):
		return 1, true
	case strings.Contains(value, queryText):
		return 2, true
	default:
		return 0, false
	}
}

func PeopleCompletionKindRank(kind PeopleCompletionKind) int {
	switch kind {
	case PeopleCompletionName:
		return 0
	case PeopleCompletionPhone, PeopleCompletionEmail,
		PeopleCompletionUsername, PeopleCompletionIMPP:
		return 1
	case PeopleCompletionOrganization, PeopleCompletionTitle, PeopleCompletionRole:
		return 2
	default:
		return 3
	}
}

func SortPeopleCompletions(rows []PeopleCompletion, queryText string) {
	slices.SortStableFunc(rows, func(a, b PeopleCompletion) int {
		aMatch, _ := PeopleCompletionMatchRank(a.Kind, queryText, a.MatchValue)
		bMatch, _ := PeopleCompletionMatchRank(b.Kind, queryText, b.MatchValue)
		if order := cmp.Compare(aMatch, bMatch); order != 0 {
			return order
		}
		if order := cmp.Compare(PeopleCompletionKindRank(a.Kind), PeopleCompletionKindRank(b.Kind)); order != 0 {
			return order
		}
		if order := cmp.Compare(b.CurrentRelationshipTemperature, a.CurrentRelationshipTemperature); order != 0 {
			return order
		}
		if order := b.LastAt.Compare(a.LastAt); order != 0 {
			return order
		}
		if order := cmp.Compare(NormalizePeopleCompletionText(a.DisplayLabel), NormalizePeopleCompletionText(b.DisplayLabel)); order != 0 {
			return order
		}
		if order := cmp.Compare(a.ParticipantID, b.ParticipantID); order != 0 {
			return order
		}
		if order := cmp.Compare(a.Kind, b.Kind); order != 0 {
			return order
		}
		if order := cmp.Compare(NormalizePeopleCompletionText(a.Value), NormalizePeopleCompletionText(b.Value)); order != 0 {
			return order
		}
		return cmp.Compare(a.Source, b.Source)
	})
}

func PeopleCompletionDigits(value string) string {
	var digits strings.Builder
	for _, r := range value {
		if r >= '0' && r <= '9' {
			digits.WriteRune(r)
		}
	}
	return digits.String()
}
