package audit

import (
	"testing"
	"time"
)

func TestRetentionCutoffClampsAtMonthEnd(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "august 31 minus six months lands on february 28",
			now:  time.Date(2026, 8, 31, 12, 30, 0, 0, time.UTC),
			want: time.Date(2026, 2, 28, 12, 30, 0, 0, time.UTC),
		},
		{
			name: "leap year february 29",
			now:  time.Date(2024, 8, 31, 1, 2, 3, 0, time.UTC),
			want: time.Date(2024, 2, 29, 1, 2, 3, 0, time.UTC),
		},
		{
			name: "month with the same day is unchanged",
			now:  time.Date(2026, 5, 15, 8, 0, 0, 0, time.UTC),
			want: time.Date(2025, 11, 15, 8, 0, 0, 0, time.UTC),
		},
		{
			name: "year boundary",
			now:  time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC),
			want: time.Date(2025, 7, 31, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, item := range cases {
		if got := RetentionCutoff(item.now, 6); !got.Equal(item.want) {
			t.Errorf("%s: RetentionCutoff() = %s, want %s", item.name, got, item.want)
		}
	}
}
