// Command fetch-prices updates the spot prices (DK1/DK2) and the grid operator/Energinet
// tariffs from Energi Data Service into the database cache.
//
// Without -force it only calls the API when needed: tariffs daily, spot
// prices when tomorrow's are due (after 13:00) but missing.
//
// Run on its schedule with -scheduled (or -loop), which skips the run while the job is
// stopped on the status page (or by hand). -force skips the freshness check.
// Every run is recorded in job_runs and shown on the health card.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("fetch-prices")) }
