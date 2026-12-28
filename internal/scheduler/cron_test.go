package scheduler

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseCronFieldValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		expr    string
		wantErr string
	}{
		{name: "too few fields", expr: "0 9 * *", wantErr: "expected 5 cron fields"},
		{name: "too many fields", expr: "0 9 * * * *", wantErr: "expected 5 cron fields"},
		{name: "minute out of range", expr: "60 9 * * *", wantErr: "minute:"},
		{name: "hour out of range", expr: "0 24 * * *", wantErr: "hour:"},
		{name: "day out of range", expr: "0 9 32 * *", wantErr: "day of month:"},
		{name: "month out of range", expr: "0 9 * 13 *", wantErr: "month:"},
		{name: "weekday out of range", expr: "0 9 * * 8", wantErr: "day of week:"},
		{name: "bad step", expr: "*/0 * * * *", wantErr: "invalid step"},
		{name: "empty field", expr: "0 9 * * ", wantErr: "expected 5 cron fields"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := ParseCron(tc.expr)
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestCronNext(t *testing.T) {
	t.Parallel()

	loc := time.UTC

	t.Run("weekdays at 9", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("0 9 * * 1-5")
		require.NoError(t, err)

		// Friday 2026-12-25 10:00 → next Monday 2026-12-28 09:00.
		from := time.Date(2026, 12, 25, 10, 0, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 9, 0, 0, 0, loc), cron.Next(from))

		// Monday 08:59 → same day 09:00.
		from = time.Date(2026, 12, 28, 8, 59, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 9, 0, 0, 0, loc), cron.Next(from))

		// Monday 09:00 exactly → next day 09:00 (strictly after).
		from = time.Date(2026, 12, 28, 9, 0, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 29, 9, 0, 0, 0, loc), cron.Next(from))
	})

	t.Run("every 30 minutes", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("*/30 * * * *")
		require.NoError(t, err)
		from := time.Date(2026, 12, 28, 10, 10, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 10, 30, 0, 0, loc), cron.Next(from))
		from = time.Date(2026, 12, 28, 10, 30, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 11, 0, 0, 0, loc), cron.Next(from))
	})

	t.Run("daily at 2", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("0 2 * * *")
		require.NoError(t, err)
		from := time.Date(2026, 12, 28, 3, 0, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 29, 2, 0, 0, 0, loc), cron.Next(from))
	})

	t.Run("lists and ranges", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("15,45 8-10 * * *")
		require.NoError(t, err)
		from := time.Date(2026, 12, 28, 8, 20, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 8, 45, 0, 0, loc), cron.Next(from))
		from = time.Date(2026, 12, 28, 8, 45, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 9, 15, 0, 0, loc), cron.Next(from))
		from = time.Date(2026, 12, 28, 10, 45, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 29, 8, 15, 0, 0, loc), cron.Next(from))
	})

	t.Run("day of month or day of week", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("0 0 1 * 1")
		require.NoError(t, err)
		// 2026-12-28 is Monday → Monday wins even though day != 1.
		from := time.Date(2026, 12, 27, 12, 0, 0, 0, loc)
		require.Equal(t, time.Date(2026, 12, 28, 0, 0, 0, 0, loc), cron.Next(from))
	})

	t.Run("day of month only", func(t *testing.T) {
		t.Parallel()
		cron, err := ParseCron("0 0 1 * *")
		require.NoError(t, err)
		from := time.Date(2026, 12, 2, 0, 0, 0, 0, loc)
		require.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, loc), cron.Next(from))
	})

	t.Run("names and sunday 7", func(t *testing.T) {
		t.Parallel()
		from := time.Date(2026, 12, 28, 12, 0, 0, 0, loc) // Monday
		cron, err := ParseCron("30 14 * * sun")
		require.NoError(t, err)
		require.Equal(t, time.Date(2027, 1, 3, 14, 30, 0, 0, loc), cron.Next(from))

		cron7, err := ParseCron("30 14 * * 7")
		require.NoError(t, err)
		require.Equal(t, cron.Next(from), cron7.Next(from))

		monthCron, err := ParseCron("0 0 1 jan *")
		require.NoError(t, err)
		require.Equal(t, time.Date(2027, 1, 1, 0, 0, 0, 0, loc), monthCron.Next(from))
	})
}

func TestParseSchedule(t *testing.T) {
	t.Parallel()

	t.Run("interval", func(t *testing.T) {
		t.Parallel()
		s, err := ParseSchedule("30m")
		require.NoError(t, err)
		require.False(t, s.IsCron())
		require.Equal(t, 30*time.Minute, s.Interval())
		from := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		require.Equal(t, from.Add(30*time.Minute), s.Next(from))
	})

	t.Run("named interval", func(t *testing.T) {
		t.Parallel()
		s, err := ParseSchedule("hourly")
		require.NoError(t, err)
		require.Equal(t, time.Hour, s.Interval())
	})

	t.Run("cron", func(t *testing.T) {
		t.Parallel()
		s, err := ParseSchedule("0 9 * * 1-5")
		require.NoError(t, err)
		require.True(t, s.IsCron())
		from := time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)
		require.Equal(t, time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC), s.Next(from))
	})

	t.Run("invalid", func(t *testing.T) {
		t.Parallel()
		_, err := ParseSchedule("every century")
		require.Error(t, err)

		_, err = ParseSchedule("")
		require.Error(t, err)
	})
}
