// Command aggregator copies measured PV production and consumption from the
// local recorder into the database, as 30 min means. PV is compared with the Solcast
// forecast; consumption feeds the planner's load profile.
//
// Run on its schedule with -scheduled (or -loop), which skips the run while the job is
// stopped on the status page (or by hand). -force skips the freshness check;
// -since YYYY-MM-DD (local) or an RFC3339 instant rebuilds the four 30-minute
// tables from that day after a one-time history import.
// Every run is recorded in job_runs and shown on the health card.
package main

import (
	"os"

	"solar-planner/internal/app"
)

func main() { os.Exit(app.Main("aggregator")) }
