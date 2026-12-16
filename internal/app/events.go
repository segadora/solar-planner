package app

import (
	"log"
	"time"

	"solar-planner/internal/activity"
	"solar-planner/internal/integrations"
)

// LogEvent records one planner action. Failures to write the log never fail
// the action itself.
func (a *App) LogEvent(kind, source, action, detail string, err error) {
	if a == nil || a.Events == nil {
		return
	}
	e := activity.Event{At: time.Now(), Kind: kind, Source: source, Action: action, Detail: detail, Result: "ok"}
	if err != nil {
		e.Result, e.Error = "error", compactError(err.Error())
	}
	if logErr := a.Events.Add(e); logErr != nil {
		log.Printf("activity: %v", logErr)
	}
}

// LogSkipped records an action that was intentionally not taken.
func (a *App) LogSkipped(kind, source, action, detail string) {
	if a == nil || a.Events == nil {
		return
	}
	e := activity.Event{At: time.Now(), Kind: kind, Source: source, Action: action, Detail: detail, Result: "skipped"}
	if logErr := a.Events.Add(e); logErr != nil {
		log.Printf("activity: %v", logErr)
	}
}

// LastEvent is used by the sidebar.
func (a *App) LastEvent() *activity.Event {
	if a == nil || a.Events == nil {
		return nil
	}
	es, err := a.Events.Latest(1)
	if err != nil || len(es) == 0 {
		return nil
	}
	return &es[0]
}

// failStreak dedupes the log of an action that is retried until it works:
// the first failure is logged, then a reminder at most every remindEvery,
// then one row on recovery. The caller holds the lock that guards it.
type failStreak struct {
	n       int // failed attempts so far
	since   time.Time
	lastLog time.Time
}

type streakEvent int

const (
	streakNone streakEvent = iota
	streakFirst
	streakRemind
	streakRecovered
)

const guardRemindEvery = 10 * time.Minute

// failed records a failed attempt; it returns what to log, the attempt count
// and when the streak began.
func (s *failStreak) failed(now time.Time) (streakEvent, int, time.Time) {
	return s.failedEvery(now, guardRemindEvery)
}

func (s *failStreak) failedEvery(now time.Time, every time.Duration) (streakEvent, int, time.Time) {
	s.n++
	if s.n == 1 {
		s.since, s.lastLog = now, now
		return streakFirst, 1, now
	}
	if now.Sub(s.lastLog) >= every {
		s.lastLog = now
		return streakRemind, s.n, s.since
	}
	return streakNone, s.n, s.since
}

// succeeded ends the streak and returns how many attempts had failed.
func (s *failStreak) succeeded() int {
	n := s.n
	s.reset()
	return n
}

func (s *failStreak) reset() { *s = failStreak{} }

// maxErrorLen caps a compacted error.
const maxErrorLen = integrations.MaxErrorLen

// compactError makes an error fit one Activity row (see integrations.Compact).
func compactError(s string) string { return integrations.Compact(s) }
