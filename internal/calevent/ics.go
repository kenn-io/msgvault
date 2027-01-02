package calevent

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	ical "github.com/emersion/go-ical"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/vcard"
)

// EmailInviteSQL identifies email-derived events; source merges preserve source types.
func EmailInviteSQL(messageType, sourceType, archiveOnly string) string {
	return fmt.Sprintf("(COALESCE(%s, '') = 'calendar_event' AND COALESCE(%s, '') NOT IN ('gcal', 'mscalendar', 'caldav', 'ics', 'message_import') AND %s)", messageType, sourceType, archiveOnly)
}

// ErrNoEvent reports a calendar without a VEVENT, such as one holding only
// tasks or journal entries.
var ErrNoEvent = errors.New("calendar has no VEVENT")

// maxRetainedICSBytes bounds what one calendar's events retain together. Each
// event of a larger file repeats the shared calendar lines.
var maxRetainedICSBytes = 256 << 20

// ICSMetadata records the accepted revision independently of the retained raw.
type ICSMetadata struct {
	// SeriesID links an exception whose organizer differs from its series.
	SeriesID string    `json:"series_id,omitempty"`
	Status   string    `json:"status,omitempty"`
	AllDay   bool      `json:"all_day"`
	Sequence int64     `json:"sequence"`
	Start    string    `json:"start,omitempty"`
	End      string    `json:"end,omitempty"`
	TimeZone string    `json:"time_zone,omitempty"`
	ICalUID  string    `json:"ical_uid,omitempty"`
	Stamp    time.Time `json:"ics_stamp"`
	// Superseded marks an occurrence edit that a calendar server undid while
	// keeping its series, or that a later emailed series update left without
	// its occurrence. It stays archived but overrides nothing.
	Superseded bool `json:"superseded,omitzero"`
	// Organizer replaces the retained event's organizer in its IDs once a later
	// import added or removed one, so a series and its edited dates stay linked.
	// It is empty when that import named no organizer.
	Organizer *string `json:"organizer,omitzero"`
}

type ICSComponent struct {
	Event                                          Event
	UID                                            string
	Sequence                                       int64
	Stamp                                          time.Time
	Summary, Description, Location, OrganizerEmail string
	Raw                                            []byte
}

// ICSMessageID is source-local and stable across input ordering and revisions.
func ICSMessageID(organizer, uid, recurrenceID string) string {
	sum := sha256.Sum256([]byte(textutil.JSONStrings(organizer, uid, recurrenceID)))
	return "calendar-invite:" + hex.EncodeToString(sum[:])
}

func (e *Event) setICSIdentity(organizer, uid string) {
	var recurrenceID string
	if e.Original != nil {
		recurrenceID = e.Original.Key()
	}
	e.ProviderEventID = ICSMessageID(organizer, uid, recurrenceID)
	if e.SeriesProviderID != "" {
		e.SeriesProviderID = ICSMessageID(organizer, uid, "")
	}
}

// SkippedICSEvent records a VEVENT skipped during lenient calendar parsing.
type SkippedICSEvent struct {
	Index   int
	UID     string
	Summary string
	Reason  string
}

// Label identifies the skipped event for logs and CLI output.
func (s SkippedICSEvent) Label() string {
	switch {
	case s.Summary != "" && s.UID != "":
		return fmt.Sprintf("event %d (%q, UID %s)", s.Index, s.Summary, s.UID)
	case s.Summary != "":
		return fmt.Sprintf("event %d (%q)", s.Index, s.Summary)
	case s.UID != "":
		return fmt.Sprintf("event %d (UID %s)", s.Index, s.UID)
	default:
		return fmt.Sprintf("event %d", s.Index)
	}
}

type parseICSOptions struct {
	retainedCancellation bool
	singleCalendar       bool
	lenient              bool
}

// DecodeICS reads a retained event; metadata carries the accepted status.
func DecodeICS(raw, metadata []byte, calendarZone string) (Event, bool, error) {
	var meta ICSMetadata
	if err := json.Unmarshal(metadata, &meta); err != nil {
		return Event{}, false, fmt.Errorf("decode ICS metadata: %w", err)
	}
	if meta.Superseded {
		return Event{}, false, nil
	}
	// A MIME-only cancellation can omit both METHOD and DTSTART in retained raw.
	components, _, err := parseICS(raw, "", calendarZone, parseICSOptions{
		retainedCancellation: meta.Status == "cancelled",
		singleCalendar:       true,
	})
	if err != nil {
		return Event{}, false, err
	}
	if len(components) != 1 {
		return Event{}, false, errors.New("stored ICS requires one VEVENT")
	}
	e := components[0].Event
	e.ICalUID = components[0].UID
	if meta.Organizer != nil {
		e.setICSIdentity(*meta.Organizer, e.ICalUID)
	}
	if e.Original != nil && meta.SeriesID != "" {
		e.SeriesProviderID = meta.SeriesID
	}
	if meta.Status != "" {
		e.Status = meta.Status
		if e.Status == "cancelled" && e.Kind == kindException {
			e.Start, e.End = nil, nil
			e.StartDate, e.EndDate = "", ""
			e.AllDay = e.Original.AllDay
		}
	}
	return e, true, nil
}

// icsEventZoneComponents keeps only the VTIMEZONE definitions an event references.
func icsEventZoneComponents(zones []*ical.Component, event *ical.Component, calendarZone string) []*ical.Component {
	used := icsEventZones(event)
	used[calendarZone] = true
	return slices.DeleteFunc(slices.Clone(zones), func(comp *ical.Component) bool {
		tzid := comp.Props.Get("TZID")
		if tzid == nil {
			return true
		}
		return !used[normalizeICSZone(tzid.Value)]
	})
}

func encodeICSEvent(cal *ical.Calendar, zones []*ical.Component, event *ical.Component, calendarZone string) ([]byte, error) {
	retained := ical.NewCalendar()
	retained.Props = maps.Clone(cal.Props)
	if retained.Props == nil {
		retained.Props = make(ical.Props)
	}
	if retained.Props.Get(ical.PropProductID) == nil {
		retained.Props.SetText(ical.PropProductID, "-//msgvault//retained//EN")
	}
	if retained.Props.Get(ical.PropVersion) == nil {
		retained.Props.SetText(ical.PropVersion, "2.0")
	}
	retained.Props.SetText("X-WR-TIMEZONE", calendarZone)

	retainedEvent := event
	if event.Props.Get(ical.PropDateTimeStamp) == nil {
		copied := *event
		copied.Props = maps.Clone(event.Props)
		if copied.Props == nil {
			copied.Props = make(ical.Props)
		}
		copied.Props.SetDateTime(ical.PropDateTimeStamp, time.Unix(0, 0).UTC())
		retainedEvent = &copied
	}
	retained.Children = append(slices.Clone(zones), retainedEvent)
	var buf bytes.Buffer
	err := ical.NewEncoder(&buf).Encode(retained)
	return buf.Bytes(), err
}

// ParseICS accepts one or more VCALENDAR blocks. A single-calendar,
// single-event file is retained byte for byte; each event of a larger file
// keeps its own VEVENT and the shared calendar lines. An unreadable event
// rejects the calendar.
func ParseICS(raw []byte, method, calendarZone string) ([]ICSComponent, error) {
	components, _, err := parseICS(raw, method, calendarZone, parseICSOptions{})
	return components, err
}

// ParseICSLenient parses one or more VCALENDAR blocks, skipping individual
// unreadable VEVENTs instead of rejecting the whole calendar. It returns an
// error if the stream cannot be decoded or if every VEVENT in the calendar was
// skipped.
func ParseICSLenient(raw []byte, method, calendarZone string) ([]ICSComponent, []SkippedICSEvent, error) {
	return parseICS(raw, method, calendarZone, parseICSOptions{lenient: true})
}

func decodeICSCalendars(raw []byte, singleCalendar bool) ([]*ical.Calendar, error) {
	// RFC 5545 requires UTF-8, but some producers write another charset
	// without declaring it. Convert it as email text is; the caller still
	// retains the original bytes.
	text := raw
	if !utf8.Valid(text) {
		// A fold can split a UTF-8 character (RFC 5545 §3.1).
		text = []byte(textutil.UnfoldICS(string(raw)))
		decoded, name := textutil.DecodeDeclared(text, "", false)
		if name == "" {
			decoded = textutil.EnsureUTF8(string(text))
		}
		text = []byte(decoded)
	}
	decoder := ical.NewDecoder(bytes.NewReader(bytes.TrimPrefix(text, []byte{0xef, 0xbb, 0xbf})))
	var calendars []*ical.Calendar
	for {
		cal, err := decoder.Decode()
		if err != nil {
			if errors.Is(err, io.EOF) && len(calendars) > 0 {
				break
			}
			return nil, fmt.Errorf("decode iCalendar: %w", err)
		}
		calendars = append(calendars, cal)
		if singleCalendar {
			if _, err := decoder.Decode(); !errors.Is(err, io.EOF) {
				return nil, errors.New("calendar has trailing content")
			}
			break
		}
	}
	return calendars, nil
}

func parseICS(raw []byte, method, calendarZone string, opts parseICSOptions) (out []ICSComponent, skipped []SkippedICSEvent, err error) {
	defer func() {
		if recover() != nil {
			out = nil
			skipped = nil
			err = errors.New("malformed iCalendar parameters")
		}
	}()
	calendars, err := decodeICSCalendars(raw, opts.singleCalendar)
	if err != nil {
		return nil, nil, err
	}
	retainWholeFile := len(calendars) == 1 && len(calendars[0].Events()) == 1
	retainedBytes := 0
	eventIndex := 0
	sawEvent := false
	sawIgnoredMethod := false

	for _, cal := range calendars {
		calMethod, err := icsMethod(cal, method)
		if err != nil {
			return nil, nil, err
		}
		switch calMethod {
		case "REPLY", "REFRESH", "COUNTER", "DECLINECOUNTER":
			sawIgnoredMethod = true
			continue
		}
		declaredZone, err := propText(cal.Props, "X-WR-TIMEZONE")
		if err != nil {
			return nil, nil, err
		}
		calZone := normalizeICSZone(cmp.Or(calendarZone, strings.TrimSpace(declaredZone), "UTC"))
		events := cal.Events()
		if len(events) == 0 {
			continue
		}
		sawEvent = true
		var zoneComponents []*ical.Component
		for _, comp := range cal.Children {
			if comp.Name == ical.CompTimezone {
				zoneComponents = append(zoneComponents, comp)
			}
		}
		vzones := parseVTimezones(zoneComponents)
		for _, event := range events {
			eventIndex++
			comp := event.Component
			result, perr := parseAndRetainICSEvent(cal, zoneComponents, vzones, comp, calMethod, calZone, raw, retainWholeFile, opts.retainedCancellation, &retainedBytes)
			if perr != nil {
				if !opts.lenient || errors.Is(perr, errRetainedICSExceedsLimit) {
					return nil, nil, fmt.Errorf("VEVENT %d: %w", eventIndex, perr)
				}
				skipped = append(skipped, SkippedICSEvent{
					Index:   eventIndex,
					UID:     bestEffortPropText(comp.Props, "UID"),
					Summary: bestEffortPropText(comp.Props, "SUMMARY"),
					Reason:  perr.Error(),
				})
				continue
			}
			out = append(out, result)
		}
	}
	if !sawEvent {
		if sawIgnoredMethod {
			return nil, nil, nil
		}
		return nil, nil, ErrNoEvent
	}
	if len(out) == 0 && len(skipped) > 0 {
		return nil, skipped, fmt.Errorf("no valid VEVENT in calendar (%d skipped; first: %s: %s)", len(skipped), skipped[0].Label(), skipped[0].Reason)
	}
	return out, skipped, nil
}

var errRetainedICSExceedsLimit = errors.New("calendar is too large")

func parseAndRetainICSEvent(
	cal *ical.Calendar,
	zoneComponents []*ical.Component,
	vzones map[string]*time.Location,
	comp *ical.Component,
	method, calendarZone string,
	raw []byte,
	retainWholeFile, retainedCancellation bool,
	retainedBytes *int,
) (result ICSComponent, err error) {
	defer func() {
		if recover() != nil {
			result = ICSComponent{}
			err = errors.New("malformed iCalendar parameters")
		}
	}()
	loc, err := resolveZone(calendarZone, vzones)
	if err != nil {
		return ICSComponent{}, fmt.Errorf("calendar time zone: %w", err)
	}
	work := cloneICSComponent(comp)
	if err := normalizeICSParams(work.Props, vzones); err != nil {
		return ICSComponent{}, err
	}
	result, err = parseICSEvent(work, method, loc, vzones, retainedCancellation)
	if err != nil {
		return ICSComponent{}, err
	}
	retained := raw
	if !retainWholeFile {
		retained, err = encodeICSEvent(cal, icsEventZoneComponents(zoneComponents, comp, calendarZone), comp, calendarZone)
		if err != nil {
			return ICSComponent{}, fmt.Errorf("retain VEVENT: %w", err)
		}
		if *retainedBytes += len(retained); *retainedBytes > maxRetainedICSBytes {
			return ICSComponent{}, fmt.Errorf("%w: its events retain more than %d bytes", errRetainedICSExceedsLimit, maxRetainedICSBytes)
		}
	}
	result.Raw = bytes.Clone(retained)
	return result, nil
}

func cloneICSComponent(comp *ical.Component) *ical.Component {
	copied := *comp
	copied.Props = make(ical.Props, len(comp.Props))
	for name, values := range comp.Props {
		cloned := make([]ical.Prop, len(values))
		for i, prop := range values {
			if prop.Params != nil {
				params := make(ical.Params, len(prop.Params))
				for k, v := range prop.Params {
					params[k] = slices.Clone(v)
				}
				prop.Params = params
			}
			cloned[i] = prop
		}
		copied.Props[name] = cloned
	}
	return &copied
}

func bestEffortPropText(props ical.Props, name string) string {
	if text, err := propText(props, name); err == nil {
		return strings.TrimSpace(text)
	}
	if prop := props.Get(name); prop != nil {
		return strings.TrimSpace(textutil.ReplaceNUL(prop.Value))
	}
	return ""
}

func icsMethod(cal *ical.Calendar, method string) (string, error) {
	declared, err := propText(cal.Props, "METHOD")
	if err != nil {
		return "", err
	}
	declared = strings.ToUpper(strings.TrimSpace(declared))
	method = strings.ToUpper(strings.TrimSpace(method))
	if declared != "" && method != "" && declared != method {
		return "", fmt.Errorf("calendar method %q differs from MIME method %q", declared, method)
	}
	method = cmp.Or(declared, method)
	switch method {
	case "", "REQUEST", "PUBLISH", "CANCEL", "REPLY", "REFRESH", "COUNTER", "DECLINECOUNTER":
		return method, nil
	default:
		return "", fmt.Errorf("unsupported calendar method %q", method)
	}
}

func propText(props ical.Props, name string) (string, error) {
	prop := props.Get(name)
	if prop == nil {
		return "", nil
	}
	parts, err := prop.TextList()
	if err != nil {
		if prop.ValueType() != ical.ValueText {
			return "", fmt.Errorf("%s: %w", name, err)
		}
		parts = unescapeICSTextListLenient(prop.Value)
	}
	text := parts[0]
	switch name {
	case "UID", "SUMMARY", "LOCATION", "DESCRIPTION", "X-ALT-DESC":
		// These fields contain one string, even when the sender left commas unescaped.
		text = strings.Join(parts, ",")
	}
	return textutil.ReplaceNUL(text), nil
}

// unescapeICSTextListLenient handles RFC 5545 text escapes plus non-standard
// escapes such as "\:" emitted by some calendar exporters, keeping any other
// backslash sequence intact.
func unescapeICSTextListLenient(s string) []string {
	var parts []string
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			if i+1 >= len(s) {
				b.WriteByte('\\')
				continue
			}
			i++
			switch s[i] {
			case '\\', ',', ';', ':':
				b.WriteByte(s[i])
			case 'n', 'N':
				b.WriteByte('\n')
			default:
				b.WriteByte('\\')
				b.WriteByte(s[i])
			}
		case ',':
			parts = append(parts, b.String())
			b.Reset()
		default:
			b.WriteByte(s[i])
		}
	}
	parts = append(parts, b.String())
	return parts
}

var icsDates = regexp.MustCompile(`^[0-9]{8}(,[0-9]{8})*$`)

// Normalize bare dates and resolve Windows IDs and libical's prefixed IANA names.
func normalizeICSParams(props ical.Props, vzones map[string]*time.Location) error {
	for name, values := range props {
		for i, prop := range values {
			switch name {
			case "DTSTART", "DTEND", "RECURRENCE-ID", "RDATE", "EXDATE":
				if prop.Params.Get("VALUE") == "" && icsDates.MatchString(prop.Value) {
					prop.Params.Set("VALUE", "DATE")
				}
			}
			zone := normalizeICSZone(prop.Params.Get("TZID"))
			parsedTime := (name == "DTSTART" || name == "DTEND" || name == "RECURRENCE-ID" || name == "DTSTAMP") && i == 0 && prop.ValueType() != ical.ValueDate && !strings.HasSuffix(prop.Value, "Z")
			if zone != "" && !parsedTime {
				if _, err := resolveZone(zone, vzones); err != nil {
					return err
				}
			}
			prop.Params.Set("TZID", zone)
		}
	}
	return nil
}

func normalizeICSZone(zone string) string {
	if iana, ok := strings.CutPrefix(zone, "/freeassociation.sourceforge.net/"); ok {
		zone = strings.TrimPrefix(iana, "Tzfile/")
	}
	if mapped := windowsZones[zone]; mapped != "" {
		if _, err := time.LoadLocation(zone); err != nil {
			return mapped
		}
	}
	return zone
}

func icsTime(p *ical.Prop, loc *time.Location, vzones map[string]*time.Location) (time.Time, bool, error) {
	if p == nil {
		return time.Time{}, false, nil
	}
	if date := p.ValueType() == ical.ValueDate; date || strings.HasSuffix(p.Value, "Z") {
		layout := "20060102T150405Z"
		if date {
			layout = "20060102"
		}
		v, err := time.Parse(layout, p.Value)
		if err != nil {
			return time.Time{}, false, fmt.Errorf("parse calendar time: %w", err)
		}
		return v, date, nil
	}
	if zone := p.Params.Get("TZID"); zone != "" {
		var err error
		if loc, err = resolveZone(zone, vzones); err != nil {
			return time.Time{}, false, fmt.Errorf("load calendar time zone: %w", err)
		}
	}
	v, err := calrecur.ParseLocalDateTime("20060102T150405", p.Value, loc)
	return v, false, err
}

var icsDurationPattern = regexp.MustCompile(`(?i)^\+?P(?:(\d+)W|(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?)?)$`)

// icsDuration splits a DURATION into nominal days and exact elapsed time.
func icsDuration(value string) (int, time.Duration, error) {
	m := icsDurationPattern.FindStringSubmatch(value)
	if m == nil || strings.ContainsRune("PpTt", rune(value[len(value)-1])) {
		return 0, 0, errors.New("invalid calendar DURATION")
	}
	var n [5]int64
	for i, s := range m[1:] {
		if s == "" {
			continue
		}
		v, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 0, 0, errors.New("calendar DURATION exceeds limit")
		}
		n[i] = v
	}
	if n[1] > int64(math.MaxInt) || n[0] > (int64(math.MaxInt)-n[1])/7 {
		return 0, 0, errors.New("calendar DURATION exceeds limit")
	}
	days := n[0]*7 + n[1]
	var secs int64
	for i, multiplier := range [...]int64{3600, 60, 1} {
		if n[i+2] > (int64(math.MaxInt64/time.Second)-secs)/multiplier {
			return 0, 0, errors.New("calendar DURATION exceeds limit")
		}
		secs += n[i+2] * multiplier
	}
	return int(days), time.Duration(secs) * time.Second, nil
}

func parseICSEvent(comp *ical.Component, method string, loc *time.Location, vzones map[string]*time.Location, retainedCancellation bool) (ICSComponent, error) {
	p := comp.Props
	c := ICSComponent{OrganizerEmail: icsEmail(p.Get("ORGANIZER"))}
	for name, target := range map[string]*string{"UID": &c.UID, "SUMMARY": &c.Summary, "DESCRIPTION": &c.Description, "LOCATION": &c.Location} {
		text, err := propText(p, name)
		if err != nil {
			return ICSComponent{}, err
		}
		*target = text
	}
	if strings.TrimSpace(c.Description) == "" {
		alt, err := propText(p, "X-ALT-DESC")
		if err != nil {
			return ICSComponent{}, err
		}
		c.Description = alt
	}

	e := Event{Kind: "single", Status: "confirmed", CalendarTimeZone: loc.String()}
	if strings.TrimSpace(c.UID) == "" {
		return ICSComponent{}, errors.New("event has no UID")
	}
	if seq := p.Get("SEQUENCE"); seq != nil {
		n, err := strconv.ParseInt(seq.Value, 10, 64)
		if err != nil || n < 0 {
			return ICSComponent{}, errors.New("invalid SEQUENCE")
		}
		c.Sequence = n
	}
	status, err := (&ical.Event{Component: comp}).Status()
	if err != nil {
		return ICSComponent{}, fmt.Errorf("STATUS: %w", err)
	}
	if status != "" {
		e.Status = strings.ToLower(string(status))
	}
	if method == "CANCEL" {
		e.Status = "cancelled"
	}
	start, allDay, err := icsTime(p.Get("DTSTART"), loc, vzones)
	if err != nil {
		return ICSComponent{}, fmt.Errorf("DTSTART: %w", err)
	}
	if start.IsZero() && e.Status != "cancelled" && !retainedCancellation {
		return ICSComponent{}, errors.New("active event requires DTSTART")
	}
	end, endAllDay, err := icsTime(p.Get("DTEND"), loc, vzones)
	if err != nil {
		return ICSComponent{}, fmt.Errorf("DTEND: %w", err)
	}
	if p.Get("DTEND") != nil && p.Get("DURATION") != nil {
		return ICSComponent{}, errors.New("event has both DTEND and DURATION")
	}
	if !start.IsZero() && p.Get("DTEND") != nil && endAllDay != allDay {
		return ICSComponent{}, errors.New("DTEND value type differs from DTSTART")
	}
	days, elapsed := 0, time.Duration(0)
	if dur := p.Get("DURATION"); dur != nil && end.IsZero() {
		if days, elapsed, err = icsDuration(dur.Value); err != nil {
			return ICSComponent{}, err
		}
		if allDay && elapsed != 0 {
			if elapsed%(24*time.Hour) != 0 {
				return ICSComponent{}, errors.New("all-day DURATION must be whole days")
			}
			extraDays := int64(elapsed / (24 * time.Hour))
			if extraDays > int64(math.MaxInt-days) {
				return ICSComponent{}, errors.New("calendar DURATION exceeds limit")
			}
			days += int(extraDays)
			elapsed = 0
		}
	} else if allDay {
		days = 1
	}
	if !start.IsZero() {
		if allDay {
			e.AllDay = true
			e.StartDate = start.Format(time.DateOnly)
			if end.IsZero() {
				end = start.AddDate(0, 0, days)
			} else if end.Equal(start) {
				// Some exporters write DTEND == DTSTART for single-day all-day events.
				end = start.AddDate(0, 0, 1)
			}
			e.EndDate = end.Format(time.DateOnly)
			if e.EndDate <= e.StartDate {
				return ICSComponent{}, errors.New("event ends before its start")
			}
			if start, _, err = calrecur.CivilDateBoundary(e.StartDate, loc); err != nil {
				return ICSComponent{}, fmt.Errorf("DTSTART: %w", err)
			}
			if end, _, err = calrecur.CivilDateBoundary(e.EndDate, loc); err != nil {
				return ICSComponent{}, fmt.Errorf("DTEND: %w", err)
			}
		} else if end.IsZero() {
			// Nominal days keep the wall time across offset changes;
			// hours, minutes and seconds are exact elapsed time.
			end = start
			if days > 0 {
				if end, err = calrecur.AddNominalDuration(start, days, 0); err != nil {
					return ICSComponent{}, fmt.Errorf("DURATION: %w", err)
				}
			}
			end = end.Add(elapsed)
		}
		if end.Before(start) {
			return ICSComponent{}, errors.New("event ends before its start")
		}
		e.EventTimeZone = start.Location().String()
		first := start.UTC()
		e.Start = &first
		last := end.UTC()
		e.End = &last
	}
	recurrenceID := ""
	if rid := p.Get("RECURRENCE-ID"); rid != nil {
		if value := rid.Params.Get("RANGE"); value != "" {
			if !strings.EqualFold(value, "THISANDFUTURE") {
				return ICSComponent{}, errors.New("RECURRENCE-ID: invalid RANGE")
			}
			e.Recurrence = append(e.Recurrence, "RECURRENCE-ID;RANGE=THISANDFUTURE:"+rid.Value)
		}
		original, date, err := icsTime(rid, loc, vzones)
		if err != nil {
			return ICSComponent{}, fmt.Errorf("RECURRENCE-ID: %w", err)
		}
		e.Kind = kindException
		e.Original = &calrecur.Identity{Instant: original.UTC(), AllDay: date}
		if date {
			e.Original.Date = original.Format(time.DateOnly)
		}
		if start.IsZero() {
			e.AllDay = date
		}
		if e.Status == "cancelled" {
			e.Start, e.End = nil, nil
			e.StartDate, e.EndDate = "", ""
			e.AllDay = date
		}
		recurrenceID = e.Original.Key()
	}
	e.ProviderEventID = ICSMessageID(c.OrganizerEmail, c.UID, recurrenceID)
	if e.Kind == kindException {
		e.SeriesProviderID = ICSMessageID(c.OrganizerEmail, c.UID, "")
	}
	for _, name := range []string{"RRULE", "RDATE", "EXDATE", "EXRULE"} {
		for _, prop := range p.Values(name) {
			value := prop.Value
			tzid := prop.Params.Get("TZID")
			omitTZID := false
			if (name == "RDATE" || name == "EXDATE") && prop.ValueType() == ical.ValueDateTime {
				var resolveLoc *time.Location
				if tzid == "" {
					resolveLoc = loc
				} else if _, err := time.LoadLocation(tzid); err != nil {
					if custom, err := resolveZone(tzid, vzones); err == nil {
						resolveLoc = custom
					}
				}
				if resolveLoc != nil {
					values := strings.Split(value, ",")
					valid := true
					for i, v := range values {
						date := prop
						date.Value = v
						if tzid != "" {
							date.Params = maps.Clone(prop.Params)
							delete(date.Params, "TZID")
						}
						resolved, _, err := icsTime(&date, resolveLoc, vzones)
						if err != nil {
							valid = false
							break
						}
						values[i] = resolved.UTC().Format("20060102T150405Z")
					}
					if valid {
						value = strings.Join(values, ",")
						if tzid != "" {
							omitTZID = true
						}
					}
				}
			}
			var line strings.Builder
			line.WriteString(name)
			for _, param := range []string{"VALUE", "TZID"} {
				if param == "TZID" && omitTZID {
					continue
				}
				if v := prop.Params.Get(param); v != "" {
					line.WriteString(";" + param + "=" + v)
				}
			}
			line.WriteString(":" + value)
			e.Recurrence = append(e.Recurrence, line.String())
		}
	}
	if len(e.Recurrence) > 0 && e.Kind != kindException && !allDay {
		if dur := p.Get("DURATION"); dur != nil {
			parts := icsDurationPattern.FindStringSubmatch(dur.Value)
			if parts[1] != "" || parts[2] != "" {
				e.Recurrence = append(e.Recurrence, "DURATION:"+dur.Value)
			}
		}
		if prop := p.Get("DTSTART"); prop != nil && !strings.HasSuffix(prop.Value, "Z") && start.In(start.Location()).Format("20060102T150405") != prop.Value {
			e.Recurrence = append(e.Recurrence, "DTSTART;TZID="+start.Location().String()+":"+prop.Value)
		}
	}
	if len(e.Recurrence) > 0 && e.Kind != kindException {
		e.Kind = "series"
		e.SeriesProviderID = e.ProviderEventID
	}
	organizer := p.Get("ORGANIZER")
	organizerAttendeeEmail := ""
	if organizer != nil {
		organizerAttendeeEmail = icsAttendeeEmail(organizer)
	}
	organizerSeen := false
	for _, a := range p.Values("ATTENDEE") {
		email := icsAttendeeEmail(&a)
		name := a.Params.Get("CN")
		role := "required"
		switch {
		case IsRoomAttendee(email, strings.EqualFold(a.Params.Get("CUTYPE"), "RESOURCE") || strings.EqualFold(a.Params.Get("CUTYPE"), "ROOM")):
			role = "room"
		case strings.EqualFold(a.Params.Get("ROLE"), "OPT-PARTICIPANT"):
			role = "optional"
		}
		if (email != "" && email == organizerAttendeeEmail) || (organizer != nil && strings.TrimSpace(organizer.Value) != "" && strings.TrimSpace(a.Value) == strings.TrimSpace(organizer.Value)) {
			organizerSeen = true
			if strings.TrimSpace(name) == "" {
				name = organizer.Params.Get("CN")
			}
			role = "organizer"
		}
		rsvp := "unknown"
		switch strings.ToUpper(a.Params.Get("PARTSTAT")) {
		case "ACCEPTED":
			rsvp = "accepted"
		case "DECLINED":
			rsvp = "declined"
		case "TENTATIVE":
			rsvp = "tentative"
		case "", "NEEDS-ACTION":
			rsvp = "needs_action"
		}
		e.Attendees = append(e.Attendees, Attendee{Email: email, DisplayName: textutil.ReplaceNUL(name), Role: role, RSVP: rsvp})
	}
	if organizer := p.Get("ORGANIZER"); c.OrganizerEmail != "" && !organizerSeen {
		e.Attendees = append(e.Attendees, Attendee{Email: c.OrganizerEmail, DisplayName: textutil.ReplaceNUL(organizer.Params.Get("CN")), Role: "organizer", RSVP: "unknown"})
	}
	stamp, _, err := icsTime(p.Get("DTSTAMP"), time.UTC, vzones)
	if err != nil {
		return ICSComponent{}, fmt.Errorf("DTSTAMP: %w", err)
	}
	// Stored projections encode instants as JSON, which allows years up to 9999,
	// and PostgreSQL dates have no year 0.
	instants := []time.Time{stamp}
	if e.Start != nil {
		instants = append(instants, *e.Start)
	}
	if e.End != nil {
		instants = append(instants, *e.End)
	}
	if e.Original != nil {
		original := e.Original.Instant
		if e.Original.AllDay {
			if original, err = time.Parse(time.DateOnly, e.Original.Date); err != nil {
				return ICSComponent{}, fmt.Errorf("RECURRENCE-ID: %w", err)
			}
		}
		instants = append(instants, original)
	}
	for _, instant := range instants {
		if year := instant.UTC().Year(); year < 1 || year > 9999 {
			return ICSComponent{}, errors.New("event time is outside years 1 to 9999")
		}
	}
	c.Event, c.Stamp = e, stamp
	return c, nil
}

func icsEmail(p *ical.Prop) string {
	if p == nil || !strings.HasPrefix(strings.ToLower(p.Value), "mailto:") {
		return ""
	}
	addr := strings.TrimSpace(p.Value[len("mailto:"):])
	// RFC 6068 percent-encodes mailbox characters such as "+" as %2B, so decode
	// them to keep one mailbox under one spelling. A malformed escape or one
	// that decodes to invalid UTF-8 keeps the address as written.
	if decoded, err := url.PathUnescape(addr); err == nil && utf8.ValidString(decoded) {
		addr = decoded
	}
	return textutil.ReplaceNUL(strings.ToLower(addr))
}

func icsAttendeeEmail(p *ical.Prop) string {
	if strings.HasPrefix(strings.ToLower(p.Value), "mailto:") {
		return icsEmail(p)
	}
	values := p.Params.Values("EMAIL")
	if len(values) != 1 {
		return ""
	}
	decoded, err := vcard.DecodeParameterValue(values[0])
	if err != nil || strings.Contains(decoded, "\n") {
		return ""
	}
	parsed, err := mail.ParseAddress(strings.TrimSpace(decoded))
	if err != nil || parsed.Name != "" {
		return ""
	}
	return textutil.ReplaceNUL(strings.ToLower(parsed.Address))
}
