package audit

import "time"

// RetentionCutoff subtracts calendar months, clamping to the last day of the
// target month. Go's AddDate normalises 31 August minus six months to 3 March
// because 31 February does not exist; that is not the same instant as the
// six-calendar-month boundary and made the Go cutoff disagree with the
// database's own clamp.
func RetentionCutoff(now time.Time, months int) time.Time {
	now = now.UTC()
	year, month, day := now.Date()
	targetMonth := time.Date(year, month-time.Month(months), 1, 0, 0, 0, 0, time.UTC)
	lastDay := targetMonth.AddDate(0, 1, -1).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(
		targetMonth.Year(),
		targetMonth.Month(),
		day,
		now.Hour(),
		now.Minute(),
		now.Second(),
		now.Nanosecond(),
		time.UTC,
	)
}
