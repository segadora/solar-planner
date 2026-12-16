package main

import (
	"strings"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	env := map[string]string{
		"SOLAR_PLANNER_URL": "http://web:8080", "ZAPTEC_USERNAME": "me@example.com", "ZAPTEC_PASSWORD": "pw",
		"ZAPTEC_INSTALLATION_ID": "6A6E5BF1-E1D5-4A4C-8098-286151049300",
	}
	get := func(k string) string { return env[k] }
	c, err := loadConfig(get)
	if err != nil || c.installation != "6a6e5bf1-e1d5-4a4c-8098-286151049300" {
		t.Fatalf("%+v %v", c, err)
	}
	env["ZAPTEC_INSTALLATION_ID"] = "nope"
	if _, err := loadConfig(get); err == nil {
		t.Fatal("a bad installation id was accepted")
	}
	delete(env, "ZAPTEC_PASSWORD")
	delete(env, "SOLAR_PLANNER_URL")
	if _, err := loadConfig(get); err == nil || !strings.Contains(err.Error(), "SOLAR_PLANNER_URL, ZAPTEC_PASSWORD") {
		t.Fatalf("missing values: %v", err)
	}
}
