// Command fetch-solcast updates the Solcast PV forecast in the database
// cache. The API key and rooftop site are read from Connections.
//
// Without -force it skips if the last call is newer than SOLCAST_REFRESH
// (3h) minus a 5 min grace. The daily call limit (SOLCAST_DAILY_LIMIT, 8)
// is always respected, and after an HTTP 429 no call is made with that key
// until the next UTC midnight.
//
// Run on its schedule with -scheduled (or -loop), which skips the run while the job is
// stopped on the status page (or by hand). -force skips the freshness check.
// Every run is recorded in job_runs and shown on the health card.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("fetch-solcast")) }
