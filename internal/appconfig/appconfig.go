// Package appconfig stores the API credentials that are edited on the
// settings page (the inverter, Solcast, Carnot, …) in the database.
package appconfig

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"strconv"
	"strings"

	"solar-planner/internal/mqtt"
	"solar-planner/internal/prices"
)

// Credentials are shown in plain text on the settings page.
type Credentials struct {
	// The inverter: a Growatt reached over Modbus TCP (an RS485 serial
	// server). Live values and every inverter write go through it.
	GrowattHost string `json:"growatt_host"` // serial server host (optional :port, default 502)
	GrowattUnit int    `json:"growatt_unit"` // Modbus unit id, 1 by default

	SolcastAPIKey     string `json:"solcast_api_key"`
	SolcastResourceID string `json:"solcast_resource_id"`
	CarnotAPIKey      string `json:"carnot_api_key"`
	CarnotUser        string `json:"carnot_user"` // e-mail of the Carnot account
	// CarnotHours is how far Carnot's forecast reaches past the last
	// published spot price, in hours. 0 = prices.DefaultForecastHours.
	CarnotHours int `json:"carnot_hours"`

	// Grid company (netselskab) whose tariff is added to the spot price, by
	// prices.GridOperator name. Empty = prices.DefaultGridOperator (Cerius).
	GridOperator string `json:"grid_operator"`
	// Spot price area, "DK1" or "DK2". Empty = PRICE_AREA (default DK2), so
	// installs saved before this setting keep the area from the environment.
	PriceArea string `json:"price_area"`

	// AI plan review. One provider is active at a time.
	AIProvider string `json:"ai_provider"` // "" | "deepseek" | "claude"
	AIAPIKey   string `json:"ai_api_key"`
	AIModel    string `json:"ai_model"`
	AIBaseURL  string `json:"ai_base_url"` // optional override (self-hosted/proxy)

	// The Zaptec login from before cmd/zaptec-bridge had its own. Unused,
	// but kept so the previous release finds it during a rollout.
	ZaptecUser           string `json:"zaptec_user"`
	ZaptecPassword       string `json:"zaptec_password"`
	ZaptecInstallationID string `json:"zaptec_installation_id"`

	// MQTT: the live values and the planner's state are published to a broker
	// the user runs, and commands on its /set topics are accepted. An empty broker is off.
	MQTTBroker   string `json:"mqtt_broker"`
	MQTTUser     string `json:"mqtt_user"`
	MQTTPassword string `json:"mqtt_password"`
	MQTTPrefix   string `json:"mqtt_prefix"` // empty = mqtt.DefaultPrefix
	// MQTTDiscovery announces the entities to Home Assistant under
	// MQTTDiscoveryPrefix (empty = mqtt.DefaultDiscoveryPrefix).
	MQTTDiscovery       bool   `json:"mqtt_discovery"`
	MQTTDiscoveryPrefix string `json:"mqtt_discovery_prefix"`
	// MQTTInverterWrites accepts raw inverter settings (charge rate, stop
	// charge, work mode slots) over MQTT. Off, they are published read-only.
	MQTTInverterWrites bool `json:"mqtt_inverter_writes"`
}

// GrowattConfigured reports whether the inverter's serial server address is
// entered.
func (c Credentials) GrowattConfigured() bool {
	return c.GrowattHost != ""
}

type Store struct {
	db *sql.DB
}

// NewStore wraps db; the table comes from the migrations.
func NewStore(db *sql.DB) (*Store, error) {
	return &Store{db: db}, nil
}

// obsoleteKeys are fields of removed features that an old row may still
// carry, some of them secrets (a cloud API key, an SSH password that gave root
// on a device, a web password, a Growatt account's token and password). Load writes a row holding any of them back
// without them.
var obsoleteKeys = []string{
	"inverter_source",
	"sa_mode", "sa_api_key", "sa_site_name", "sa_local_host", "sa_local_password",
	"sa_ssh_host", "sa_ssh_port", "sa_ssh_user", "sa_ssh_password", "sa_ssh_host_key",
	// The Growatt cloud connection (6.3.0–6.4.x): the account's API token and
	// its username and password.
	"growatt_token", "growatt_region", "growatt_serial", "growatt_username", "growatt_password",
}

// Load returns the saved credentials. If nothing has been saved yet, seed is
// stored and returned (used once to carry over values from the environment).
// A row that still holds fields of a removed feature is written back without
// them.
func (s *Store) Load(seed Credentials) (Credentials, error) {
	var raw string
	err := s.db.QueryRow(`SELECT settings FROM app_settings WHERE id = 1`).Scan(&raw)
	if err == sql.ErrNoRows {
		return seed, s.Save(seed)
	}
	if err != nil {
		return Credentials{}, err
	}
	var c Credentials
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return Credentials{}, err
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		return Credentials{}, err
	}
	for _, k := range obsoleteKeys {
		if _, ok := keys[k]; ok {
			// Credentials no longer has the field, so saving drops it. A
			// failure only means it is tried again on the next load.
			if err := s.Save(c); err != nil {
				log.Printf("settings: could not remove the fields of removed features: %v", err)
			}
			break
		}
	}
	return c, nil
}

func (s *Store) Save(c Credentials) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO app_settings (id, settings) VALUES (1, $1)
		ON CONFLICT (id) DO UPDATE SET settings = EXCLUDED.settings`, string(raw))
	return err
}

// FromForm reads the settings form. Values are trimmed; empty is allowed
// (that turns the integration off).
func FromForm(f url.Values) Credentials {
	v := func(k string) string { return strings.TrimSpace(f.Get(k)) }
	return Credentials{
		SolcastAPIKey:     v("solcast_api_key"),
		SolcastResourceID: v("solcast_resource_id"),
		CarnotAPIKey:      v("carnot_api_key"),
		CarnotUser:        v("carnot_user"),
		AIProvider:        v("ai_provider"),
		AIAPIKey:          v("ai_api_key"),
		AIModel:           v("ai_model"),
		AIBaseURL:         v("ai_base_url"),
	}
}

// ServiceNames are the IDs used by /settings/connections/{service}.
var ServiceNames = []string{"inverter", "energidataservice", "solcast", "carnot", "ai", "mqtt"}

// FromServiceForm applies only one service's fields to cur, so saving one
// card never wipes the keys in another card.
func FromServiceForm(service string, f url.Values, cur Credentials) (Credentials, error) {
	v := func(k string) string { return strings.TrimSpace(f.Get(k)) }
	switch service {
	case "inverter":
		// The Growatt's serial server: live values and every inverter write.
		// An empty address turns the inverter connection off.
		cur.GrowattHost = cleanHost(v("growatt_host"))
		cur.GrowattUnit = 1
		if s := v("growatt_unit"); s != "" {
			n, err := strconv.Atoi(s)
			if err != nil || n < 1 || n > 247 {
				return cur, fmt.Errorf("growatt_unit must be 1–247")
			}
			cur.GrowattUnit = n
		}
	case "energidataservice":
		op, ok := prices.LookupGridOperator(v("grid_operator"))
		if !ok {
			return cur, fmt.Errorf("unknown grid operator %q", v("grid_operator"))
		}
		area, ok := prices.NormalizeArea(v("price_area"))
		if !ok {
			return cur, fmt.Errorf("unknown price area %q (DK1 or DK2)", v("price_area"))
		}
		cur.GridOperator, cur.PriceArea = op.Name, area
	case "solcast":
		cur.SolcastAPIKey = v("solcast_api_key")
		cur.SolcastResourceID = v("solcast_resource_id")
	case "carnot":
		cur.CarnotAPIKey = v("carnot_api_key")
		cur.CarnotUser = v("carnot_user")
		cur.CarnotHours = 0
		if h := v("carnot_hours"); h != "" {
			n, err := strconv.Atoi(h)
			if err != nil || n < 1 || n > prices.MaxForecastHours {
				return cur, fmt.Errorf("carnot_hours must be 1–%d", prices.MaxForecastHours)
			}
			cur.CarnotHours = n
		}
	case "ai":
		p := v("ai_provider")
		if p != "" && p != "deepseek" && p != "claude" {
			return cur, fmt.Errorf("ai_provider must be deepseek, claude or empty")
		}
		cur.AIProvider = p
		cur.AIAPIKey = v("ai_api_key")
		cur.AIModel = v("ai_model")
		cur.AIBaseURL = v("ai_base_url")
	case "mqtt":
		broker := v("mqtt_broker")
		if broker != "" {
			if _, err := mqtt.BrokerURL(broker); err != nil {
				return cur, err
			}
		}
		prefix := strings.Trim(v("mqtt_prefix"), "/")
		if prefix != "" && !mqtt.ValidPrefix(prefix) {
			return cur, fmt.Errorf("the MQTT topic prefix may only hold letters, digits, _ and -, in levels separated by /")
		}
		disc := strings.Trim(v("mqtt_discovery_prefix"), "/")
		if disc != "" && !mqtt.ValidPrefix(disc) {
			return cur, fmt.Errorf("the discovery prefix may only hold letters, digits, _ and -, in levels separated by /")
		}
		cur.MQTTBroker, cur.MQTTUser, cur.MQTTPassword = broker, v("mqtt_user"), f.Get("mqtt_password")
		cur.MQTTPrefix, cur.MQTTDiscoveryPrefix = prefix, disc
		cur.MQTTDiscovery = f.Get("mqtt_discovery") == "on"
		cur.MQTTInverterWrites = f.Get("mqtt_inverter_writes") == "on"
	default:
		return cur, fmt.Errorf("unknown service %q", service)
	}
	return cur, nil
}

// cleanHost reduces what a user may paste ("http://192.168.1.5/") to a
// host[:port], which is what the clients expect. The scheme
// (any case), path, query and fragment are dropped; bracketed IPv6 such as
// "[fe80::1]:80" is kept intact.
func cleanHost(h string) string {
	h = strings.TrimSpace(h)
	if h == "" {
		return ""
	}
	if !strings.Contains(h, "://") {
		h = "http://" + h
	}
	u, err := url.Parse(h)
	if err != nil || u.Host == "" {
		// Unparseable: fall back to cutting at the first path/query/fragment.
		h = h[strings.Index(h, "://")+3:]
		if i := strings.IndexAny(h, "/?#"); i >= 0 {
			h = h[:i]
		}
		return strings.TrimSpace(h)
	}
	return strings.TrimSpace(u.Host) // url.Parse already dropped userinfo's "@" part
}
