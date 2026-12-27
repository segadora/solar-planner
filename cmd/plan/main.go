// Command plan prints the suggested work modes for the next two to three days, from
// the cached prices, PV forecast and load history. It reads the current
// battery level from the inverter (or -soc).
//
// Without -soc this is the scheduled job: it plans from the current battery
// level, stores the plan and records the run on the health page. Automatic
// control applies the stored plan from a separate job that runs every minute.
// -dry-run prints the stored plan and what control would write; -soc runs
// what-ifs that store and record nothing. A cron scheduler runs it daily at 14:00
// with -scheduled, which skips the run while the job is stopped on the status
// page. The Compose stack (docker-compose.yml) runs it with -loop, which
// keeps the process running and runs the scheduled run at every time of the
// job's cron spec until SIGTERM (implies -scheduled; no -sync and no
// printing on the loop: the aggregator keeps the load history fresh).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"solar-planner/internal/app"
	"solar-planner/internal/planner"
)

func main() {
	soc := flag.Float64("soc", -1, "battery level in % (default: read from the inverter)")
	sync := flag.Bool("sync", true, "update the load history from the local recorder first")
	asJSON := flag.Bool("json", false, "print the plan as JSON")
	dry := flag.Bool("dry-run", false, "don't write to the inverter or record the run; print what automatic control would write")
	scheduled := flag.Bool("scheduled", false, "a scheduled run: skip it if the job is stopped on the status page")
	loop := flag.Bool("loop", false, "keep running: run the plan job at every time of its schedule until SIGTERM (implies -scheduled)")
	flag.Parse()
	log.SetFlags(log.Ltime)
	if *scheduled && (*soc >= 0 || *dry) {
		fmt.Fprintln(os.Stderr, "-scheduled doesn't go with -soc or -dry-run")
		os.Exit(2)
	}
	if *loop && (*soc >= 0 || *dry) {
		fmt.Fprintln(os.Stderr, "-loop doesn't go with -soc or -dry-run")
		os.Exit(2)
	}

	a := app.MustOpen()
	defer func() {
		if err := a.Close(); err != nil {
			log.Print(err)
		}
	}()
	if *loop {
		j, ok := app.JobByName("plan")
		if !ok {
			log.Print("plan: no job named plan")
			os.Exit(2)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
		defer stop()
		// Loop runs the job at its cron spec, skips the times the job is
		// stopped on the status page, and records every run for the health
		// card — the same machinery the -loop services of the other jobs
		// use through app.Main.
		a.Loop(ctx, j, time.Now, app.WaitUntil)
		return
	}
	if *scheduled && !a.JobEnabled("plan") {
		return
	}
	if *sync && a.Planner != nil {
		if err := a.Planner.SyncLoad(); err != nil {
			log.Printf("load history: %v (using the stored history)", err)
		}
	}

	start := time.Now()
	var (
		p   *planner.Plan
		msg string
		err error
	)
	switch {
	case *soc < 0 && !*dry:
		// The scheduled job: plan, store, record for the health page.
		p, msg, err = a.PlanJob()
		a.Record("plan", "cron", start, msg, err)
	case *soc < 0:
		// Dry run: the stored plan and what automatic control would write now.
		p, err = a.CurrentPlan()
		if err == nil {
			if m, cerr := a.Control(p, true); cerr != nil {
				log.Printf("automatic control: %v", cerr)
			} else {
				log.Print(m)
			}
		}
	default:
		p, err = a.MakePlan(*soc)
	}
	if err != nil {
		log.Print(err)
	}
	if p == nil {
		_ = a.Close()
		os.Exit(1)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(p); err != nil {
			log.Fatal(err)
		}
		return
	}

	loc := a.Location
	fmt.Printf("Plan %s – %s (%.0f h), battery %.0f %%\n\n",
		p.Start.In(loc).Format("Mon 15:04"), p.End.In(loc).Format("Mon 15:04"), p.Hours, p.SOC)
	for _, w := range p.Warnings {
		fmt.Println("! " + w)
	}
	if len(p.Warnings) > 0 {
		fmt.Println()
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, "From\tTo\tMode\tBattery\tGrid net")
	for _, b := range p.Blocks {
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%.0f → %.0f %%\t%.1f kWh\n",
			b.Start.In(loc).Format("Mon 15:04"), b.End.In(loc).Format("15:04"), b.Label, b.SOC0, b.SOC1, b.GridKWh)
	}
	if err := tw.Flush(); err != nil {
		log.Print(err)
	}
	fmt.Println()
	if p.ChargeRate > 0 {
		fmt.Printf("Battery first: charge rate %.0f %%, stop charge %.0f %%\n", p.ChargeRate, p.StopCharge)
	} else {
		fmt.Println("Battery first charging from the grid isn't needed.")
	}
	fmt.Printf("Grid cost %.2f kr (all Load first: %.2f kr) · import %.1f kWh · export %.1f kWh\n",
		p.Cost, p.Baseline, p.ImportKWh, p.ExportKWh)
	fmt.Printf("Saving %.2f kr against Load first all the time\n", p.Saving)
	if msg != "" {
		fmt.Println(msg)
	}
	if err != nil {
		if cerr := a.Close(); cerr != nil {
			log.Print(cerr)
		}
		os.Exit(1)
	}
}
