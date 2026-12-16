package app

import (
	"testing"
	"time"

	"github.com/robfig/cron/v3"

	"solar-planner/internal/jobs"
)

func planJob(t *testing.T) Job {
	t.Helper()
	j, ok := JobByName("plan")
	if !ok {
		t.Fatal("no plan job")
	}
	return j
}

func copenhagen(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	return loc
}

func TestJobNextRun(t *testing.T) {
	loc := copenhagen(t)
	plan := planJob(t)
	at := func(d, h, m int) time.Time { return time.Date(2026, 11, d, h, m, 0, 0, loc) }
	cases := []struct {
		name string
		job  Job
		now  time.Time
		want time.Time
	}{
		{"night", plan, at(20, 2, 0), at(20, 14, 0)},
		{"morning", plan, at(20, 6, 0), at(20, 14, 0)},
		{"just before the run", plan, at(20, 13, 59), at(20, 14, 0)},
		{"at the run", plan, at(20, 14, 0), at(21, 14, 0)},
		{"evening", plan, at(20, 22, 0), at(21, 14, 0)},
		{"late evening", plan, at(20, 23, 45), at(21, 14, 0)},
		{"month end", plan, time.Date(2026, 11, 30, 22, 30, 0, 0, loc), time.Date(2026, 12, 1, 14, 0, 0, 0, loc)},
		{"DST spring day", plan, time.Date(2026, 3, 29, 0, 30, 0, 0, loc), time.Date(2026, 3, 29, 14, 0, 0, 0, loc)},
		{"DST autumn day", plan, time.Date(2026, 10, 25, 23, 0, 0, 0, loc), time.Date(2026, 10, 26, 14, 0, 0, 0, loc)},
		{"sub-second", plan, time.Date(2026, 11, 20, 14, 0, 0, 500_000_000, loc), at(21, 14, 0)},
		{"every minutes", Job{Cron: "* * * * *", Every: time.Minute}, at(20, 13, 0), at(20, 13, 1)},
		{"step minutes", Job{Cron: "*/15 * * * *", Every: 15 * time.Minute}, at(20, 13, 0), at(20, 13, 15)},
		{"no spec", Job{Every: 15 * time.Minute}, at(20, 13, 0), at(20, 13, 15)},
	}
	for _, c := range cases {
		if got := c.job.NextRun(c.now); !got.Equal(c.want) {
			t.Errorf("%s: NextRun(%s) = %s, want %s", c.name, c.now, got, c.want)
		}
	}
}

func TestPlanNextRunProperty(t *testing.T) {
	loc := copenhagen(t)
	plan := planJob(t)
	for now := time.Date(2026, 1, 1, 0, 0, 0, 0, loc); now.Year() == 2026; now = now.Add(5 * time.Minute) {
		next := plan.NextRun(now)
		if !next.After(now) {
			t.Fatalf("NextRun(%s) = %s, not after now", now, next)
		}
		// 25 h: a once-a-day run is 24 h away, 25 h across the autumn DST change.
		if next.Sub(now) > 25*time.Hour {
			t.Fatalf("NextRun(%s) = %s, more than 25h away", now, next)
		}
	}
}

// Every job's cron spec must parse, and the specs must keep the cadences the
// health card's lateness window assumes: every-N-minutes jobs step through the
// whole hour at Every, the Solcast hours are Every apart across midnight, and
// the plan runs once a day at 14:00 (after tomorrow's prices are in).
func TestJobCronSpecs(t *testing.T) {
	loc := copenhagen(t)
	for _, j := range Jobs {
		if _, err := cron.ParseStandard(j.Cron); err != nil {
			t.Errorf("job %s: bad cron spec %q: %v", j.Name, j.Cron, err)
		}
	}
	stepMinutes := func(spec string) []int {
		s, err := cron.ParseStandard(spec)
		if err != nil {
			t.Fatalf("parse %q: %v", spec, err)
		}
		var mins []int
		for m := 0; m < 60; m++ {
			now := time.Date(2026, 11, 20, 12, m, 0, 0, loc)
			if s.Next(now).Sub(now) <= time.Minute {
				mins = append(mins, m)
			}
		}
		return mins
	}
	for _, name := range []string{"fetch-prices", "fetch-carnot", "aggregator", "plan-check"} {
		j, ok := JobByName(name)
		if !ok {
			t.Fatalf("no job %s", name)
		}
		mins := stepMinutes(j.Cron)
		if len(mins) == 0 || time.Duration(mins[1]-mins[0])*time.Minute != j.Every {
			t.Errorf("%s: cron %q minutes %v, Every %s", name, j.Cron, mins, j.Every)
		}
	}
	solcast, ok := JobByName("fetch-solcast")
	if !ok {
		t.Fatal("no fetch-solcast job")
	}
	sched, err := cron.ParseStandard(solcast.Cron)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 20, 1, 0, 0, 0, loc)
	var gaps []time.Duration
	var hours []int
	for i := 0; i < 8; i++ {
		next := sched.Next(now)
		hour := next.Hour()
		hours = append(hours, hour)
		if i > 0 {
			gaps = append(gaps, next.Sub(now))
		}
		now = next
	}
	if len(hours) != 8 || hours[0] != 4 { // 01:00 has passed; the day has 8 runs
		t.Errorf("fetch-solcast hours %v: want 8 runs per day", hours)
	}
	for _, g := range gaps {
		if g != 3*time.Hour {
			t.Errorf("fetch-solcast gaps %v: hours must be Every (3 h) apart", gaps)
		}
	}
	plan := planJob(t)
	ps, err := cron.ParseStandard(plan.Cron)
	if err != nil {
		t.Fatal(err)
	}
	if got := ps.Next(time.Date(2026, 11, 20, 15, 0, 0, 0, loc)); got != time.Date(2026, 11, 21, 14, 0, 0, 0, loc) {
		t.Errorf("plan cron %q next = %s, want 14:00 the next day", plan.Cron, got)
	}
}

func TestLateUsesLateAfter(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	ran := func(ago time.Duration) jobs.Health {
		return jobs.Health{HasRun: true, Last: jobs.Run{Started: now.Add(-ago)}}
	}
	plan := Job{Every: 24 * time.Hour, LateAfter: 26 * time.Hour}
	cases := []struct {
		name string
		j    Job
		h    jobs.Health
		want bool
	}{
		{"never ran", plan, jobs.Health{}, true},
		{"within LateAfter", plan, ran(25*time.Hour + 30*time.Minute), false},
		{"past LateAfter, under 3 x Every", plan, ran(27 * time.Hour), true},
		{"no LateAfter, under 3 x Every", Job{Every: time.Hour}, ran(2 * time.Hour), false},
		{"no LateAfter, past 3 x Every", Job{Every: time.Hour}, ran(4 * time.Hour), true},
	}
	for _, c := range cases {
		if got := late(c.j, c.h, now); got != c.want {
			t.Errorf("%s: late = %v, want %v", c.name, got, c.want)
		}
	}
	if got := planJob(t).LateAfter; got != 26*time.Hour {
		t.Errorf("plan LateAfter = %s, want 26h", got)
	}
}

// fetch-solcast runs at fixed hours, at most one Solcast call per run. The
// spec must give 8 runs per UTC day (CET and CEST), the default
// SOLCAST_DAILY_LIMIT; the spring DST day must keep the 8 (a slot there is 2 h
// after the previous one, and the fetches deduplicate by UTC day).
func TestSolcastRunsPerDay(t *testing.T) {
	loc := copenhagen(t)
	solcast, ok := JobByName("fetch-solcast")
	if !ok {
		t.Fatal("no fetch-solcast job")
	}
	sched, err := cron.ParseStandard(solcast.Cron)
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range []struct {
		name string
		m    time.Month
		d    int
	}{
		{"a normal day", time.November, 20},
		{"the spring DST day", time.March, 29},
	} {
		now := time.Date(2026, day.m, day.d, 0, 0, 0, 0, loc)
		runs := 0
		for now.Day() == day.d {
			now = sched.Next(now)
			if now.Day() == day.d {
				runs++
			}
		}
		if runs != 8 {
			t.Errorf("%s: %d runs, want 8", day.name, runs)
		}
	}
}
