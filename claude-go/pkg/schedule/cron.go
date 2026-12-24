package schedule

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// cronSet is a fixed-size boolean set for one cron field.
type cronSet []bool

// CronExpr is a parsed standard 5-field cron expression (min hour dom mon dow).
type CronExpr struct {
	raw          string
	minute       cronSet // 0-59
	hour         cronSet // 0-23
	dom          cronSet // 0-31 (1-31 used)
	month        cronSet // 0-12 (1-12 used)
	dow          cronSet // 0-6 (Sunday=0; 7 normalized to 0)
	domStar      bool    // DOM raw field is exactly "*"
	dowStar      bool    // DOW raw field is exactly "*"
	minutesOfDay []int   // sorted h*60+m combinations
	keyFormat    string  // time format for per-slot run keys
}

var monthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var dowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

func parseCronInt(s string, names map[string]int) (int, error) {
	if names != nil {
		if v, ok := names[strings.ToLower(s)]; ok {
			return v, nil
		}
	}
	if s == "" {
		return 0, fmt.Errorf("empty number")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, fmt.Errorf("invalid number %q", s)
		}
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid number %q", s)
	}
	return v, nil
}

func parseCronField(raw string, minV, maxV, setLen int, names map[string]int, isDOW bool) (cronSet, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false, fmt.Errorf("empty field")
	}
	if strings.ContainsAny(raw, "?LW#?") {
		return nil, false, fmt.Errorf("unsupported character in field %q (only *, numbers, , - / are supported)", raw)
	}
	set := make(cronSet, setLen)
	star := raw == "*"
	parts := strings.Split(raw, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false, fmt.Errorf("empty list item in %q", raw)
		}
		step := 1
		base := part
		hasStep := false
		if idx := strings.Index(part, "/"); idx >= 0 {
			if strings.Count(part, "/") != 1 {
				return nil, false, fmt.Errorf("too many '/' in %q", part)
			}
			base = part[:idx]
			stepStr := part[idx+1:]
			st, err := parseCronInt(stepStr, nil)
			if err != nil || st <= 0 {
				return nil, false, fmt.Errorf("invalid step %q in %q (must be positive integer)", stepStr, part)
			}
			step = st
			hasStep = true
		}

		var lo, hi int
		switch {
		case base == "*":
			lo, hi = minV, maxV
		case strings.Contains(base, "-"):
			rng := strings.Split(base, "-")
			if len(rng) != 2 {
				return nil, false, fmt.Errorf("invalid range %q", base)
			}
			var err error
			lo, err = parseCronInt(rng[0], names)
			if err != nil {
				return nil, false, fmt.Errorf("invalid range start in %q: %v", base, err)
			}
			hi, err = parseCronInt(rng[1], names)
			if err != nil {
				return nil, false, fmt.Errorf("invalid range end in %q: %v", base, err)
			}
		default:
			v, err := parseCronInt(base, names)
			if err != nil {
				return nil, false, fmt.Errorf("invalid value in %q: %v", part, err)
			}
			lo = v
			if hasStep {
				hi = maxV // e.g. 5/15 means start at 5 then every 15 up to max
			} else {
				hi = v
			}
		}
		if lo < minV || lo > maxV || hi < minV || hi > maxV {
			return nil, false, fmt.Errorf("value out of range [%d,%d] in %q", minV, maxV, part)
		}
		if lo > hi {
			return nil, false, fmt.Errorf("reversed range %q (start > end)", base)
		}
		for v := lo; v <= hi; v += step {
			idx := v
			if isDOW && idx == 7 {
				idx = 0
			}
			set[idx] = true
		}
	}
	return set, star, nil
}

// ParseCron parses a standard 5-field cron expression.
// Supported syntax per field: "*", "*/n", "a", "a,b-c", "a-b/n" and combinations.
// Month (1-12) and weekday (0-7, both 0 and 7 = Sunday) also accept 3-letter names.
func ParseCron(expr string) (*CronExpr, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have exactly 5 fields (minute hour day-of-month month day-of-week), got %d in %q", len(fields), expr)
	}
	c := &CronExpr{raw: strings.TrimSpace(expr)}
	var err error
	if c.minute, _, err = parseCronField(fields[0], 0, 59, 60, nil, false); err != nil {
		return nil, fmt.Errorf("invalid minute field %q: %v", fields[0], err)
	}
	if c.hour, _, err = parseCronField(fields[1], 0, 23, 24, nil, false); err != nil {
		return nil, fmt.Errorf("invalid hour field %q: %v", fields[1], err)
	}
	if c.dom, c.domStar, err = parseCronField(fields[2], 1, 31, 32, nil, false); err != nil {
		return nil, fmt.Errorf("invalid day-of-month field %q: %v", fields[2], err)
	}
	if c.month, _, err = parseCronField(fields[3], 1, 12, 13, monthNames, false); err != nil {
		return nil, fmt.Errorf("invalid month field %q: %v", fields[3], err)
	}
	if c.dow, c.dowStar, err = parseCronField(fields[4], 0, 7, 7, dowNames, true); err != nil {
		return nil, fmt.Errorf("invalid day-of-week field %q: %v", fields[4], err)
	}

	for h := 0; h < 24; h++ {
		if !c.hour[h] {
			continue
		}
		for m := 0; m < 60; m++ {
			if c.minute[m] {
				c.minutesOfDay = append(c.minutesOfDay, h*60+m)
			}
		}
	}
	if len(c.minutesOfDay) == 0 {
		return nil, fmt.Errorf("cron %q selects no minute/hour combinations", expr)
	}

	// runKey format: daily-style schedules use calendar date; sub-daily use finer buckets.
	switch {
	case fields[0] != "*" && !strings.ContainsAny(fields[0], "/,-"):
		if fields[1] != "*" && !strings.ContainsAny(fields[1], "/,-") {
			c.keyFormat = "2006-01-02"
		} else {
			c.keyFormat = "2006-01-02T15"
		}
	default:
		c.keyFormat = "2006-01-02T15:04"
	}
	return c, nil
}

func (c *CronExpr) dayMatches(t time.Time) bool {
	m := int(t.Month())
	if m >= len(c.month) || !c.month[m] {
		return false
	}
	domOK := t.Day() < len(c.dom) && c.dom[t.Day()]
	dowOK := c.dow[int(t.Weekday())]
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dowOK
	case c.dowStar:
		return domOK
	default:
		// Standard cron OR semantics when both DOM and DOW are restricted.
		return domOK || dowOK
	}
}

// Next returns the next trigger time strictly after `after` in location `loc`,
// returned as an UTC time.Time. Nonexistent local wall times during DST spring
// forward are skipped; 5-year horizon bounds pathological dates (e.g. Feb 30).
func (c *CronExpr) Next(after time.Time, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	local := after.In(loc)
	y, m, d := local.Date()
	const maxDays = 5*366 + 2
	for offset := 0; offset < maxDays; offset++ {
		// Anchor at noon so midnight DST transitions cannot shift the civil date.
		dayAnchor := time.Date(y, m, d+offset, 12, 0, 0, 0, loc)
		if !c.month[int(dayAnchor.Month())] {
			continue
		}
		if !c.dayMatches(dayAnchor) {
			continue
		}
		cy, cm, cd := dayAnchor.Date()
		startMod := 0
		if offset == 0 {
			startMod = local.Hour()*60 + local.Minute() + 1
		}
		idx := sort.SearchInts(c.minutesOfDay, startMod)
		for ; idx < len(c.minutesOfDay); idx++ {
			mod := c.minutesOfDay[idx]
			h, min := mod/60, mod%60
			cand := time.Date(cy, cm, cd, h, min, 0, 0, loc)
			// Verify the local wall clock actually landed on the requested minute
			// (skips spring-forward gaps like 02:30 on 2026-03-08 in New York).
			ly, lm, ld := cand.Date()
			if ly != cy || lm != cm || ld != cd || cand.Hour() != h || cand.Minute() != min {
				continue
			}
			if cand.After(after) {
				return cand.UTC(), nil
			}
		}
	}
	return time.Time{}, fmt.Errorf("cron %q has no trigger within 5 years", c.raw)
}

func (c *CronExpr) runKeyFor(t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return t.In(loc).Format(c.keyFormat)
}
