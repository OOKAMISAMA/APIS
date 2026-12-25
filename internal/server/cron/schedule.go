package cron

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Embed IANA timezone database for CGO_ENABLED=0 static binaries.
)

// Schedule parsing and validation constants.
const (
	DefaultTimezone        = "Asia/Shanghai"
	MinScheduleInterval    = 15 * time.Minute
	MinIntervalSampleCount = 60
	maxSearchYears         = 8
)

// Exported sentinel errors for deterministic errors.Is checks across API and scheduler layers.
var (
	ErrInvalidCronExpr  = errors.New("cron: invalid 5-field cron expression")
	ErrInvalidTimezone  = errors.New("cron: invalid IANA timezone")
	ErrIntervalTooShort = errors.New("cron: minimum trigger interval is 15 minutes")
	ErrNoNextRun        = errors.New("cron: no matching trigger time within search horizon")
)

// Schedule represents a validated standard 5-field Cron schedule bound to an
// IANA timezone location.
type Schedule struct {
	expr        string
	timezone    string
	loc         *time.Location
	minutes     [60]bool
	hours       [24]bool
	doms        [32]bool // 1..31
	months      [13]bool // 1..12
	dows        [7]bool  // 0..6 (0 = Sunday)
	domWildcard bool
	dowWildcard bool
}

// Expr returns the normalized 5-field cron expression.
func (s *Schedule) Expr() string {
	if s == nil {
		return ""
	}
	return s.expr
}

// Timezone returns the canonical IANA timezone name.
func (s *Schedule) Timezone() string {
	if s == nil {
		return ""
	}
	return s.timezone
}

// Location returns the loaded *time.Location.
func (s *Schedule) Location() *time.Location {
	if s == nil {
		return time.UTC
	}
	return s.loc
}

// LoadTimezone validates and loads an IANA timezone name. An empty timezone
// defaults to DefaultTimezone ("Asia/Shanghai"). Non-IANA pseudo-zones such as
// "Local" are rejected to keep schedules deterministic across hosts.
func LoadTimezone(tz string) (*time.Location, string, error) {
	clean := strings.TrimSpace(tz)
	if clean == "" {
		clean = DefaultTimezone
	}
	if strings.EqualFold(clean, "local") || strings.ContainsAny(clean, " \t\r\n") {
		return nil, "", fmt.Errorf("timezone %q is not a valid IANA name: %w", tz, ErrInvalidTimezone)
	}
	loc, err := time.LoadLocation(clean)
	if err != nil {
		return nil, "", fmt.Errorf("load timezone %q: %v: %w", clean, err, ErrInvalidTimezone)
	}
	return loc, clean, nil
}

// ParseSchedule parses a standard 5-field cron expression (minute hour dom month dow),
// validates its IANA timezone, and enforces the hard >= 15-minute minimum trigger
// interval across the next 10 consecutive occurrences from time.Now().UTC().
func ParseSchedule(expr, tz string) (*Schedule, error) {
	return ParseScheduleAt(expr, tz, time.Now().UTC())
}

// ParseScheduleAt parses and validates a 5-field cron schedule using ref as the
// reference instant for the 10-trigger minimum interval verification.
func ParseScheduleAt(expr, tz string, ref time.Time) (*Schedule, error) {
	loc, normTZ, err := LoadTimezone(tz)
	if err != nil {
		return nil, err
	}
	sched, err := parseFields(expr, loc, normTZ)
	if err != nil {
		return nil, err
	}
	if ref.IsZero() {
		ref = time.Now().UTC()
	}
	if err := sched.ValidateMinInterval(ref); err != nil {
		return nil, err
	}
	return sched, nil
}

// NextRunTime validates expr and tz and computes the next trigger time strictly
// after `after` in UTC.
func NextRunTime(expr, tz string, after time.Time) (time.Time, error) {
	if after.IsZero() {
		after = time.Now().UTC()
	}
	sched, err := ParseScheduleAt(expr, tz, after)
	if err != nil {
		return time.Time{}, err
	}
	next := sched.Next(after)
	if next.IsZero() {
		return time.Time{}, fmt.Errorf("compute next run for %q: %w: %w", expr, ErrNoNextRun, ErrInvalidCronExpr)
	}
	return next.UTC(), nil
}

// ValidateMinInterval computes the next 60 consecutive trigger instants starting
// after ref AND explicitly probes any DST fall-back transition days within the
// next year in s.loc, rejecting the schedule with ErrIntervalTooShort if any
// adjacent pair is closer than MinScheduleInterval (15 minutes).
func (s *Schedule) ValidateMinInterval(ref time.Time) error {
	if s == nil {
		return ErrInvalidCronExpr
	}
	if ref.IsZero() {
		ref = time.Now().UTC()
	}
	cur := s.Next(ref)
	if cur.IsZero() {
		return fmt.Errorf("schedule %q has no trigger within %d years: %w: %w", s.expr, maxSearchYears, ErrNoNextRun, ErrInvalidCronExpr)
	}
	for i := 1; i < MinIntervalSampleCount; i++ {
		next := s.Next(cur)
		if next.IsZero() {
			break
		}
		gap := next.Sub(cur)
		if gap < MinScheduleInterval {
			return fmt.Errorf(
				"schedule %q fires at %s and %s (gap %s < %s): %w",
				s.expr,
				cur.Format(time.RFC3339),
				next.Format(time.RFC3339),
				gap,
				MinScheduleInterval,
				ErrIntervalTooShort,
			)
		}
		cur = next
	}

	// L-05: Explicitly probe any DST fall-back day in the next 366 days so a
	// clock rollback (e.g. 01:55 EDT -> 01:05 EST = 10m gap) cannot bypass the
	// 15-minute minimum interval guard.
	if s.loc != nil {
		refLocal := ref.In(s.loc)
		dayStart := time.Date(refLocal.Year(), refLocal.Month(), refLocal.Day(), 0, 0, 0, 0, s.loc)
		for d := 0; d < 366; d++ {
			t0 := dayStart.AddDate(0, 0, d)
			t1 := dayStart.AddDate(0, 0, d+1)
			_, off0 := t0.Zone()
			_, off1 := t1.Zone()
			if off1 >= off0 {
				continue
			}
			// Clock falls back during [t0, t1]; check all consecutive triggers in [t0-2h, t1+2h].
			winStart := t0.Add(-2 * time.Hour)
			winEnd := t1.Add(2 * time.Hour)
			prev := s.Next(winStart)
			for !prev.IsZero() && prev.Before(winEnd) {
				nxt := s.Next(prev)
				if nxt.IsZero() || !nxt.Before(winEnd.Add(2*time.Hour)) {
					break
				}
				if gap := nxt.Sub(prev); gap < MinScheduleInterval {
					return fmt.Errorf(
						"schedule %q fires at %s and %s across DST fall-back (gap %s < %s): %w",
						s.expr,
						prev.Format(time.RFC3339),
						nxt.Format(time.RFC3339),
						gap,
						MinScheduleInterval,
						ErrIntervalTooShort,
					)
				}
				prev = nxt
			}
		}
	}
	return nil
}

// Next computes the earliest trigger instant strictly after `after` matching all
// 5 cron fields in the schedule's IANA timezone. Returns zero time.Time if no
// matching instant exists within maxSearchYears (8 years).
func (s *Schedule) Next(after time.Time) time.Time {
	if s == nil || s.loc == nil {
		return time.Time{}
	}
	// Advance to the next whole-minute instant strictly after `after`.
	// Truncate+Add(time.Minute) operates on UTC instants, guaranteeing strict
	// monotonic progress even across DST fall-back / spring-forward transitions.
	t := after.UTC().Truncate(time.Minute).Add(time.Minute).In(s.loc)
	maxYear := t.Year() + maxSearchYears

	for t.Year() <= maxYear {
		if !s.months[int(t.Month())] {
			next := time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, s.loc)
			if !next.After(t) {
				next = t.Add(24 * time.Hour)
			}
			t = next
			continue
		}

		if !s.matchDay(t) {
			next := time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, s.loc)
			if !next.After(t) {
				next = t.Add(time.Hour)
			}
			t = next
			continue
		}

		if !s.hours[t.Hour()] {
			// Advance by elapsed duration to the start of the next hour so DST
			// fall-back (e.g. 01:00 EDT -> 01:00 EST) never loops backwards.
			step := time.Duration(60-t.Minute()) * time.Minute
			if step <= 0 {
				step = time.Hour
			}
			t = t.Add(step)
			continue
		}

		if !s.minutes[t.Minute()] {
			t = t.Add(time.Minute)
			continue
		}

		return t
	}
	return time.Time{}
}

// matchDay applies standard Vixie Cron DOM/DOW semantics:
//   - If either DOM or DOW starts with '*' (e.g. "*" or "*/n"), match DOM AND DOW.
//   - If neither starts with '*' (both explicitly restricted), match DOM OR DOW.
func (s *Schedule) matchDay(t time.Time) bool {
	domMatch := s.doms[t.Day()]
	dowMatch := s.dows[int(t.Weekday())]
	if s.domWildcard || s.dowWildcard {
		return domMatch && dowMatch
	}
	return domMatch || dowMatch
}

func parseFields(expr string, loc *time.Location, normTZ string) (*Schedule, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("expected 5 fields, got %d: %w", len(fields), ErrInvalidCronExpr)
	}

	s := &Schedule{
		expr:        strings.Join(fields, " "),
		timezone:    normTZ,
		loc:         loc,
		domWildcard: strings.HasPrefix(fields[2], "*"),
		dowWildcard: strings.HasPrefix(fields[4], "*"),
	}

	if err := parseField(fields[0], 0, 59, false, s.minutes[:]); err != nil {
		return nil, fmt.Errorf("minute field %q: %w", fields[0], err)
	}
	if err := parseField(fields[1], 0, 23, false, s.hours[:]); err != nil {
		return nil, fmt.Errorf("hour field %q: %w", fields[1], err)
	}
	if err := parseField(fields[2], 1, 31, false, s.doms[:]); err != nil {
		return nil, fmt.Errorf("day-of-month field %q: %w", fields[2], err)
	}
	if err := parseField(fields[3], 1, 12, false, s.months[:]); err != nil {
		return nil, fmt.Errorf("month field %q: %w", fields[3], err)
	}
	if err := parseField(fields[4], 0, 6, true, s.dows[:]); err != nil {
		return nil, fmt.Errorf("day-of-week field %q: %w", fields[4], err)
	}
	return s, nil
}

func parseField(raw string, minVal, maxVal int, allowSevenAsZero bool, dst []bool) error {
	if raw == "" {
		return ErrInvalidCronExpr
	}
	parts := strings.Split(raw, ",")
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("empty list element: %w", ErrInvalidCronExpr)
		}
		if err := parsePart(part, minVal, maxVal, allowSevenAsZero, dst); err != nil {
			return err
		}
	}
	return nil
}

func parsePart(part string, minVal, maxVal int, allowSevenAsZero bool, dst []bool) error {
	step := 1
	rangeExpr := part
	if strings.Contains(part, "/") {
		segments := strings.Split(part, "/")
		if len(segments) != 2 || segments[0] == "" || segments[1] == "" {
			return fmt.Errorf("invalid step expression %q: %w", part, ErrInvalidCronExpr)
		}
		parsedStep, err := parseStrictUint(segments[1])
		if err != nil || parsedStep <= 0 {
			return fmt.Errorf("invalid step %q: %w", segments[1], ErrInvalidCronExpr)
		}
		step = parsedStep
		rangeExpr = segments[0]
	}

	upperBound := maxVal
	if allowSevenAsZero {
		upperBound = 7
	}

	var start, end int
	switch {
	case rangeExpr == "*":
		start = minVal
		end = maxVal
	case strings.Contains(rangeExpr, "-"):
		bounds := strings.Split(rangeExpr, "-")
		if len(bounds) != 2 || bounds[0] == "" || bounds[1] == "" {
			return fmt.Errorf("invalid range %q: %w", rangeExpr, ErrInvalidCronExpr)
		}
		var err error
		start, err = parseStrictUint(bounds[0])
		if err != nil {
			return fmt.Errorf("invalid range start %q: %w", bounds[0], ErrInvalidCronExpr)
		}
		end, err = parseStrictUint(bounds[1])
		if err != nil {
			return fmt.Errorf("invalid range end %q: %w", bounds[1], ErrInvalidCronExpr)
		}
		if start < minVal || start > upperBound || end < minVal || end > upperBound || start > end {
			return fmt.Errorf("range %d-%d out of bounds [%d..%d]: %w", start, end, minVal, upperBound, ErrInvalidCronExpr)
		}
	default:
		if strings.Contains(part, "/") {
			// Disallow ambiguous bare "N/step" without "*" or "a-b".
			return fmt.Errorf("step expression %q must use '*' or 'a-b' base: %w", part, ErrInvalidCronExpr)
		}
		val, err := parseStrictUint(rangeExpr)
		if err != nil {
			return fmt.Errorf("invalid value %q: %w", rangeExpr, ErrInvalidCronExpr)
		}
		if val < minVal || val > upperBound {
			return fmt.Errorf("value %d out of bounds [%d..%d]: %w", val, minVal, upperBound, ErrInvalidCronExpr)
		}
		start = val
		end = val
	}

	for v := start; v <= end; v += step {
		idx := v
		if allowSevenAsZero && idx == 7 {
			idx = 0
		}
		dst[idx] = true
	}
	return nil
}

func parseStrictUint(s string) (int, error) {
	if s == "" {
		return 0, ErrInvalidCronExpr
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, ErrInvalidCronExpr
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, ErrInvalidCronExpr
	}
	return v, nil
}
