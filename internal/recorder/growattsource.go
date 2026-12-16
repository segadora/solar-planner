package recorder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"time"

	"solar-planner/internal/appconfig"
	"solar-planner/internal/growatt"
)

const (
	// emitEvery is the snapshot rate.
	emitEvery = time.Second
	// configEvery is how often the saved connection is compared with the one
	// in use.
	configEvery = 30 * time.Second
)

// ErrCredentialsChanged ends a session so the caller reconnects with the new
// connection settings. It is not a failure.
var ErrCredentialsChanged = errors.New("inverter connection settings changed")

// growattConfig is the Modbus connection of the Growatt source: a config that
// no longer matches (a change of address or unit id) ends the session.
type growattConfig struct {
	Host string // serial server host or IP, optional :port (default 502)
	Unit byte   // Modbus unit id
}

// Configured reports whether a serial server address is entered.
func (c growattConfig) Configured() bool { return c.Host != "" }

// growattConfigFunc is the Growatt connection, read fresh for every session
// and every 30 s while connected.
func growattConfigFunc(db *sql.DB) func() (growattConfig, error) {
	st, err := appconfig.NewStore(db)
	if err != nil {
		// A store that cannot be built fails every read.
		return func() (growattConfig, error) { return growattConfig{}, err }
	}
	return func() (growattConfig, error) {
		c, err := st.Load(appconfig.Credentials{})
		if err != nil {
			return growattConfig{}, err
		}
		return growattConfig{Host: c.GrowattHost, Unit: byte(max(1, min(c.GrowattUnit, 247)))}, nil
	}
}

// GrowattConfigFromDB reads the Growatt connection from the main database,
// where the settings page stores it.
func GrowattConfigFromDB(db *sql.DB) (func() (growattConfig, error), error) {
	if _, err := growattConfigFunc(db)(); err != nil {
		return nil, err
	}
	return growattConfigFunc(db), nil
}

// GrowattSource records a Growatt MOD TL3-XH through the Modbus TCP serial
// server, one measurement read per emit. A failed read ends the session (the
// recorder reconnects with backoff); a changed configuration ends it with
// ErrCredentialsChanged.
type GrowattSource struct {
	config func() (growattConfig, error)
	now    func() time.Time
	// Intervals; tests shorten them.
	emitEvery, configEvery time.Duration
	// device builds the connection; replaced in tests with a stub.
	device func(growattConfig) (measurer, error)

	report      func(phase, errText string) // set by the recorder; nil = ignore
	loggedUnset bool
}

// measurer is the part of the device the source uses; tests replace it.
type measurer interface {
	Measure(ctx context.Context) (*growatt.Snapshot, error)
}

// NewGrowattSource builds the source; config is read for every connection and
// every 30 s while connected. A changed connection ends the session with
// ErrCredentialsChanged, which the recorder reconnects from without backoff.
func NewGrowattSource(config func() (growattConfig, error)) *GrowattSource {
	return &GrowattSource{
		config: config, now: time.Now,
		emitEvery: emitEvery, configEvery: configEvery,
		device: func(c growattConfig) (measurer, error) {
			return growatt.New(c.Host, c.Unit), nil
		},
	}
}

// SetStatusFunc implements StatusReporter.
func (s *GrowattSource) SetStatusFunc(f func(phase, errText string)) { s.report = f }

func (s *GrowattSource) status(phase, errText string) {
	if s.report != nil {
		s.report(phase, errText)
	}
}

func (s *GrowattSource) Name() string { return "growatt" }

// Run holds one session: a measurement read per tick, emitted with the
// canonical metric names. The two Modbus reads per tick (a few hundred ms on
// the RS485 bus) are the snapshot interval in practice; ticks that overrun
// just space the readings out.
func (s *GrowattSource) Run(ctx context.Context, emit func(Reading)) error {
	cfg, err := s.waitConfigured(ctx)
	if err != nil {
		return err
	}
	dev, err := s.device(cfg)
	if err != nil {
		return err
	}
	if cl, ok := dev.(interface{ Close() }); ok {
		defer cl.Close()
	}
	s.status(PhaseWaiting, "")

	tick := time.NewTicker(s.emitEvery)
	defer tick.Stop()
	check := time.NewTicker(s.configEvery)
	defer check.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-check.C:
			if now, err := s.config(); err == nil && now != cfg {
				return ErrCredentialsChanged
			}
		case <-tick.C:
			at := s.now()
			sn, err := dev.Measure(ctx)
			if err != nil {
				return err
			}
			s.status(PhaseRunning, "")
			emit(Reading{At: at, Values: map[string]float64{
				MetricPV:      sn.PVW,
				MetricLoad:    sn.LoadW,
				MetricGrid:    sn.GridW,
				MetricBattery: sn.BatteryW,
				MetricSOC:     sn.SOCPct,
				// The per-phase grid voltages, under the topic names the
				// pages read; phase 1 keeps the topic the Solar Assistant
				// history uses.
				"inverter_1/grid_voltage":   sn.Vac1,
				"inverter_1/grid_voltage_2": sn.Vac2,
				"inverter_1/grid_voltage_3": sn.Vac3,
				// The rest the two reads give, for the Inverter pages; no
				// extra traffic on the shared RS485 bus.
				"inverter_1/grid_frequency": sn.Fac,
				"total/battery_voltage":     sn.Vbat,
				"total/battery_current":     sn.Ibat,
				"inverter_1/pv_voltage_1":   sn.Vpv1,
				"inverter_1/pv_current_1":   sn.Ipv1,
				"inverter_1/pv_voltage_2":   sn.Vpv2,
				"inverter_1/pv_current_2":   sn.Ipv2,
			}})
		}
	}
}

// waitConfigured returns the connection once the serial server address is
// set up, checking every 30 s. It logs once that it is waiting.
func (s *GrowattSource) waitConfigured(ctx context.Context) (growattConfig, error) {
	for {
		cfg, err := s.config()
		switch {
		case err != nil:
			return growattConfig{}, fmt.Errorf("read Growatt settings: %w", err)
		case cfg.Configured():
			return cfg, nil
		}
		s.status(PhaseWaiting, "")
		if !s.loggedUnset {
			log.Print("recorder: no inverter serial server address; waiting for it to be entered under Connections")
			s.loggedUnset = true
		}
		select {
		case <-ctx.Done():
			return growattConfig{}, ctx.Err()
		case <-time.After(s.configEvery):
		}
	}
}
