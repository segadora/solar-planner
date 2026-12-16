// Command fetch-carnot updates Carnot's spot price forecast (7 days,
// hourly) in the database cache. The API key and account e-mail are read
// from Connections (the app_settings table).
//
// Without -force it skips if the forecast is less than 3 h old or the last
// attempt failed less than 30 min ago.
//
// Run on its schedule with -scheduled (or -loop), which skips the run while the job is
// stopped on the status page (or by hand). -force skips the freshness check.
// Every run is recorded in job_runs and shown on the health card.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("fetch-carnot")) }
