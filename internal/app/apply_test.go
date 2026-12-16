package app

import (
	"strings"
	"testing"
)

// TestApplyPlanJobSkipsWhenControlOff checks the cheap early exit: with
// automatic control off and no override, the minute job must not touch the
// inverter (or even read the battery level).
func TestApplyPlanJobSkipsWhenControlOff(t *testing.T) {
	a := lockTestApp(t)

	msg, err := a.ApplyPlanJob()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "off") {
		t.Fatalf("msg = %q, want a 'control is off' note", msg)
	}
}
