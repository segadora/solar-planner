// Command plan-check compares the measured battery level with the level the
// plan expected now, and rebuilds the plan when they differ by more than the
// configured limit (Settings → Charge planner). It runs every 15 minutes
// (-scheduled or -loop); the plan itself is built once a day, at 14:00.
//
// A rebuild is a full plan run, so an applied AI plan is replanned by the model
// and a normal plan by the optimiser. Nothing else plans, so a plan normally
// lasts until the next scheduled run.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("plan-check")) }
