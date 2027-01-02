package calevent

import (
	"encoding/binary"
	"fmt"
	"strconv"
	"strings"
	"time"

	ical "github.com/emersion/go-ical"
)

const (
	posixZonePrefix  = "POSIX:"
	maxZoneOffsetSec = 18 * 3600
)

// icsEventZones names the zones an event's properties reference.
func icsEventZones(event *ical.Component) map[string]bool {
	used := make(map[string]bool)
	for _, values := range event.Props {
		for _, prop := range values {
			used[normalizeICSZone(prop.Params.Get("TZID"))] = true
		}
	}
	return used
}

// LoadZone resolves a Go/IANA time zone name or a canonical "POSIX:<rule>"
// zone derived from an embedded VTIMEZONE component.
func LoadZone(name string) (*time.Location, error) {
	if name == "Local" {
		return nil, fmt.Errorf("load time zone %q: host-dependent", name)
	}
	if rule, ok := strings.CutPrefix(name, posixZonePrefix); ok {
		return loadPOSIXZone(name, rule)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, fmt.Errorf("load time zone %q: %w", name, err)
	}
	return loc, nil
}

// resolveZone tries Go's time zone database first and falls back to VTIMEZONE
// rules defined in the same calendar when the TZID is not a known zone.
func resolveZone(name string, vzones map[string]*time.Location) (*time.Location, error) {
	loc, err := LoadZone(name)
	if err == nil {
		return loc, nil
	}
	if vzones != nil {
		if custom := vzones[name]; custom != nil {
			return custom, nil
		}
	}
	return nil, err
}

func loadPOSIXZone(name, rule string) (*time.Location, error) {
	stdName, stdOffset, ok := validatePOSIXRule(rule)
	if !ok {
		return nil, fmt.Errorf("load time zone %q: invalid POSIX zone rule", name)
	}
	tzif := buildTZif2(stdName, stdOffset, rule)
	loc, err := time.LoadLocationFromTZData(name, tzif)
	if err != nil {
		return nil, fmt.Errorf("load time zone %q: %w", name, err)
	}
	return loc, nil
}

// buildTZif2 encodes a minimal RFC 8536 version 2 TZif payload with no fixed
// transitions and a POSIX TZ footer so Go's time package evaluates the rule for
// every instant.
func buildTZif2(stdName string, stdOffset int, posixRule string) []byte {
	abbrev := append([]byte(stdName), 0)
	header := func() []byte {
		var h [44]byte
		copy(h[0:4], "TZif")
		h[4] = '2'
		binary.BigEndian.PutUint32(h[36:40], 1)                   // typecnt = 1
		binary.BigEndian.PutUint32(h[40:44], uint32(len(abbrev))) //nolint:gosec // stdName is bounded to <= 16 bytes by parsePOSIXName.
		return h[:]
	}
	var ttinfo [6]byte
	binary.BigEndian.PutUint32(ttinfo[0:4], uint32(int32(stdOffset))) //nolint:gosec // stdOffset is bounded to +/-18h by parsePOSIXOffset.
	out := make([]byte, 0, 2*(44+6+len(abbrev))+len(posixRule)+2)
	out = append(out, header()...)
	out = append(out, ttinfo[:]...)
	out = append(out, abbrev...)
	out = append(out, header()...)
	out = append(out, ttinfo[:]...)
	out = append(out, abbrev...)
	out = append(out, '\n')
	out = append(out, posixRule...)
	out = append(out, '\n')
	return out
}

func validatePOSIXRule(s string) (stdName string, stdOffset int, ok bool) {
	if s == "" || strings.ContainsAny(s, "\r\n\x00") {
		return "", 0, false
	}
	stdName, rest, ok := parsePOSIXName(s)
	if !ok {
		return "", 0, false
	}
	posixStd, rest, ok := parsePOSIXOffset(rest)
	if !ok {
		return "", 0, false
	}
	// POSIX TZ offsets have inverted sign relative to UTC east-positive offsets.
	stdOffset = -posixStd
	if rest == "" {
		return stdName, stdOffset, true
	}
	_, rest, ok = parsePOSIXName(rest)
	if !ok {
		return "", 0, false
	}
	if rest != "" && rest[0] != ',' {
		if _, rest, ok = parsePOSIXOffset(rest); !ok {
			return "", 0, false
		}
	}
	if !strings.HasPrefix(rest, ",") {
		return "", 0, false
	}
	rest = rest[1:]
	rest, ok = parsePOSIXTransition(rest)
	if !ok || !strings.HasPrefix(rest, ",") {
		return "", 0, false
	}
	rest = rest[1:]
	rest, ok = parsePOSIXTransition(rest)
	if !ok || rest != "" {
		return "", 0, false
	}
	return stdName, stdOffset, true
}

func parsePOSIXName(s string) (name, rest string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if s[0] == '<' {
		end := strings.IndexByte(s, '>')
		if end < 2 || end > 17 {
			return "", "", false
		}
		name = s[1:end]
		for i := range len(name) {
			if !isPOSIXNameChar(name[i]) {
				return "", "", false
			}
		}
		return name, s[end+1:], true
	}
	i := 0
	for i < len(s) && ((s[i] >= 'A' && s[i] <= 'Z') || (s[i] >= 'a' && s[i] <= 'z')) {
		i++
	}
	if i < 3 || i > 6 {
		return "", "", false
	}
	return s[:i], s[i:], true
}

func isPOSIXNameChar(c byte) bool {
	return (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '-'
}

func parsePOSIXOffset(s string) (secs int, rest string, ok bool) {
	if s == "" {
		return 0, "", false
	}
	sign := 1
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		sign = -1
		s = s[1:]
	}
	h, s, ok := parsePOSIXUint(s, 2)
	if !ok || h > 18 {
		return 0, "", false
	}
	m, sec := 0, 0
	if strings.HasPrefix(s, ":") {
		m, s, ok = parsePOSIXUint(s[1:], 2)
		if !ok || m > 59 {
			return 0, "", false
		}
		if strings.HasPrefix(s, ":") {
			sec, s, ok = parsePOSIXUint(s[1:], 2)
			if !ok || sec > 59 {
				return 0, "", false
			}
		}
	}
	total := h*3600 + m*60 + sec
	if total > maxZoneOffsetSec {
		return 0, "", false
	}
	return sign * total, s, true
}

func parsePOSIXTransition(s string) (rest string, ok bool) {
	switch {
	case strings.HasPrefix(s, "M"):
		var m, w, d int
		m, s, ok = parsePOSIXUint(s[1:], 2)
		if !ok || m < 1 || m > 12 || !strings.HasPrefix(s, ".") {
			return "", false
		}
		w, s, ok = parsePOSIXUint(s[1:], 1)
		if !ok || w < 1 || w > 5 || !strings.HasPrefix(s, ".") {
			return "", false
		}
		d, s, ok = parsePOSIXUint(s[1:], 1)
		if !ok || d > 6 {
			return "", false
		}
	case strings.HasPrefix(s, "J"):
		var j int
		j, s, ok = parsePOSIXUint(s[1:], 3)
		if !ok || j < 1 || j > 365 {
			return "", false
		}
	default:
		return "", false
	}
	if strings.HasPrefix(s, "/") {
		s = s[1:]
		if strings.HasPrefix(s, "+") || strings.HasPrefix(s, "-") {
			s = s[1:]
		}
		h, rem, ok := parsePOSIXUint(s, 3)
		if !ok || h > 167 {
			return "", false
		}
		s = rem
		if strings.HasPrefix(s, ":") {
			m, rem, ok := parsePOSIXUint(s[1:], 2)
			if !ok || m > 59 {
				return "", false
			}
			s = rem
			if strings.HasPrefix(s, ":") {
				sec, rem, ok := parsePOSIXUint(s[1:], 2)
				if !ok || sec > 59 {
					return "", false
				}
				s = rem
			}
		}
	}
	return s, true
}

func parsePOSIXUint(s string, maxDigits int) (val int, rest string, ok bool) {
	i := 0
	for i < len(s) && i < maxDigits && s[i] >= '0' && s[i] <= '9' {
		val = val*10 + int(s[i]-'0')
		i++
	}
	if i == 0 {
		return 0, "", false
	}
	return val, s[i:], true
}

type vtzObservance struct {
	offsetFrom, offsetTo int
	hasDTStart           bool
	year                 int
	month                time.Month
	day                  int
	hour, min, sec       int
	rrules               []string
	hasRDate             bool
}

// parseVTimezones extracts usable time zone rules from VTIMEZONE components in
// a calendar so unknown TZIDs such as Outlook's "Customized Time Zone" can be
// resolved using the rules carried by the file.
func parseVTimezones(zones []*ical.Component) map[string]*time.Location {
	if len(zones) == 0 {
		return nil
	}
	out := make(map[string]*time.Location, len(zones))
	for _, comp := range zones {
		rawTZID, err := propText(comp.Props, "TZID")
		if err != nil {
			continue
		}
		rawTZID = strings.TrimSpace(rawTZID)
		if rawTZID == "" {
			continue
		}
		rule, ok := vtimezoneToPOSIX(comp)
		if !ok {
			continue
		}
		loc, err := loadPOSIXZone(posixZonePrefix+rule, rule)
		if err != nil {
			continue
		}
		out[rawTZID] = loc
		if norm := normalizeICSZone(rawTZID); norm != "" && norm != rawTZID {
			out[norm] = loc
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func vtimezoneToPOSIX(comp *ical.Component) (string, bool) {
	var standards, daylights []vtzObservance
	for _, child := range comp.Children {
		if child.Name != "STANDARD" && child.Name != "DAYLIGHT" {
			continue
		}
		obs, ok := parseVTZObservance(child)
		if !ok {
			return "", false
		}
		if child.Name == "STANDARD" {
			standards = append(standards, obs)
		} else {
			daylights = append(daylights, obs)
		}
	}
	total := len(standards) + len(daylights)
	if total == 0 {
		return "", false
	}
	all := make([]vtzObservance, 0, total)
	all = append(all, standards...)
	all = append(all, daylights...)
	for _, obs := range all {
		if obs.hasRDate {
			return "", false
		}
	}
	// Fixed-offset VTIMEZONE: every observance shares one target offset, as in
	// Outlook's "Customized Time Zone" without DST or single-STANDARD zones.
	stdOffset := all[0].offsetTo
	allSameTo := true
	allFromMatchesTo := true
	for _, obs := range all {
		if obs.offsetTo != stdOffset {
			allSameTo = false
		}
		if obs.offsetFrom != stdOffset {
			allFromMatchesTo = false
		}
	}
	if allSameTo && (allFromMatchesTo || (len(daylights) == 0 && len(standards) == 1 && len(standards[0].rrules) == 0 && standards[0].hasDTStart && standards[0].year <= 1970)) {
		return formatPOSIXAbbrev(stdOffset) + formatPOSIXOffset(stdOffset), true
	}
	// Yearly DST: one STANDARD and one DAYLIGHT rule with matching pair offsets.
	if len(standards) != 1 || len(daylights) != 1 {
		return "", false
	}
	std, dst := standards[0], daylights[0]
	if std.offsetTo == dst.offsetTo || std.offsetTo != dst.offsetFrom || dst.offsetTo != std.offsetFrom {
		return "", false
	}
	dstRule, ok := vtzRuleToPOSIX(dst)
	if !ok {
		return "", false
	}
	stdRule, ok := vtzRuleToPOSIX(std)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("%s%s%s%s,%s,%s",
		formatPOSIXAbbrev(std.offsetTo), formatPOSIXOffset(std.offsetTo),
		formatPOSIXAbbrev(dst.offsetTo), formatPOSIXOffset(dst.offsetTo),
		dstRule, stdRule), true
}

func parseVTZObservance(comp *ical.Component) (vtzObservance, bool) {
	from, ok := parseUTCOffset(comp.Props.Get("TZOFFSETFROM"))
	if !ok {
		return vtzObservance{}, false
	}
	to, ok := parseUTCOffset(comp.Props.Get("TZOFFSETTO"))
	if !ok {
		return vtzObservance{}, false
	}
	obs := vtzObservance{
		offsetFrom: from,
		offsetTo:   to,
		hasRDate:   len(comp.Props.Values("RDATE")) > 0,
	}
	if dt := comp.Props.Get("DTSTART"); dt != nil {
		t, err := time.Parse("20060102T150405", strings.TrimSpace(dt.Value))
		if err != nil {
			return vtzObservance{}, false
		}
		obs.hasDTStart = true
		obs.year = t.Year()
		obs.month = t.Month()
		obs.day = t.Day()
		obs.hour, obs.min, obs.sec = t.Clock()
	}
	for _, r := range comp.Props.Values("RRULE") {
		obs.rrules = append(obs.rrules, strings.TrimSpace(r.Value))
	}
	return obs, true
}

func parseUTCOffset(prop *ical.Prop) (int, bool) {
	if prop == nil {
		return 0, false
	}
	s := strings.TrimSpace(prop.Value)
	if len(s) != 5 && len(s) != 7 {
		return 0, false
	}
	sign := 1
	switch s[0] {
	case '+':
	case '-':
		sign = -1
	default:
		return 0, false
	}
	hh, err := strconv.Atoi(s[1:3])
	if err != nil || hh < 0 || hh > 18 {
		return 0, false
	}
	mm, err := strconv.Atoi(s[3:5])
	if err != nil || mm < 0 || mm > 59 {
		return 0, false
	}
	ss := 0
	if len(s) == 7 {
		ss, err = strconv.Atoi(s[5:7])
		if err != nil || ss < 0 || ss > 59 {
			return 0, false
		}
	}
	total := hh*3600 + mm*60 + ss
	if total > maxZoneOffsetSec {
		return 0, false
	}
	return sign * total, true
}

func vtzRuleToPOSIX(obs vtzObservance) (string, bool) {
	if !obs.hasDTStart || len(obs.rrules) != 1 {
		return "", false
	}
	parts := make(map[string]string)
	for token := range strings.SplitSeq(obs.rrules[0], ";") {
		if token == "" {
			continue
		}
		k, v, ok := strings.Cut(token, "=")
		if !ok {
			return "", false
		}
		k = strings.ToUpper(strings.TrimSpace(k))
		v = strings.ToUpper(strings.TrimSpace(v))
		if _, dup := parts[k]; dup {
			return "", false
		}
		parts[k] = v
	}
	if parts["FREQ"] != "YEARLY" {
		return "", false
	}
	for k := range parts {
		switch k {
		case "FREQ", "INTERVAL", "WKST", "BYMONTH", "BYDAY", "BYMONTHDAY":
		default:
			return "", false
		}
	}
	if interval, ok := parts["INTERVAL"]; ok && interval != "1" {
		return "", false
	}
	month := int(obs.month)
	if bm, ok := parts["BYMONTH"]; ok {
		m, err := strconv.Atoi(bm)
		if err != nil || m < 1 || m > 12 {
			return "", false
		}
		month = m
	}
	var base string
	if byDay, ok := parts["BYDAY"]; ok {
		if _, hasMonthDay := parts["BYMONTHDAY"]; hasMonthDay {
			return "", false
		}
		if len(byDay) < 3 {
			return "", false
		}
		wd, ok := posixWeekday(byDay[len(byDay)-2:])
		if !ok {
			return "", false
		}
		ord, err := strconv.Atoi(byDay[:len(byDay)-2])
		if err != nil {
			return "", false
		}
		var week int
		switch {
		case ord >= 1 && ord <= 4:
			week = ord
		case ord == 5 || ord == -1:
			// Both RFC 5545 "-1" and Outlook's "5" mean the last weekday of the month.
			week = 5
		default:
			return "", false
		}
		base = fmt.Sprintf("M%d.%d.%d", month, week, wd)
	} else {
		day := obs.day
		if bmd, ok := parts["BYMONTHDAY"]; ok {
			d, err := strconv.Atoi(bmd)
			if err != nil || d < 1 || d > 31 {
				return "", false
			}
			day = d
		}
		// Fixed non-leap Julian day (1..365) cannot represent Feb 29.
		t := time.Date(2001, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		if int(t.Month()) != month || t.Day() != day {
			return "", false
		}
		base = fmt.Sprintf("J%d", t.YearDay())
	}
	switch {
	case obs.sec != 0:
		return fmt.Sprintf("%s/%d:%02d:%02d", base, obs.hour, obs.min, obs.sec), true
	case obs.min != 0:
		return fmt.Sprintf("%s/%d:%02d", base, obs.hour, obs.min), true
	default:
		return fmt.Sprintf("%s/%d", base, obs.hour), true
	}
}

func posixWeekday(code string) (int, bool) {
	switch code {
	case "SU":
		return 0, true
	case "MO":
		return 1, true
	case "TU":
		return 2, true
	case "WE":
		return 3, true
	case "TH":
		return 4, true
	case "FR":
		return 5, true
	case "SA":
		return 6, true
	default:
		return 0, false
	}
}

func formatPOSIXAbbrev(utcOffsetSec int) string {
	if utcOffsetSec == 0 {
		return "UTC"
	}
	sign := "+"
	abs := utcOffsetSec
	if abs < 0 {
		sign = "-"
		abs = -abs
	}
	h := abs / 3600
	m := (abs % 3600) / 60
	s := abs % 60
	switch {
	case s != 0:
		return fmt.Sprintf("<%s%02d%02d%02d>", sign, h, m, s)
	case m != 0:
		return fmt.Sprintf("<%s%02d%02d>", sign, h, m)
	default:
		return fmt.Sprintf("<%s%02d>", sign, h)
	}
}

func formatPOSIXOffset(utcOffsetSec int) string {
	// POSIX TZ offsets are inverted relative to UTC east-positive offsets.
	posix := -utcOffsetSec
	sign := ""
	if posix < 0 {
		sign = "-"
		posix = -posix
	}
	h := posix / 3600
	m := (posix % 3600) / 60
	s := posix % 60
	switch {
	case s != 0:
		return fmt.Sprintf("%s%d:%02d:%02d", sign, h, m, s)
	case m != 0:
		return fmt.Sprintf("%s%d:%02d", sign, h, m)
	default:
		return fmt.Sprintf("%s%d", sign, h)
	}
}
