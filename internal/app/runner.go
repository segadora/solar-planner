package app

import (
	"fmt"
	"sync"
)

// The scheduled runs are the job commands (cmd/, with -scheduled from a cron
// scheduler or -loop as their own process); the web server only runs jobs on
// demand: "Run now" on the status page, and the runs a settings change
// triggers. Those run here, in the background of the web process.

// runner tracks the background runs started by RunOnce.
type runner struct {
	mu      sync.Mutex
	running map[string]bool // key -> a run is executing
	pending map[string]bool // key -> run once more when it ends
}

// RunNow starts one run of the job in the background, recorded as a manual
// (server) run. It returns an error for an unknown job.
func (a *App) RunNow(name string) error {
	if _, ok := JobByName(name); !ok {
		return fmt.Errorf("unknown job %q", name)
	}
	go a.RunJob(name, "server", false)
	return nil
}

// RunOnce starts one background run of the job under key, unless a run under
// the same key is executing: then that run is followed by exactly one more,
// so calls that arrive while it runs (settings saved twice in a row) share
// the follow-up, and the last call's change is always picked up. It returns an
// error for an unknown job.
func (a *App) RunOnce(name, key string) error {
	if _, ok := JobByName(name); !ok {
		return fmt.Errorf("unknown job %q", name)
	}
	id := name + ":" + key
	a.runs.mu.Lock()
	defer a.runs.mu.Unlock()
	if a.runs.running == nil {
		a.runs.running, a.runs.pending = map[string]bool{}, map[string]bool{}
	}
	if a.runs.running[id] {
		a.runs.pending[id] = true
		return nil
	}
	a.runs.running[id] = true
	go func() {
		for {
			a.RunJob(name, "server", false)
			a.runs.mu.Lock()
			if !a.runs.pending[id] {
				delete(a.runs.running, id)
				a.runs.mu.Unlock()
				return
			}
			delete(a.runs.pending, id)
			a.runs.mu.Unlock()
		}
	}()
	return nil
}
