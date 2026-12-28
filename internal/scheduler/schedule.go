package scheduler

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Schedule is a parsed routine schedule: either a 5-field cron expression
// (e.g. "0 9 * * 1-5") or a fixed interval (e.g. "30m", "hourly", "daily").
type Schedule struct {
	raw      string
	interval time.Duration
	cron     *CronSchedule
}

// ParseSchedule parses a cron expression (5 whitespace-separated fields) or
// an interval accepted by ParseInterval.
func ParseSchedule(expr string) (Schedule, error) {
	raw := strings.TrimSpace(expr)
	if raw == "" {
		return Schedule{}, errors.New("schedule is required")
	}
	fields := strings.Fields(raw)
	if len(fields) != 1 {
		cron, err := ParseCron(raw)
		if err != nil {
			return Schedule{}, err
		}
		return Schedule{raw: raw, cron: cron}, nil
	}
	interval, err := ParseInterval(raw)
	if err != nil {
		return Schedule{}, fmt.Errorf("expected cron expression (e.g. \"0 9 * * 1-5\") or interval (e.g. \"30m\", \"hourly\", \"daily\"): %w", err)
	}
	return Schedule{raw: raw, interval: interval}, nil
}

// IsCron reports whether the schedule is a cron expression.
func (s Schedule) IsCron() bool {
	return s.cron != nil
}

// Interval returns the fixed interval, or zero for cron schedules.
func (s Schedule) Interval() time.Duration {
	return s.interval
}

// Cron returns the parsed cron expression, or nil for interval schedules.
func (s Schedule) Cron() *CronSchedule {
	return s.cron
}

// Raw returns the original schedule expression.
func (s Schedule) Raw() string {
	return s.raw
}

// Next returns the next firing time after the given time.
func (s Schedule) Next(after time.Time) time.Time {
	if s.cron != nil {
		return s.cron.Next(after)
	}
	if s.interval <= 0 {
		return time.Time{}
	}
	return after.Add(s.interval)
}
