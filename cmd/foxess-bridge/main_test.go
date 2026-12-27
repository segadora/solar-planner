package main

import (
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	env := map[string]string{
		"SOLAR_PLANNER_URL": "http://web:8080", "FOXESS_CHARGER_IDS": " TESTCHARGER0001 , TESTCHARGER0002,",
		"FOXESS_OCPP_PASSWORD": "0123456789abcdef-test",
	}
	get := func(k string) string { return env[k] }
	c, err := loadConfig(get)
	if err != nil {
		t.Fatal(err)
	}
	if o := c.ocpp; len(o.IDs) != 2 || o.IDs[1] != "TESTCHARGER0002" || o.IDTag != "solar-planner" || o.MinA != 6 || o.MaxA != 16 ||
		o.Insecure || o.ReadOnly || c.listen != ":8887" {
		t.Fatalf("%+v", c)
	}
	for k, v := range map[string]string{
		"FOXESS_MAX_A": "0", "FOXESS_MIN_A": "5", "FOXESS_OCPP_PASSWORD": "short", "SOLAR_PLANNER_URL": "",
		"FOXESS_ALLOW_UNAUTHENTICATED": "yes please",
	} {
		old, had := env[k], env[k] != ""
		env[k] = v
		if _, err := loadConfig(get); err == nil {
			t.Errorf("%s=%q was accepted", k, v)
		} else if v != "" && k == "FOXESS_OCPP_PASSWORD" && strings.Contains(err.Error(), v+" ") {
			t.Errorf("the error tells the password: %v", err)
		}
		if delete(env, k); had {
			env[k] = old
		}
	}

	env["CONTROL_ENABLED"], env["FOXESS_MAX_A"], env["FOXESS_RFID_CARDS"] = "false", "13", "A1B2C3D4"
	if c, err = loadConfig(get); err != nil || !c.ocpp.ReadOnly || c.ocpp.MaxA != 13 || len(c.ocpp.Cards) != 1 {
		t.Fatalf("%+v %v", c, err)
	}
	env["CONTROL_ENABLED"] = "flase" // a typo must not turn control on
	if c, err = loadConfig(get); err != nil || !c.ocpp.ReadOnly {
		t.Fatalf("%+v %v", c, err)
	}
}

// Without the ids or the password it doesn't start, unless told to.
func TestLoadConfigFailsClosed(t *testing.T) {
	for _, env := range []map[string]string{
		{},
		{"FOXESS_CHARGER_IDS": "TESTCHARGER0001"},
		{"FOXESS_OCPP_PASSWORD": "0123456789abcdef-test"},
		{"FOXESS_ALLOW_UNAUTHENTICATED": "false"},
	} {
		env["SOLAR_PLANNER_URL"] = "http://web:8080"
		get := func(k string) string { return env[k] }
		if _, err := loadConfig(get); err == nil || !strings.Contains(err.Error(), "FOXESS_ALLOW_UNAUTHENTICATED") {
			t.Errorf("%v: %v", env, err)
		}
		env["FOXESS_ALLOW_UNAUTHENTICATED"] = "true"
		if _, err := loadConfig(get); err != nil {
			t.Errorf("%v: %v", env, err)
		}
	}
}
