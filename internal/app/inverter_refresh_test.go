package app

import (
	"testing"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/dbtest"
)

// A long-running process (apply-plan -loop, the other web pod) picks up a
// connection saved by another process: the inverter connection is rebuilt
// from the saved credentials when they differ.
func TestInverterFollowsTheSavedConnection(t *testing.T) {
	db := dbtest.New(t)
	creds, err := appconfig.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.Save(appconfig.Credentials{GrowattHost: "gw1:502", GrowattUnit: 1}); err != nil {
		t.Fatal(err)
	}
	a := &App{DB: db, Creds: creds, inverterWired: true}
	a.ConfigureGrowatt(appconfig.Credentials{GrowattHost: "gw1:502", GrowattUnit: 1})
	before := a.growatt

	// Another process saves another serial server.
	if err := creds.Save(appconfig.Credentials{GrowattHost: "gw2:502", GrowattUnit: 1}); err != nil {
		t.Fatal(err)
	}
	a.Inverter() // within inverterRefresh of the build: not read yet
	if a.growatt != before {
		t.Fatal("rebuilt before the refresh interval")
	}
	a.growattChecked = time.Time{} // the interval has passed
	a.Inverter()
	if a.growatt == before || a.growatt == nil {
		t.Fatal("the saved connection wasn't picked up")
	}

	// Unchanged: the device (and its connection) is kept.
	kept := a.growatt
	a.growattChecked = time.Time{}
	a.Inverter()
	if a.growatt != kept {
		t.Error("rebuilt without a change")
	}

	// Cleared elsewhere: no inverter here either.
	if err := creds.Save(appconfig.Credentials{}); err != nil {
		t.Fatal(err)
	}
	a.growattChecked = time.Time{}
	if _, ok := a.Inverter().(noInverter); !ok {
		t.Errorf("Inverter() = %T after the address was cleared", a.Inverter())
	}
}
