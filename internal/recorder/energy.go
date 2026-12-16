package recorder

import (
	"fmt"
	"time"
)

// EnergyTotals is how much energy moved along each line of the energy flow
// over a period, in kWh, from the minute roll-ups.
type EnergyTotals struct {
	SolarKWh            float64
	LoadKWh             float64
	GridImportKWh       float64
	GridExportKWh       float64
	BatteryChargeKWh    float64
	BatteryDischargeKWh float64
	// Coverage is the share of the period's minutes that have a house
	// consumption roll-up (0–1): below 1 the recording has gaps and the
	// totals are partial.
	Coverage float64
}

// joulesPerKWh converts the Σ W × s of the roll-ups to kWh.
const joulesPerKWh = 3.6e6

// EnergyTotals sums the roll-ups in [from, to). Each minute row counts as its
// mean power over 60 s; a minute without a row (the recorder was down) adds
// nothing and lowers Coverage. Grid power is + import / − export and battery
// power + charging / − discharging, so each minute's mean is split by sign —
// a minute that both imported and exported nets out, which slightly
// undercounts both directions. A metric the recorder never wrote is 0.
func (s *Store) EnergyTotals(from, to time.Time) (EnergyTotals, error) {
	var out EnergyTotals
	if !to.After(from) {
		return out, nil
	}
	sum := func(metric string) (pos, neg float64, rows int64, err error) {
		id, known, err := s.lookupMetric(metric)
		if err != nil || !known {
			return 0, 0, 0, err
		}
		err = s.db.QueryRow(`SELECT COALESCE(SUM(GREATEST(mean, 0)), 0) * 60, COALESCE(SUM(GREATEST(-mean, 0)), 0) * 60, COUNT(*)
			FROM minute WHERE metric_id = $1 AND minute_ts >= $2 AND minute_ts < $3`,
			id, from.Unix(), to.Unix()).Scan(&pos, &neg, &rows)
		return pos / joulesPerKWh, neg / joulesPerKWh, rows, err
	}
	var err error
	var loadRows int64
	// The canonical names: the Growatt source writes only these (the old
	// SolarAssistant source wrote them next to the topics, and an import per
	// import-from-solar-assistant.md writes them too).
	if out.SolarKWh, _, _, err = sum(MetricPV); err != nil {
		return out, fmt.Errorf("energy totals: %w", err)
	}
	if out.LoadKWh, _, loadRows, err = sum(MetricLoad); err != nil {
		return out, fmt.Errorf("energy totals: %w", err)
	}
	if out.GridImportKWh, out.GridExportKWh, _, err = sum(MetricGrid); err != nil {
		return out, fmt.Errorf("energy totals: %w", err)
	}
	if out.BatteryChargeKWh, out.BatteryDischargeKWh, _, err = sum(MetricBattery); err != nil {
		return out, fmt.Errorf("energy totals: %w", err)
	}
	minutes := int64((to.Sub(from) + time.Minute - 1) / time.Minute)
	out.Coverage = min(1, float64(loadRows)/float64(minutes))
	return out, nil
}
