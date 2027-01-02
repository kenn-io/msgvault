package calevent

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"strings"

	ical "github.com/emersion/go-ical"
)

// MergeICSCancellation combines a newer cancellation snapshot with an older
// invitation (or earlier cancellation) of the same event. The newer
// cancellation's revision, status, and any supplied details take precedence;
// details omitted by the newer cancellation are filled from the older snapshot.
//
// When storedIsNewer is false (invitation stored first, cancellation arriving),
// detailChanged reports whether the newer cancellation supplied any detail
// value that differs from the stored invitation. When storedIsNewer is true
// (cancellation stored first, older invitation arriving), detailChanged reports
// whether the older invitation filled any detail missing from the stored
// cancellation.
func MergeICSCancellation(newerRaw, olderRaw []byte, calendarZone string, storedIsNewer bool) (merged ICSComponent, detailChanged bool, err error) {
	defer func() {
		if recover() != nil {
			merged = ICSComponent{}
			detailChanged = false
			err = errors.New("malformed iCalendar parameters")
		}
	}()
	newerCal, newerEvent, newerZones, err := decodeSingleICSEvent(newerRaw)
	if err != nil {
		return ICSComponent{}, false, err
	}
	olderCal, olderEvent, olderZones, err := decodeSingleICSEvent(olderRaw)
	if err != nil {
		return ICSComponent{}, false, err
	}

	newerProps := cloneICSComponent(newerEvent).Props
	olderProps := cloneICSComponent(olderEvent).Props
	mergedProps := cloneICSComponent(newerEvent).Props

	mergedProps.SetText("STATUS", "CANCELLED")

	filledFromOlder := false
	changedFromOlder := false

	// SUMMARY and LOCATION: keep newer's non-empty value, else inherit older's.
	for _, name := range []string{"SUMMARY", "LOCATION"} {
		newText := nonEmptyPropText(newerProps, name)
		oldText := nonEmptyPropText(olderProps, name)
		if newText != "" {
			if newText != oldText {
				changedFromOlder = true
			}
		} else if oldText != "" {
			mergedProps[name] = clonePropsSlice(olderProps[name])
			filledFromOlder = true
		}
	}

	// DESCRIPTION / X-ALT-DESC: keep newer's description pair if either is non-empty,
	// else inherit older's. Do not mix newer DESCRIPTION with older X-ALT-DESC.
	newDesc := nonEmptyPropText(newerProps, "DESCRIPTION")
	newAlt := nonEmptyPropText(newerProps, "X-ALT-DESC")
	oldDesc := nonEmptyPropText(olderProps, "DESCRIPTION")
	oldAlt := nonEmptyPropText(olderProps, "X-ALT-DESC")
	if newDesc != "" || newAlt != "" {
		if newDesc != oldDesc || newAlt != oldAlt {
			changedFromOlder = true
		}
	} else if oldDesc != "" || oldAlt != "" {
		if oldDesc != "" {
			mergedProps["DESCRIPTION"] = clonePropsSlice(olderProps["DESCRIPTION"])
		}
		if oldAlt != "" {
			mergedProps["X-ALT-DESC"] = clonePropsSlice(olderProps["X-ALT-DESC"])
		}
		filledFromOlder = true
	}

	// Timing (DTSTART, DTEND, DURATION): inherit from older when newer omits DTSTART;
	// if newer repeats the exact same DTSTART without end/duration, inherit older's end/duration.
	usedOlderTiming := false
	if newerProps.Get("DTSTART") == nil {
		if olderProps.Get("DTSTART") != nil {
			mergedProps["DTSTART"] = clonePropsSlice(olderProps["DTSTART"])
			delete(mergedProps, "DTEND")
			delete(mergedProps, "DURATION")
			if olderProps.Get("DTEND") != nil {
				mergedProps["DTEND"] = clonePropsSlice(olderProps["DTEND"])
			} else if olderProps.Get("DURATION") != nil {
				mergedProps["DURATION"] = clonePropsSlice(olderProps["DURATION"])
			}
			filledFromOlder = true
			usedOlderTiming = true
		}
	} else {
		sameStart := sameICSProp(newerProps.Get("DTSTART"), olderProps.Get("DTSTART"))
		newerHasEnd := newerProps.Get("DTEND") != nil || newerProps.Get("DURATION") != nil
		if !newerHasEnd && sameStart {
			if olderProps.Get("DTEND") != nil {
				mergedProps["DTEND"] = clonePropsSlice(olderProps["DTEND"])
				filledFromOlder = true
			} else if olderProps.Get("DURATION") != nil {
				mergedProps["DURATION"] = clonePropsSlice(olderProps["DURATION"])
				filledFromOlder = true
			}
		} else if !sameStart ||
			!sameICSProp(newerProps.Get("DTEND"), olderProps.Get("DTEND")) ||
			!sameICSProp(newerProps.Get("DURATION"), olderProps.Get("DURATION")) {
			changedFromOlder = true
		}
	}

	// RECURRENCE-ID: keep newer's if present, else older's.
	if newerProps.Get("RECURRENCE-ID") == nil && olderProps.Get("RECURRENCE-ID") != nil {
		mergedProps["RECURRENCE-ID"] = clonePropsSlice(olderProps["RECURRENCE-ID"])
		filledFromOlder = true
	}

	// Recurrence rules (RRULE, RDATE, EXDATE, EXRULE).
	recurNames := []string{"RRULE", "RDATE", "EXDATE", "EXRULE"}
	newerHasRecur := hasAnyProp(newerProps, recurNames)
	olderHasRecur := hasAnyProp(olderProps, recurNames)
	if newerHasRecur {
		for _, name := range recurNames {
			if !sameICSPropSlice(newerProps[name], olderProps[name]) {
				changedFromOlder = true
				break
			}
		}
	} else if olderHasRecur {
		for _, name := range recurNames {
			if len(olderProps[name]) > 0 {
				mergedProps[name] = clonePropsSlice(olderProps[name])
				filledFromOlder = true
			}
		}
	}

	// ORGANIZER and ATTENDEE.
	if newerProps.Get("ORGANIZER") != nil {
		if !sameICSProp(newerProps.Get("ORGANIZER"), olderProps.Get("ORGANIZER")) {
			changedFromOlder = true
		}
	} else if olderProps.Get("ORGANIZER") != nil {
		mergedProps["ORGANIZER"] = clonePropsSlice(olderProps["ORGANIZER"])
		filledFromOlder = true
	}
	if len(newerProps["ATTENDEE"]) > 0 {
		if !sameICSPropSlice(newerProps["ATTENDEE"], olderProps["ATTENDEE"]) {
			changedFromOlder = true
		}
	} else if len(olderProps["ATTENDEE"]) > 0 {
		mergedProps["ATTENDEE"] = clonePropsSlice(olderProps["ATTENDEE"])
		filledFromOlder = true
	}

	if storedIsNewer {
		detailChanged = filledFromOlder
	} else {
		detailChanged = changedFromOlder
	}
	if !detailChanged {
		return ICSComponent{}, false, nil
	}

	// Combine calendar-level time zone declaration and VTIMEZONE components.
	newerCalZone, _ := propText(newerCal.Props, "X-WR-TIMEZONE")
	olderCalZone, _ := propText(olderCal.Props, "X-WR-TIMEZONE")
	effCalZone := normalizeICSZone(cmp.Or(calendarZone, strings.TrimSpace(newerCalZone), strings.TrimSpace(olderCalZone), "UTC"))
	if usedOlderTiming && strings.TrimSpace(newerCalZone) == "" && strings.TrimSpace(olderCalZone) != "" {
		effCalZone = normalizeICSZone(cmp.Or(calendarZone, strings.TrimSpace(olderCalZone), "UTC"))
	}

	seenTZ := make(map[string]bool)
	var combinedZones []*ical.Component
	for _, z := range append(slices.Clone(newerZones), olderZones...) {
		tzid := z.Props.Get("TZID")
		if tzid == nil {
			continue
		}
		key := normalizeICSZone(tzid.Value)
		if key == "" || seenTZ[key] {
			continue
		}
		seenTZ[key] = true
		combinedZones = append(combinedZones, z)
	}

	mergedEvent := &ical.Component{Name: ical.CompEvent, Props: mergedProps}
	usedZones := icsEventZoneComponents(combinedZones, mergedEvent, effCalZone)

	mergedCal := ical.NewCalendar()
	mergedCal.Props = maps.Clone(newerCal.Props)
	if mergedCal.Props == nil {
		mergedCal.Props = make(ical.Props)
	}
	// If newer had no METHOD:CANCEL (e.g. MIME-only cancel), STATUS:CANCELLED on
	// the VEVENT already records cancellation cleanly without requiring METHOD.
	mergedRaw, err := encodeICSEvent(mergedCal, usedZones, mergedEvent, effCalZone)
	if err != nil {
		return ICSComponent{}, false, err
	}
	components, _, err := parseICS(mergedRaw, "", calendarZone, parseICSOptions{
		retainedCancellation: true,
		singleCalendar:       true,
	})
	if err != nil {
		return ICSComponent{}, false, err
	}
	if len(components) != 1 {
		return ICSComponent{}, false, errors.New("merged ICS requires one VEVENT")
	}
	return components[0], true, nil
}

func decodeSingleICSEvent(raw []byte) (*ical.Calendar, *ical.Component, []*ical.Component, error) {
	calendars, err := decodeICSCalendars(raw, true)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(calendars) != 1 {
		return nil, nil, nil, errors.New("stored ICS requires one VCALENDAR")
	}
	cal := calendars[0]
	events := cal.Events()
	if len(events) != 1 {
		return nil, nil, nil, errors.New("stored ICS requires one VEVENT")
	}
	var zones []*ical.Component
	for _, child := range cal.Children {
		if child.Name == ical.CompTimezone {
			zones = append(zones, child)
		}
	}
	return cal, events[0].Component, zones, nil
}

func nonEmptyPropText(props ical.Props, name string) string {
	text, err := propText(props, name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(text)
}

func hasAnyProp(props ical.Props, names []string) bool {
	for _, name := range names {
		if len(props[name]) > 0 {
			return true
		}
	}
	return false
}

func clonePropsSlice(values []ical.Prop) []ical.Prop {
	if len(values) == 0 {
		return nil
	}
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
	return cloned
}

func sameICSProp(a, b *ical.Prop) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Value != b.Value {
		return false
	}
	if normalizeICSZone(a.Params.Get("TZID")) != normalizeICSZone(b.Params.Get("TZID")) {
		return false
	}
	if len(a.Params) != len(b.Params) {
		return false
	}
	for k, av := range a.Params {
		if k == "TZID" {
			continue
		}
		if !slices.Equal(av, b.Params[k]) {
			return false
		}
	}
	return true
}

func sameICSPropSlice(a, b []ical.Prop) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !sameICSProp(&a[i], &b[i]) {
			return false
		}
	}
	return true
}
