package store

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/vcard"
)

// ErrAmbiguousDirectoryLocality never includes address data in the error.
var ErrAmbiguousDirectoryLocality = fmt.Errorf("%w: ambiguous locality, specify region or country", ErrInvalidDirectoryQuery)

// DirectoryLocationFilter selects exact postal components or a caller-defined circle.
type DirectoryLocationFilter struct {
	Locality      string     `json:"locality,omitempty"`
	Region        string     `json:"region,omitempty"`
	Country       string     `json:"country,omitempty"`
	NearLatitude  *float64   `json:"near_latitude,omitzero" nullable:"false"`
	NearLongitude *float64   `json:"near_longitude,omitzero" nullable:"false"`
	RadiusKM      *float64   `json:"radius_km,omitzero" nullable:"false"`
	PresentFrom   *time.Time `json:"present_from,omitempty"`
	PresentUntil  *time.Time `json:"present_until,omitempty"`
}

// DirectoryLocationMatch exposes evidence without street details or saved coordinates.
type DirectoryLocationMatch struct {
	AddressID    int64      `json:"address_id"`
	Locality     string     `json:"locality,omitempty"`
	Region       string     `json:"region,omitempty"`
	CountryCode  string     `json:"country_code,omitempty"`
	CountryName  string     `json:"country_name,omitempty"`
	Kind         string     `json:"kind"`
	Presence     string     `json:"presence"`
	Reason       string     `json:"reason"`
	DistanceKM   *float64   `json:"distance_km,omitzero" nullable:"false"`
	UncertaintyM *float64   `json:"uncertainty_m,omitzero" nullable:"false"`
	Source       Provenance `json:"source"`
	Conflicting  bool       `json:"conflicting,omitzero"`
	RecordedAt   time.Time  `json:"recorded_at"`
	ActiveFrom   *time.Time `json:"active_from,omitempty"`
	ActiveUntil  *time.Time `json:"active_until,omitempty"`
}

// DirectoryLocationCoverage counts people, never individual address rows.
type DirectoryLocationCoverage struct {
	Total         int `json:"total"`
	Matched       int `json:"matched"`
	NoAddress     int `json:"no_address"`
	NoLocality    int `json:"no_locality"`
	NoCoordinates int `json:"no_coordinates"`
	PastOnly      int `json:"past_only"`
}

// ParseDirectoryDate accepts an optional RFC3339 instant or UTC date. Only a
// date-only trip end includes the whole day. Contact bounds use midnight.
func ParseDirectoryDate(raw string, endOfDay bool) (*time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil //nolint:nilnil // An omitted bound has no value.
	}
	layout := time.RFC3339
	if len(raw) == len(time.DateOnly) {
		layout = time.DateOnly
	}
	value, err := time.Parse(layout, raw)
	if err != nil {
		return nil, fmt.Errorf("parse directory date: %w", err)
	}
	if endOfDay && layout == time.DateOnly {
		value = value.Add(24*time.Hour - time.Nanosecond)
	}
	return &value, nil
}

// ParseDirectoryLocation shares parameter and date semantics across HTTP, CLI and MCP.
// A supplied but empty parameter must not silently disable a filter.
func ParseDirectoryLocation(lookup func(string) (string, bool)) (*DirectoryLocationFilter, error) {
	var f DirectoryLocationFilter
	for _, field := range []struct {
		name   string
		target *string
	}{
		{"locality", &f.Locality}, {"region", &f.Region}, {"country", &f.Country},
	} {
		if raw, ok := lookup(field.name); ok {
			*field.target = strings.TrimSpace(raw)
			if *field.target == "" {
				return nil, fmt.Errorf("%w: empty %s", ErrInvalidDirectoryQuery, field.name)
			}
		}
	}
	for _, field := range []struct {
		name   string
		target **float64
	}{
		{"near_latitude", &f.NearLatitude}, {"near_longitude", &f.NearLongitude}, {"radius_km", &f.RadiusKM},
	} {
		if raw, ok := lookup(field.name); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil {
				return nil, fmt.Errorf("%w: %s must be numeric", ErrInvalidDirectoryQuery, field.name)
			}
			*field.target = &value
		}
	}
	for _, field := range []struct {
		name   string
		target **time.Time
	}{
		{"present_from", &f.PresentFrom}, {"present_until", &f.PresentUntil},
	} {
		if raw, ok := lookup(field.name); ok {
			value, err := ParseDirectoryDate(raw, field.name == "present_until")
			if err != nil || value == nil {
				return nil, fmt.Errorf("%w: %s must be RFC3339 or YYYY-MM-DD", ErrInvalidDirectoryQuery, field.name)
			}
			*field.target = value
		}
	}
	if f == (DirectoryLocationFilter{}) {
		return nil, nil //nolint:nilnil // No location parameters.
	}
	if err := f.Validate(); err != nil {
		return nil, err
	}
	return &f, nil
}

// Validate rejects incomplete circles, combined modes and one-sided windows.
func (f DirectoryLocationFilter) Validate() error {
	if f.NearLatitude != nil || f.NearLongitude != nil || f.RadiusKM != nil {
		if f.Locality != "" || f.Region != "" || f.Country != "" || f.NearLatitude == nil || f.NearLongitude == nil || f.RadiusKM == nil ||
			!(math.Abs(*f.NearLatitude) <= 90 && math.Abs(*f.NearLongitude) <= 180 && *f.RadiusKM > 0 && *f.RadiusKM <= 20000) {
			return fmt.Errorf("%w: near requires latitude (-90..90), longitude (-180..180) and radius_km (0, 20000] without locality, region or country", ErrInvalidDirectoryQuery)
		}
	} else if normalizeDirectoryText(f.Locality) == "" {
		return fmt.Errorf("%w: specify a locality or a circle", ErrInvalidDirectoryQuery)
	}
	for _, text := range []string{f.Locality, f.Region, f.Country} {
		if utf8.RuneCountInString(text) > maxDirectoryQueryRunes {
			return fmt.Errorf("%w: location is too long", ErrInvalidDirectoryQuery)
		}
	}
	if (f.PresentFrom == nil) != (f.PresentUntil == nil) || (f.PresentFrom != nil && f.PresentFrom.After(*f.PresentUntil)) {
		return fmt.Errorf("%w: present_from and present_until require an ordered pair", ErrInvalidDirectoryQuery)
	}
	return nil
}

func directoryDistanceKM(lat, lon float64, point vcard.GeoPoint) float64 {
	const rad = math.Pi / 180
	dy := math.Sin((point.Latitude - lat) * rad / 2)
	dx := math.Sin((point.Longitude - lon) * rad / 2)
	h := dy*dy + math.Cos(lat*rad)*math.Cos(point.Latitude*rad)*dx*dx
	return 2 * 6371.0088 * math.Asin(math.Sqrt(min(1, h)))
}

func (s *Store) directoryAddressesTx(ctx context.Context, tx *loggedTx, chunk []directoryPersonCandidate) (map[int64][]*PersonAddress, error) {
	ids := make([]int64, len(chunk))
	for i, c := range chunk {
		ids[i] = c.summary.ID
	}
	membership, args, err := s.meetingIDsMembership("person_id", ids)
	if err != nil {
		return nil, err
	}
	// History is needed for past_only. Leave street, free text and unrelated
	// vCard fields out of the whole-directory scan.
	rows, err := tx.QueryContext(ctx, `SELECT person_id, id, locality, region, country_code, country_name, geo_uri,
		type_label, type_tokens, source, created_at, active_from, active_until, superseded_at
		FROM person_addresses WHERE address_kind='postal' AND `+membership+` ORDER BY person_id, ordinal, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("read directory addresses: %w", err)
	}
	defer func() { _ = rows.Close() }()
	addresses := make(map[int64][]*PersonAddress, len(ids))
	for rows.Next() {
		var a PersonAddress
		var tokens *string
		e := &a.Envelope
		if err := rows.Scan(&a.PersonID, &e.ID, &a.Locality, &a.Region, &a.CountryCode, &a.CountryName, &a.GeoURI,
			&e.TypeLabel, &tokens, &e.Source, &e.CreatedAt, &e.ActiveFrom, &e.ActiveUntil, &e.SupersededAt); err != nil {
			return nil, fmt.Errorf("scan directory address: %w", err)
		}
		e.TypeTokens = splitTypeTokens(tokens)
		addresses[a.PersonID] = append(addresses[a.PersonID], &a)
	}
	return addresses, rows.Err()
}

func directoryAddressKind(e ValueEnvelope) string {
	kind := "other"
	for _, token := range append([]string{derefString(e.TypeLabel)}, e.TypeTokens...) {
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "work":
			return "work"
		case "temporary":
			kind = "temporary"
		case "home":
			if kind == "other" {
				kind = "home"
			}
		}
	}
	return kind
}

// match distinguishes missing evidence from a known location outside the filter.
func (f DirectoryLocationFilter) match(a *PersonAddress, m *DirectoryLocationMatch) (matches, known bool) {
	if f.RadiusKM != nil {
		point, ok := vcard.ParseGeoURI(derefString(a.GeoURI))
		if !ok {
			return false, false
		}
		distance := directoryDistanceKM(*f.NearLatitude, *f.NearLongitude, point)
		m.Reason, m.DistanceKM, m.UncertaintyM = "radius", &distance, point.UncertaintyM
		return distance <= *f.RadiusKM, true
	}
	m.Reason = "locality"
	city := normalizeDirectoryText(m.Locality)
	if city == "" || (f.Region != "" && m.Region == "") || (f.Country != "" && m.CountryCode == "" && m.CountryName == "") {
		return false, false
	}
	return city == f.Locality && (f.Region == "" || f.Region == normalizeDirectoryText(m.Region)) &&
		(f.Country == "" || f.Country == normalizeDirectoryText(m.CountryCode) || f.Country == normalizeDirectoryText(m.CountryName)), true
}

func (f DirectoryLocationFilter) evaluate(addresses []*PersonAddress, now time.Time, coverage *DirectoryLocationCoverage) []DirectoryLocationMatch {
	from, until := now, now
	if f.PresentFrom != nil {
		from, until = *f.PresentFrom, *f.PresentUntil
	}
	var matches []DirectoryLocationMatch
	var active, known, past bool
	for _, a := range addresses {
		e := a.Envelope
		kind := directoryAddressKind(e)
		if kind == "work" {
			continue
		}
		m := DirectoryLocationMatch{
			AddressID: e.ID, Source: e.Source, RecordedAt: e.CreatedAt, ActiveFrom: e.ActiveFrom, ActiveUntil: e.ActiveUntil,
			Locality: derefString(a.Locality), Region: derefString(a.Region), CountryCode: derefString(a.CountryCode),
			CountryName: derefString(a.CountryName), Kind: kind, Presence: "open",
		}
		match, resolved := f.match(a, &m)
		if e.SupersededAt != nil || (e.ActiveUntil != nil && e.ActiveUntil.Before(from)) {
			past = past || match
			continue
		}
		if e.ActiveFrom != nil && e.ActiveFrom.After(until) {
			continue
		}
		active = true
		known = known || resolved
		if !match {
			continue
		}
		if e.ActiveUntil != nil {
			m.Presence = "dated"
		}
		if kind == "home" {
			m.Conflicting = conflictingDirectoryHome(m, addresses, from, until)
		}
		matches = append(matches, m)
	}
	coverage.Total++
	switch {
	case len(matches) > 0:
		coverage.Matched++
	case past && (!active || known):
		coverage.PastOnly++
	case !active:
		coverage.NoAddress++
	case !known && f.RadiusKM != nil:
		coverage.NoCoordinates++
	case !known:
		coverage.NoLocality++
	}
	return matches
}

// Require the same region and country evidence across eligible matches.
// Only a saved pair can link a country code to a country name.
type directoryLocality struct {
	region, countryCode, countryName string
	seen, paired                     bool
}

func (p *directoryLocality) accepts(m DirectoryLocationMatch) bool {
	region := normalizeDirectoryText(m.Region)
	code, name := normalizeDirectoryText(m.CountryCode), normalizeDirectoryText(m.CountryName)
	if p.seen && (region != p.region ||
		(code == "" && name == "") != (p.countryCode == "" && p.countryName == "") ||
		(code != "" && p.countryCode != "" && code != p.countryCode) ||
		(name != "" && p.countryName != "" && name != p.countryName)) {
		return false
	}
	p.seen, p.region = true, region
	p.countryCode = cmp.Or(code, p.countryCode)
	p.countryName = cmp.Or(name, p.countryName)
	p.paired = p.paired || (code != "" && name != "")
	return true
}

func (s *Store) filterDirectoryLocationTx(ctx context.Context, tx *loggedTx, f *DirectoryLocationFilter, candidates []directoryPersonCandidate, now time.Time, coverage *DirectoryLocationCoverage) ([]directoryPersonCandidate, error) {
	filtered := candidates[:0]
	var place directoryLocality
	for chunk := range slices.Chunk(candidates, 5000) {
		addresses, err := s.directoryAddressesTx(ctx, tx, chunk)
		if err != nil {
			return nil, err
		}
		for _, c := range chunk {
			c.summary.LocationMatches = f.evaluate(addresses[c.summary.ID], now, coverage)
			if f.Locality != "" {
				for _, match := range c.summary.LocationMatches {
					if !place.accepts(match) {
						return nil, ErrAmbiguousDirectoryLocality
					}
				}
			}
			if len(c.summary.LocationMatches) > 0 {
				filtered = append(filtered, c)
			}
		}
	}
	// A later match can supply the saved pair, regardless of sort order.
	if place.countryCode != "" && place.countryName != "" && !place.paired {
		return nil, ErrAmbiguousDirectoryLocality
	}
	return filtered, nil
}

// Compare only overlapping homes, including those outside the destination.
// A move during a trip is not evidence of conflicting homes.
func conflictingDirectoryHome(m DirectoryLocationMatch, addresses []*PersonAddress, start, end time.Time) bool {
	if m.ActiveFrom != nil && m.ActiveFrom.After(start) {
		start = *m.ActiveFrom
	}
	if m.ActiveUntil != nil && m.ActiveUntil.Before(end) {
		end = *m.ActiveUntil
	}
	differs := func(value string, other *string) bool {
		return value != "" && other != nil && *other != "" && normalizeDirectoryText(value) != normalizeDirectoryText(*other)
	}
	return slices.ContainsFunc(addresses, func(other *PersonAddress) bool {
		o := other.Envelope
		if o.ID == m.AddressID || o.SupersededAt != nil || directoryAddressKind(o) != "home" {
			return false
		}
		if (o.ActiveFrom != nil && o.ActiveFrom.After(end)) || (o.ActiveUntil != nil && o.ActiveUntil.Before(start)) {
			return false
		}
		return differs(m.Locality, other.Locality) || differs(m.Region, other.Region) ||
			differs(m.CountryCode, other.CountryCode) || differs(m.CountryName, other.CountryName)
	})
}
