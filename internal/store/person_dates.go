package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/vcard"
)

type PersonDateKind string

const (
	PersonDateBirthday    PersonDateKind = "birthday"
	PersonDateAnniversary PersonDateKind = "anniversary"
	PersonDateDeath       PersonDateKind = "death"
	PersonDateCustom      PersonDateKind = "custom"
)

func (k PersonDateKind) Valid() bool {
	switch k {
	case PersonDateBirthday, PersonDateAnniversary, PersonDateDeath, PersonDateCustom:
		return true
	default:
		return false
	}
}

type PersonDate struct {
	Envelope      ValueEnvelope  `json:"envelope"`
	PersonID      int64          `json:"person_id"`
	DateKind      PersonDateKind `json:"date_kind"`
	Label         *string        `json:"label,omitzero" nullable:"false"`
	Date          PartialDate    `json:"date"`
	DateText      *string        `json:"date_text,omitzero" nullable:"false"`
	CalendarScale *string        `json:"calendar_scale,omitzero" nullable:"false"`
	OriginalValue string         `json:"original_value"`
}

// PersonDateVCardProjection contains the property value and parameters
// rendered from a stored date. CardDAV inference review uses the same
// projection.
type PersonDateVCardProjection struct {
	Property      string  `json:"property"`
	Value         string  `json:"value"`
	ValueType     string  `json:"value_type"`
	CalendarScale *string `json:"calendar_scale"`
}

func (date PersonDate) VCardProjection() (PersonDateVCardProjection, bool) {
	var property string
	switch date.DateKind {
	case PersonDateBirthday:
		property = "BDAY"
	case PersonDateAnniversary:
		property = "ANNIVERSARY"
	case PersonDateDeath:
		property = "DEATHDATE"
	default:
		return PersonDateVCardProjection{}, false
	}
	value := vcardPartialDate(date.Date)
	valueType := "date"
	if date.DateText != nil && strings.TrimSpace(*date.DateText) != "" {
		value = vcard.EscapeText(*date.DateText)
		valueType = "text"
	}
	if value == "" {
		return PersonDateVCardProjection{}, false
	}
	return PersonDateVCardProjection{
		Property:      property,
		Value:         value,
		ValueType:     valueType,
		CalendarScale: vcardProjectionParameterValue(date.CalendarScale),
	}, true
}

func vcardPartialDate(date PartialDate) string {
	switch {
	case date.Year != nil && date.Month != nil && date.Day != nil:
		return fmt.Sprintf("%04d%02d%02d", *date.Year, *date.Month, *date.Day)
	case date.Year != nil && date.Month != nil:
		return fmt.Sprintf("%04d-%02d", *date.Year, *date.Month)
	case date.Year != nil:
		return fmt.Sprintf("%04d", *date.Year)
	case date.Month != nil && date.Day != nil:
		return fmt.Sprintf("--%02d%02d", *date.Month, *date.Day)
	case date.Month != nil:
		return fmt.Sprintf("--%02d", *date.Month)
	case date.Day != nil:
		return fmt.Sprintf("---%02d", *date.Day)
	default:
		return ""
	}
}

type PersonDateInput struct {
	DateKind      PersonDateKind     `json:"date_kind"`
	Label         *string            `json:"label,omitzero" nullable:"false"`
	Date          PartialDate        `json:"date"`
	DateText      *string            `json:"date_text,omitzero" nullable:"false"`
	CalendarScale *string            `json:"calendar_scale,omitzero" nullable:"false"`
	OriginalValue string             `json:"original_value"`
	Envelope      ValueEnvelopeInput `json:"envelope"`
}

var (
	ErrInvalidPersonDateKind  = errors.New("invalid person date kind")
	ErrPersonDateValueMissing = errors.New("person date requires a partial date or date text")
)

func (s *Store) AddPersonDateContext(
	ctx context.Context, personID int64, input PersonDateInput,
) (*PersonDate, error) {
	var result *PersonDate
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if err := s.lockEmploymentPeopleTx(ctx, tx, personID); err != nil {
			return err
		}
		var err error
		result, err = s.addPersonDateTx(ctx, tx, personID, input)
		if err != nil {
			return err
		}
		if result.Envelope.ActiveUntil == nil && result.Envelope.SupersededAt == nil && provenanceIsInferred(result.Envelope.Source) {
			if _, ok := result.VCardProjection(); ok {
				if err := s.advancePersonInferenceExportRevisionTx(ctx, tx, personID); err != nil {
					return err
				}
			}
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return err
		}
		return nil
	})
	return result, err
}

func (s *Store) SupersedePersonDateContext(
	ctx context.Context, personID, dateID int64, activeUntil *time.Time,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if err := s.lockEmploymentPeopleTx(ctx, tx, personID); err != nil {
			if errors.Is(err, ErrPersonNotFound) {
				return ErrProfileValueNotFound
			}
			return err
		}
		before, err := getPersonDateTx(ctx, tx, personID, dateID)
		if err != nil {
			return err
		}
		if err := s.supersedePersonDateTx(ctx, tx, personID, dateID, activeUntil); err != nil {
			return err
		}
		if before.Envelope.ActiveUntil == nil && before.Envelope.SupersededAt == nil && provenanceIsInferred(before.Envelope.Source) {
			if _, ok := before.VCardProjection(); ok {
				if err := s.advancePersonInferenceExportRevisionTx(ctx, tx, personID); err != nil {
					return err
				}
			}
		}
		return s.bumpPersonRevisionsTx(ctx, tx, personID)
	})
}

func (s *Store) addPersonDateTx(
	ctx context.Context, tx *loggedTx, personID int64, input PersonDateInput,
) (*PersonDate, error) {
	if !input.DateKind.Valid() {
		return nil, ErrInvalidPersonDateKind
	}
	if input.Date.IsZero() && (input.DateText == nil || strings.TrimSpace(*input.DateText) == "") {
		return nil, ErrPersonDateValueMissing
	}
	if !input.Date.IsZero() {
		if err := input.Date.Validate(); err != nil {
			return nil, err
		}
	}
	original := strings.TrimSpace(input.OriginalValue)
	if original == "" {
		if input.Date.IsZero() {
			original = strings.TrimSpace(*input.DateText)
		} else {
			original = input.Date.String()
		}
	}
	env, err := resolveProfileEnvelopeTx(
		ctx, tx, "person_dates", "date_kind", personID, input.DateKind, input.Envelope,
	)
	if err != nil {
		return nil, err
	}
	args := []any{personID, input.DateKind, stringValue(input.Label)}
	args = append(args, PartialDateArgs(input.Date)...)
	args = append(args, stringValue(input.DateText), stringValue(input.CalendarScale), original)
	args = append(args, profileEnvelopeArgs(env)...)
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO person_dates (
		person_id, date_kind, label, date_year, date_month, date_day,
		date_text, calendar_scale, original_value, `+profileEnvelopeWriteColumns+`,
		created_at, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		`+s.dialect.Now()+`, `+s.dialect.Now()+`
	) RETURNING id`, args...).Scan(&id); err != nil {
		return nil, fmt.Errorf("add person date: %w", err)
	}
	return getPersonDateTx(ctx, tx, personID, id)
}

func (s *Store) listPersonDatesTx(
	ctx context.Context, tx *loggedTx, personID int64, currentOnly bool,
) ([]PersonDate, error) {
	query := personDateSelect + ` WHERE person_id = ?`
	if currentOnly {
		query += ` AND active_until IS NULL AND superseded_at IS NULL`
	}
	query += ` ORDER BY date_kind,
		CASE WHEN pref IS NULL THEN 1 ELSE 0 END, pref, ordinal, id`
	return queryProfileRowsTx(ctx, tx, query, scanPersonDate, personID)
}

func (s *Store) supersedePersonDateTx(
	ctx context.Context, tx *loggedTx, personID, dateID int64, activeUntil *time.Time,
) error {
	return s.supersedeProfileValueTx(
		ctx, tx, "person_dates", personID, dateID, activeUntil,
	)
}

const personDateSelect = `SELECT
	id, person_id, date_kind, label, date_year, date_month, date_day,
	date_text, calendar_scale, original_value, ` + profileEnvelopeReadColumns + `
	FROM person_dates`

func getPersonDateTx(
	ctx context.Context, tx *loggedTx, personID, id int64,
) (*PersonDate, error) {
	date, err := scanPersonDate(tx.QueryRowContext(ctx,
		personDateSelect+` WHERE person_id = ? AND id = ?`, personID, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProfileValueNotFound
	}
	return date, err
}

func scanPersonDate(row scanner) (*PersonDate, error) {
	var date PersonDate
	var label, dateText, calendarScale sql.NullString
	var year, month, day sql.NullInt64
	var env profileEnvelopeScanValues
	dest := []any{
		&date.Envelope.ID, &date.PersonID, &date.DateKind, &label,
		&year, &month, &day, &dateText, &calendarScale, &date.OriginalValue,
	}
	dest = append(dest, env.destinations()...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	date.Label = nullStringPtr(label)
	date.Date = ScanPartialDate(year, month, day)
	date.DateText = nullStringPtr(dateText)
	date.CalendarScale = nullStringPtr(calendarScale)
	if err := env.apply(&date.Envelope); err != nil {
		return nil, err
	}
	return &date, nil
}
