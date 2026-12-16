package appconfig

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"solar-planner/internal/dbtest"
)

func TestFromServiceFormKeepsOtherServices(t *testing.T) {
	cur := Credentials{GrowattHost: "gw", SolcastAPIKey: "old", CarnotAPIKey: "carnot"}
	got, err := FromServiceForm("solcast", url.Values{
		"solcast_api_key":     {"new"},
		"solcast_resource_id": {"site"},
	}, cur)
	if err != nil {
		t.Fatal(err)
	}
	if got.GrowattHost != "gw" || got.CarnotAPIKey != "carnot" {
		t.Fatalf("other services changed: %+v", got)
	}
	if got.SolcastAPIKey != "new" || got.SolcastResourceID != "site" {
		t.Fatalf("solcast not updated: %+v", got)
	}
}

func TestFromServiceFormAIProvider(t *testing.T) {
	cur := Credentials{}
	if _, err := FromServiceForm("ai", url.Values{"ai_provider": {"nope"}}, cur); err == nil {
		t.Fatal("expected an invalid-provider error")
	}
	got, err := FromServiceForm("ai", url.Values{
		"ai_provider": {"deepseek"}, "ai_api_key": {"k"}, "ai_model": {"deepseek-chat"},
	}, cur)
	if err != nil {
		t.Fatal(err)
	}
	if got.AIProvider != "deepseek" || got.AIAPIKey != "k" {
		t.Fatalf("AI not updated: %+v", got)
	}
}

// Old saved config with the removed car action keys still unmarshals.
func TestOldConfigJSONUnmarshals(t *testing.T) {
	var c Credentials
	if err := json.Unmarshal([]byte(`{"car_action":"swap","car_swap_mode":"hold","car_charge_rate":20,"zaptec_user":"u"}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.ZaptecUser != "u" {
		t.Fatalf("%+v", c)
	}
}

func TestCleanHost(t *testing.T) {
	for in, want := range map[string]string{
		"192.168.1.5":                   "192.168.1.5",
		" 192.168.1.5 ":                 "192.168.1.5",
		"http://192.168.1.5/":           "192.168.1.5",
		"https://host.local:8443":       "host.local:8443",
		"HTTP://Host.Local/":            "Host.Local",
		"HtTpS://10.0.0.2:80/a/b?x=1#f": "10.0.0.2:80",
		"10.0.0.2:8080/configuration":   "10.0.0.2:8080",
		"10.0.0.2?x=1":                  "10.0.0.2",
		"[fe80::1]:80":                  "[fe80::1]:80",
		"http://[fe80::1]:80/path":      "[fe80::1]:80",
		"[fe80::1]":                     "[fe80::1]",
		"":                              "",
	} {
		if got := cleanHost(in); got != want {
			t.Errorf("cleanHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFromServiceFormEnergiDataService(t *testing.T) {
	cur := Credentials{GrowattHost: "gw", GridOperator: "Cerius", PriceArea: "DK2"}
	for _, tc := range []struct {
		name     string
		form     url.Values
		wantErr  bool
		wantOp   string
		wantArea string
	}{
		{"valid", url.Values{"grid_operator": {"radius"}, "price_area": {"dk1"}}, false, "Radius", "DK1"},
		{"empty operator is the default", url.Values{"grid_operator": {""}, "price_area": {"DK2"}}, false, "Cerius", "DK2"},
		{"unknown operator", url.Values{"grid_operator": {"Nope"}, "price_area": {"DK1"}}, true, "", ""},
		{"unknown area", url.Values{"grid_operator": {"Radius"}, "price_area": {"DK3"}}, true, "", ""},
		{"missing area", url.Values{"grid_operator": {"Radius"}}, true, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := FromServiceForm("energidataservice", tc.form, cur)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %+v, want an error", got)
				}
				if got.GridOperator != "Cerius" || got.PriceArea != "DK2" {
					t.Fatalf("rejected form changed the saved values: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.GridOperator != tc.wantOp || got.PriceArea != tc.wantArea || got.GrowattHost != "gw" {
				t.Fatalf("got %+v, want %s/%s and other keys kept", got, tc.wantOp, tc.wantArea)
			}
		})
	}
}

func TestFromServiceFormCarnotHours(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    int
		wantErr bool
	}{{"", 0, false}, {"12", 12, false}, {"168", 168, false}, {"0", 0, true}, {"169", 0, true}, {"x", 0, true}} {
		got, err := FromServiceForm("carnot", url.Values{
			"carnot_api_key": {"k"}, "carnot_user": {"u@example.com"}, "carnot_hours": {tc.in},
		}, Credentials{CarnotHours: 5})
		if (err != nil) != tc.wantErr {
			t.Errorf("carnot_hours %q: err = %v, want error %v", tc.in, err, tc.wantErr)
			continue
		}
		if err == nil && got.CarnotHours != tc.want {
			t.Errorf("carnot_hours %q: got %d, want %d", tc.in, got.CarnotHours, tc.want)
		}
	}
}

func TestFromServiceFormMQTT(t *testing.T) {
	cur := Credentials{SolcastAPIKey: "keep"}
	c, err := FromServiceForm("mqtt", url.Values{
		"mqtt_broker": {" 192.168.1.10 "}, "mqtt_user": {"ha"}, "mqtt_password": {"pw"},
		"mqtt_prefix": {"/home/solar/"}, "mqtt_discovery": {"on"}, "mqtt_inverter_writes": {"on"},
	}, cur)
	if err != nil {
		t.Fatal(err)
	}
	if c.MQTTBroker != "192.168.1.10" || c.MQTTPrefix != "home/solar" || !c.MQTTDiscovery || !c.MQTTInverterWrites ||
		c.MQTTUser != "ha" || c.MQTTPassword != "pw" || c.SolcastAPIKey != "keep" {
		t.Fatalf("%+v", c)
	}
	for _, f := range []url.Values{
		{"mqtt_broker": {"http://x"}},
		{"mqtt_broker": {"x"}, "mqtt_prefix": {"a/+"}},
		{"mqtt_broker": {"x"}, "mqtt_discovery_prefix": {"a b"}},
	} {
		if _, err := FromServiceForm("mqtt", f, cur); err == nil {
			t.Errorf("%v accepted", f)
		}
	}
	// An empty card turns MQTT off.
	if c, err := FromServiceForm("mqtt", url.Values{}, c); err != nil || c.MQTTBroker != "" || c.MQTTInverterWrites {
		t.Fatalf("clear: %+v %v", c, err)
	}
}

// The inverter card holds the Growatt serial server; it leaves every other
// card alone.
func TestFromServiceFormInverter(t *testing.T) {
	cur := Credentials{SolcastAPIKey: "keep", CarnotAPIKey: "carnot"}
	got, err := FromServiceForm("inverter", url.Values{"growatt_host": {" http://10.0.0.9:502/ "}, "growatt_unit": {"3"}}, cur)
	if err != nil {
		t.Fatal(err)
	}
	if got.GrowattHost != "10.0.0.9:502" || got.GrowattUnit != 3 || !got.GrowattConfigured() ||
		got.CarnotAPIKey != "carnot" || got.SolcastAPIKey != "keep" {
		t.Fatalf("%+v", got)
	}
	// The unit id defaults to 1 and must be a Modbus unit id.
	if got, err := FromServiceForm("inverter", url.Values{"growatt_host": {"gw"}}, cur); err != nil || got.GrowattUnit != 1 {
		t.Fatalf("default unit: %+v %v", got, err)
	}
	for _, u := range []string{"0", "248", "x"} {
		if _, err := FromServiceForm("inverter", url.Values{"growatt_host": {"gw"}, "growatt_unit": {u}}, cur); err == nil {
			t.Errorf("growatt_unit %q accepted", u)
		}
	}
	// An empty card turns the inverter connection off.
	if got, err := FromServiceForm("inverter", url.Values{}, got); err != nil || got.GrowattConfigured() {
		t.Fatalf("clear: %+v %v", got, err)
	}
}

// A row written by an older version loses the fields of removed features
// (some of them secrets) the first time it is loaded; everything else is kept.
func TestLoadRemovesTheObsoleteFields(t *testing.T) {
	db := dbtest.New(t)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings) VALUES (1, $1)`,
		`{"inverter_source":"growatt","growatt_host":"gw:502","growatt_unit":1,"solcast_api_key":"keep",`+
			`"sa_mode":"local","sa_api_key":"cloud-key","sa_site_name":"site","sa_local_host":"unit.local","sa_local_password":"web-secret",`+
			`"sa_ssh_host":"unit.local","sa_ssh_port":2222,"sa_ssh_user":"user","sa_ssh_password":"root-secret","sa_ssh_host_key":"ssh-ed25519 AAAA",`+
			`"growatt_token":"api-token","growatt_region":"eu","growatt_serial":"SN1","growatt_username":"user","growatt_password":"growatt-secret"}`); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(Credentials{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GrowattHost != "gw:502" || got.SolcastAPIKey != "keep" {
		t.Fatalf("loaded %+v", got)
	}
	var raw string
	if err := db.QueryRow(`SELECT settings FROM app_settings WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		t.Fatal(err)
	}
	for _, k := range obsoleteKeys {
		if _, ok := row[k]; ok {
			t.Errorf("stored row still has %s: %s", k, raw)
		}
	}
	for _, secret := range []string{"cloud-key", "web-secret", "root-secret", "api-token", "growatt-secret"} {
		if strings.Contains(raw, secret) {
			t.Errorf("%s is still stored: %s", secret, raw)
		}
	}
	if row["solcast_api_key"] != "keep" {
		t.Errorf("another service's key was lost: %s", raw)
	}
}

// A row without obsolete fields is left exactly as it is, so the cleanup does
// not rewrite the database on every start.
func TestLoadLeavesACleanRowAlone(t *testing.T) {
	db := dbtest.New(t)
	st, _ := NewStore(db)
	clean := `{"growatt_host":"gw","solcast_api_key":"keep"}`
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings) VALUES (1, $1)`, clean); err != nil {
		t.Fatal(err)
	}
	got, err := st.Load(Credentials{})
	if err != nil || got.GrowattHost != "gw" || got.SolcastAPIKey != "keep" {
		t.Fatalf("got %+v, %v", got, err)
	}
	var stored string
	if err := db.QueryRow(`SELECT settings FROM app_settings WHERE id = 1`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != clean {
		t.Fatalf("the row was rewritten: %s", stored)
	}
}

// The Growatt cloud connection was removed: a row with only its fields (no
// older obsolete ones) loses the token and the account's password too.
func TestLoadRemovesTheGrowattCloudFields(t *testing.T) {
	db := dbtest.New(t)
	if _, err := db.Exec(`INSERT INTO app_settings (id, settings) VALUES (1, $1)`,
		`{"growatt_host":"","growatt_unit":1,"solcast_api_key":"keep",`+
			`"growatt_token":"api-token","growatt_region":"eu","growatt_serial":"SN1","growatt_username":"user","growatt_password":"growatt-secret"}`); err != nil {
		t.Fatal(err)
	}
	st, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Load(Credentials{}); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := db.QueryRow(`SELECT settings FROM app_settings WHERE id = 1`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"api-token", "growatt-secret", "growatt_username", "growatt_serial"} {
		if strings.Contains(raw, secret) {
			t.Errorf("%s is still stored: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, `"solcast_api_key":"keep"`) {
		t.Errorf("another service's key was lost: %s", raw)
	}
}
