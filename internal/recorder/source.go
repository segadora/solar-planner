// Package recorder records the inverter's values locally, at up to 1 Hz, into
// its own tables of the shared PostgreSQL database (metric, sample, minute,
// archive, ...), keeps them under a retention policy and can serve the
// planner's half-hour history from them.
//
// The recorder is meant to be the only process that talks to the inverter for
// data: a Source feeds it Readings, and everything downstream (storage,
// roll-ups, archives, History) only knows canonical metric names. A Modbus
// source is a drop-in: implement Source and emit the canonical names directly.
package recorder

import (
	"context"
	"time"

	"solar-planner/internal/solar"
)

// Source produces Readings until ctx is done or the connection fails. Run
// blocks; it returns an error when the source is lost (the caller reconnects
// with backoff). A source with nothing to connect to yet does not fail: the
// Growatt source waits (reporting PhaseWaiting) until it is set up.
type Source interface {
	Run(ctx context.Context, emit func(Reading)) error
	Name() string
}

// Reading is one snapshot: the value of every metric that is fresh at At.
type Reading struct {
	// At is when the snapshot was taken (the tick).
	At time.Time
	// MeasuredAt is when the newest of Values was actually received from the
	// device. Zero means the values were measured at At.
	MeasuredAt time.Time
	Values     map[string]float64
	// Raw is for register dumps. The Growatt source leaves it empty.
	Raw []RawBlock
}

// RawBlock is an opaque named blob captured at the Reading's time.
type RawBlock struct {
	Name string
	Data []byte
}

// Canonical metric names. Values are in W (powers) and % (soc_pct).
const (
	MetricPV      = "pv_w"
	MetricLoad    = "load_w"
	MetricGrid    = "grid_w" // + import, − export
	MetricBattery = "battery_w"
	MetricSOC     = "soc_pct"
)

// canonicalTopics is the one place that maps the topic names (the layout the
// pages and MQTT use) to the canonical names. The Growatt source emits the
// canonical names directly.
var canonicalTopics = map[string]string{
	solar.TopicPV:      MetricPV,
	solar.TopicLoad:    MetricLoad,
	solar.TopicGrid:    MetricGrid,
	solar.TopicBattery: MetricBattery,
	solar.TopicSOC:     MetricSOC,
}

// CanonicalMetric is the canonical name of a topic, if it has one.
func CanonicalMetric(topic string) (string, bool) {
	m, ok := canonicalTopics[topic]
	return m, ok
}

// metricTopics is the inverse of canonicalTopics: the topic a canonical
// metric is surfaced as, the names the pages read. A metric without a topic
// of its own has no entry and the UI ignores it.
var metricTopics = map[string]string{
	MetricPV:      solar.TopicPV,
	MetricLoad:    solar.TopicLoad,
	MetricGrid:    solar.TopicGrid,
	MetricBattery: solar.TopicBattery,
	MetricSOC:     solar.TopicSOC,
}

// MetricTopic is the topic a canonical metric is surfaced as.
func MetricTopic(m string) (string, bool) {
	t, ok := metricTopics[m]
	return t, ok
}
