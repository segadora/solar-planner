package mqtt

import "testing"

func TestBrokerURL(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.10":              "tcp://192.168.1.10:1883",
		"broker.lan:1884":           "tcp://broker.lan:1884",
		"mqtt://broker.lan":         "tcp://broker.lan:1883",
		"mqtts://broker.lan":        "ssl://broker.lan:8883",
		"tls://broker.lan:9000":     "ssl://broker.lan:9000",
		"ws://broker.lan:9001/mqtt": "ws://broker.lan:9001/mqtt",
		"[fd00::1]":                 "tcp://[fd00::1]:1883",
	} {
		got, err := BrokerURL(in)
		if err != nil || got != want {
			t.Errorf("BrokerURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "http://x", "://"} {
		if _, err := BrokerURL(bad); err == nil {
			t.Errorf("BrokerURL(%q) accepted", bad)
		}
	}
}

func TestValidPrefix(t *testing.T) {
	for p, ok := range map[string]bool{
		"solar_planner": true, "home/solar-1": true,
		"": false, "a//b": false, "a/+": false, "#": false, "/a": false, "a b": false,
	} {
		if ValidPrefix(p) != ok {
			t.Errorf("ValidPrefix(%q) = %v", p, !ok)
		}
	}
}

func TestCommandTopic(t *testing.T) {
	for topic, want := range map[string]string{
		"sp/planner/auto_control/set":            "planner/auto_control",
		"sp/inverter_1/work_mode_slot_1_end/set": "inverter_1/work_mode_slot_1_end",
		"sp/planner/auto_control/state":          "",
		"sp/planner/set":                         "",
		"other/planner/auto_control/set":         "",
		"sp/a/b/c/set":                           "",
	} {
		got, ok := CommandTopic("sp", topic)
		if got != want || ok != (want != "") {
			t.Errorf("CommandTopic(%q) = %q, %v; want %q", topic, got, ok, want)
		}
	}
	if got, ok := CommandTopic("home/solar", "home/solar/planner/x/set"); !ok || got != "planner/x" {
		t.Errorf("multi-level prefix: %q %v", got, ok)
	}
}
