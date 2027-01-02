package app

import (
	"testing"
	"time"
)

// halfHourMargin is how long before a half hour ends a test that plans the
// current half hour waits for the next one: longer than such a test runs.
const halfHourMargin = 10 * time.Second

// clearOfHalfHour keeps a test that builds its plan from the wall clock (the
// current half hour's slot) and then runs control at the wall clock inside
// one half hour: near the end of one it waits for the next. Without it a test
// that starts at 13:59:59.9 plans 13:30–14:00 and controls at 14:00, outside
// its plan (CI failed that way).
func clearOfHalfHour(t *testing.T) {
	t.Helper()
	waitClearOfHalfHour(time.Now(), time.Sleep)
}

// waitClearOfHalfHour sleeps past the next half hour when now is within
// halfHourMargin of it.
func waitClearOfHalfHour(now time.Time, sleep func(time.Duration)) {
	left := now.Truncate(30 * time.Minute).Add(30 * time.Minute).Sub(now)
	if left < halfHourMargin {
		sleep(left + 100*time.Millisecond)
	}
}

func TestWaitClearOfHalfHour(t *testing.T) {
	for _, c := range []struct {
		at   string
		want time.Duration // the sleep, 0 for none
	}{
		{"13:59:59.900", 200 * time.Millisecond},
		{"14:29:55", 5*time.Second + 100*time.Millisecond},
		{"14:29:50", 0},
		{"14:00:00", 0},
		{"14:15:00", 0},
	} {
		now, err := time.Parse("2006-01-02 15:04:05", "2027-01-02 "+c.at)
		if err != nil {
			t.Fatal(err)
		}
		var slept time.Duration
		waitClearOfHalfHour(now, func(d time.Duration) { slept = d })
		if slept != c.want {
			t.Errorf("at %s slept %v, want %v", c.at, slept, c.want)
		}
	}
}
