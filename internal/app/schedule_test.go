package app

import (
	"bufio"
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"solar-planner/internal/dbtest"
	"solar-planner/internal/jobs"
)

// composeCommands reads the service -> command of every service in
// docker-compose.yml. The file is plain enough to read line by line: a
// service is a two-space indented key under services:, its command a
// "command:" line below it.
func composeCommands(t *testing.T) map[string]string {
	t.Helper()
	f, err := os.Open("../../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	commands := map[string]string{}
	inServices, service := false, ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "services:":
			inServices = true
		case inServices && line != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "#"):
			inServices = false
		case inServices && strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ") && strings.HasSuffix(line, ":"):
			service = strings.TrimSuffix(strings.TrimSpace(line), ":")
		case inServices && strings.HasPrefix(strings.TrimSpace(line), "command:"):
			commands[service] = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "command:"))
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return commands
}

// Every job in the job list runs as a service of the self-hosting stack
// (docker-compose.yml), its own command with -loop, which runs it on the
// job's cron spec; no service runs -loop for a job that isn't in the list.
// Deployments elsewhere run the same commands: -loop, or -scheduled on the
// job's cron spec.
func TestComposeRunsEveryJob(t *testing.T) {
	commands := composeCommands(t)
	if len(commands) == 0 {
		t.Fatal("no services with a command in docker-compose.yml")
	}
	for _, j := range Jobs {
		want := "[" + j.Name + ", -loop]"
		if got, ok := commands[j.Name]; !ok {
			t.Errorf("%s: no service in docker-compose.yml", j.Name)
		} else if got != want {
			t.Errorf("%s: compose command %s, want %s", j.Name, got, want)
		}
		delete(commands, j.Name)
	}
	for service, command := range commands {
		if strings.Contains(command, "-loop") {
			t.Errorf("service %s runs %s, which is not in the job list", service, command)
		}
	}
}

// withTestJob adds a job named "test-job" whose Run counts its calls.
func withTestJob(t *testing.T, run func(a *App, force bool) (string, error)) {
	t.Helper()
	saved := Jobs
	Jobs = append(append([]Job(nil), Jobs...), Job{Name: "test-job", Cron: "* * * * *", Every: time.Minute, Run: run})
	t.Cleanup(func() { Jobs = saved })
}

// Loop runs the job at every time of its spec, skips the times it is stopped,
// and returns when the wait is cancelled.
func TestLoopRunsEveryTimeAndSkipsStopped(t *testing.T) {
	a := jobStateApp(t)
	var runs int
	withTestJob(t, func(*App, bool) (string, error) { runs++; return "ok", nil })
	j, _ := JobByName("test-job")

	now := time.Date(2026, 12, 3, 10, 0, 30, 0, time.UTC)
	var waits []time.Time
	wait := func(_ context.Context, at time.Time) bool {
		waits = append(waits, at)
		switch len(waits) {
		case 2: // stopped before the second minute
			if err := a.Jobs.SetEnabled("test-job", false); err != nil {
				t.Fatal(err)
			}
		case 3:
			if err := a.Jobs.SetEnabled("test-job", true); err != nil {
				t.Fatal(err)
			}
		case 4:
			return false
		}
		now = at
		return true
	}
	a.Loop(context.Background(), j, func() time.Time { return now }, wait)
	if runs != 2 {
		t.Fatalf("%d runs, want 2 (minute 1 and 3; minute 2 stopped)", runs)
	}
	for i, at := range waits {
		if want := time.Date(2026, 12, 3, 10, 1+i, 0, 0, time.UTC); !at.Equal(want) {
			t.Errorf("wait %d until %v, want %v", i, at, want)
		}
	}
	rs, err := a.Jobs.Health(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if h := rs["test-job"]; !h.HasRun || h.Last.Source != "cron" {
		t.Errorf("runs not recorded as cron: %+v", h)
	}
}

// RunOnce under one key runs once, and calls during that run share exactly
// one follow-up run.
func TestRunOnceCoalesces(t *testing.T) {
	a := jobStateApp(t)
	release := make(chan struct{})
	started := make(chan struct{}, 10)
	var runs atomic.Int32
	withTestJob(t, func(*App, bool) (string, error) {
		runs.Add(1)
		started <- struct{}{}
		<-release
		return "ok", nil
	})
	if err := a.RunOnce("test-job", "k"); err != nil {
		t.Fatal(err)
	}
	<-started
	for range 3 {
		if err := a.RunOnce("test-job", "k"); err != nil {
			t.Fatal(err)
		}
	}
	release <- struct{}{} // first run ends; the follow-up starts
	<-started
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for {
		a.runs.mu.Lock()
		idle := !a.runs.running["test-job:k"]
		a.runs.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("RunOnce never finished")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := runs.Load(); n != 2 {
		t.Fatalf("%d runs, want 2 (the first and one shared follow-up)", n)
	}
	if err := a.RunOnce("no-such-job", "k"); err == nil {
		t.Fatal("RunOnce of an unknown job: no error")
	}
}

// lockControl waits for another process's control lock (apply-plan's) and
// gets it once that is released.
func TestLockControlWaitsForOtherProcess(t *testing.T) {
	d := dbtest.New(t)
	a := &App{DB: d}
	var err error
	if a.Jobs, err = jobs.NewStore(d); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	other, err := d.Conn(ctx) // the other process's session
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, controlLock); err != nil {
		t.Fatal(err)
	}
	got := make(chan func())
	go func() { got <- a.lockControl() }()
	select {
	case <-got:
		t.Fatal("lockControl returned while the other process holds the lock")
	case <-time.After(300 * time.Millisecond):
	}
	if _, err := other.ExecContext(ctx, `SELECT pg_advisory_unlock($1)`, controlLock); err != nil {
		t.Fatal(err)
	}
	select {
	case unlock := <-got:
		unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("lockControl didn't get the lock after it was released")
	}
}
