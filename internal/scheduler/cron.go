package scheduler

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// CronSchedule is a parsed 5-field cron expression:
//
//	minute hour day-of-month month day-of-week
//
// Supported syntax: "*", single values, ranges (a-b), steps (*/n, a-b/n),
// and comma-separated lists. Day-of-week accepts 0-7 (0 and 7 are Sunday)
// and English names (sun..sat); month accepts jan..dec.
type CronSchedule struct {
	minutes uint64
	hours   uint64
	doms    uint64
	months  uint64
	dows    uint64
	domWild bool
	dowWild bool
	raw     string
}

var cronDayAliases = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

var cronMonthAliases = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

// ParseCron parses a 5-field cron expression.
func ParseCron(expr string) (*CronSchedule, error) {
	fields := strings.Fields(strings.TrimSpace(expr))
	if len(fields) != 5 {
		return nil, fmt.Errorf("expected 5 cron fields (minute hour day month weekday), got %d", len(fields))
	}

	minutes, err := parseCronField(fields[0], 0, 59, nil)
	if err != nil {
		return nil, fmt.Errorf("minute: %w", err)
	}
	hours, err := parseCronField(fields[1], 0, 23, nil)
	if err != nil {
		return nil, fmt.Errorf("hour: %w", err)
	}
	doms, err := parseCronField(fields[2], 1, 31, nil)
	if err != nil {
		return nil, fmt.Errorf("day of month: %w", err)
	}
	months, err := parseCronField(fields[3], 1, 12, cronMonthAliases)
	if err != nil {
		return nil, fmt.Errorf("month: %w", err)
	}
	dows, err := parseCronField(fields[4], 0, 7, cronDayAliases)
	if err != nil {
		return nil, fmt.Errorf("day of week: %w", err)
	}
	return &CronSchedule{
		minutes: minutes,
		hours:   hours,
		doms:    doms,
		months:  months,
		dows:    dows,
		domWild: fields[2] == "*",
		dowWild: fields[4] == "*",
		raw:     strings.Join(fields, " "),
	}, nil
}

func parseCronField(field string, min, max int, aliases map[string]int) (uint64, error) {
	if strings.TrimSpace(field) == "" {
		return 0, errors.New("empty field")
	}
	var bits uint64
	for _, part := range strings.Split(field, ",") {
		part = strings.TrimSpace(strings.ToLower(part))
		if part == "" {
			return 0, fmt.Errorf("invalid value %q", field)
		}
		step := 1
		if idx := strings.Index(part, "/"); idx >= 0 {
			stepRaw := part[idx+1:]
			s, err := strconv.Atoi(stepRaw)
			if err != nil || s <= 0 {
				return 0, fmt.Errorf("invalid step in %q", part)
			}
			step = s
			part = part[:idx]
		}
		rangeStart, rangeEnd := min, max
		switch {
		case part == "*":
			// Keep the full range.
		case strings.Contains(part, "-"):
			bounds := strings.SplitN(part, "-", 2)
			start, err := parseCronValue(bounds[0], aliases)
			if err != nil {
				return 0, err
			}
			end, err := parseCronValue(bounds[1], aliases)
			if err != nil {
				return 0, err
			}
			rangeStart, rangeEnd = start, end
		default:
			v, err := parseCronValue(part, aliases)
			if err != nil {
				return 0, err
			}
			rangeStart, rangeEnd = v, v
		}
		if rangeStart < min || rangeEnd > max || rangeStart > rangeEnd {
			return 0, fmt.Errorf("value out of range in %q (allowed %d-%d)", part, min, max)
		}
		for v := rangeStart; v <= rangeEnd; v += step {
			bits |= 1 << uint(v)
		}
	}
	if max == 7 && bits&(1<<7) != 0 {
		bits &^= 1 << 7
		bits |= 1 << 0
	}
	return bits, nil
}

func parseCronValue(raw string, aliases map[string]int) (int, error) {
	if aliases != nil {
		if v, ok := aliases[raw]; ok {
			return v, nil
		}
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid value %q", raw)
	}
	return v, nil
}

// Next returns the next time strictly after the given time that matches the
// schedule. It returns the zero time if no match exists within 5 years.
func (c *CronSchedule) Next(after time.Time) time.Time {
	loc := after.Location()
	t := time.Date(after.Year(), after.Month(), after.Day(), after.Hour(), after.Minute(), 0, 0, loc).Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for t.Before(limit) {
		if !c.matchDate(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if c.hours&(1<<uint(t.Hour())) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if c.minutes&(1<<uint(t.Minute())) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t
	}
	return time.Time{}
}

func (c *CronSchedule) matchDate(t time.Time) bool {
	if c.months&(1<<uint(t.Month())) == 0 {
		return false
	}
	domMatch := c.doms&(1<<uint(t.Day())) != 0
	dowMatch := c.dows&(1<<uint(t.Weekday())) != 0
	switch {
	case !c.domWild && !c.dowWild:
		return domMatch || dowMatch
	case !c.domWild:
		return domMatch
	case !c.dowWild:
		return dowMatch
	default:
		return true
	}
}

// String returns the original expression.
func (c *CronSchedule) String() string {
	return c.raw
}
