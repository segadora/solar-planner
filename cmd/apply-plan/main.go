// Command apply-plan reconciles the inverter's work-mode slot with the current
// plan, manual override or AI plan; it only writes when the inverter differs
// from the desired mode.
//
// It runs every minute, so a half hour's mode takes effect at its boundary and
// external changes are repaired: with -loop, which keeps the process running
// and runs the job at the start of every minute (cheaper than starting a
// process a minute). Without -loop it runs once.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("apply-plan")) }
