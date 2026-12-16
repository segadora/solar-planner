package recorder

import (
	"cmp"
	"fmt"
	"log"
	"math"
	"sync"
	"time"
)

const (
	// keepalive is how long a flat value goes without a stored row.
	keepalive = 60 * time.Second
	// maxPending bounds the rows held in memory while the database refuses
	// writes; the oldest are dropped (and logged) rather than growing forever.
	maxPending = 500_000
	// dropLogEvery is the shortest gap between two "dropping rows" log lines.
	dropLogEvery = time.Minute
)

type lastStored struct {
	ts int64
	v  float64
}

// Every pending row carries a sequence number from one counter (samples,
// minutes and raw blocks share it), so a flush can drop exactly the rows it
// wrote even when a trim removed older rows meanwhile.
type sampleRow struct {
	seq  uint64
	name string
	ts   int64
	v    float64
}

// minuteAcc accumulates one metric's current minute from the 1 Hz snapshots.
type minuteAcc struct {
	minute        int64 // unix seconds, start of the minute
	n             int
	sum, min, max float64
}

type minuteRow struct {
	seq  uint64
	name string
	acc  minuteAcc
}

type rawRow struct {
	seq  uint64
	name string
	ts   int64
	data []byte
}

// Writer turns Readings into rows. Add only touches memory; Flush writes
// everything pending in one transaction (the recorder calls it every 5 s and
// on shutdown).
//
// Flush is serialised: the minute upsert merges (n and the mean add up), so
// two flushes writing the same pending rows at once would count them twice.
type Writer struct {
	st *Store

	flushMu sync.Mutex // held for the whole of Flush

	mu      sync.Mutex
	last    map[string]lastStored
	accs    map[string]*minuteAcc
	samples []sampleRow
	minutes []minuteRow
	raws    []rawRow
	seq     uint64 // last sequence number handed out

	maxPending int
	// Rows trimmed since the last "dropping" log line, and when that was.
	droppedSamples, droppedMinutes, droppedRaws int
	lastDropLog                                 time.Time

	state      State
	stateDirty bool

	// StatusTap, when set, sees every SetStatus change (the live stream
	// feed). Called without the writer's mutex held.
	StatusTap func(phase, errText string)

	// started is the set of metrics whose live_start row this writer already
	// wrote (or found), so a flush does not repeat the statement for them.
	started map[string]bool

	// beforeWrite, when set by a test, runs after a flush took its rows and
	// before it writes them, with how many of each it is about to write.
	beforeWrite func(samples, minutes, raws int)
}

// NewWriter starts a writer whose state row says source is running since now.
func NewWriter(st *Store, source string, now time.Time) *Writer {
	return &Writer{
		st: st, last: map[string]lastStored{}, accs: map[string]*minuteAcc{}, started: map[string]bool{}, maxPending: maxPending,
		// Until the source says otherwise nothing has been read: it is waiting.
		state: State{Source: source, Phase: PhaseWaiting, StartedAt: now.UTC()}, stateDirty: true,
	}
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// Add records one Reading. Non-finite values are dropped. A sample row is kept
// only when the value changed since the metric's previous row, or when 60 s
// passed since it; every value counts towards the minute roll-up.
func (w *Writer) Add(r Reading) {
	ts := r.At.UnixMilli()
	minute := ts / 60_000 * 60
	w.mu.Lock()
	defer w.mu.Unlock()
	for name, v := range r.Values {
		if !finite(v) {
			continue
		}
		if l, ok := w.last[name]; !ok || v != l.v || ts-l.ts >= keepalive.Milliseconds() {
			w.seq++
			w.samples = append(w.samples, sampleRow{w.seq, name, ts, v})
			w.last[name] = lastStored{ts, v}
		}
		a := w.accs[name]
		if a != nil && a.minute != minute {
			w.seq++
			w.minutes = append(w.minutes, minuteRow{w.seq, name, *a})
			a = nil
		}
		if a == nil {
			a = &minuteAcc{minute: minute, min: v, max: v}
			w.accs[name] = a
		}
		a.n++
		a.sum += v
		a.min = math.Min(a.min, v)
		a.max = math.Max(a.max, v)
	}
	for _, b := range r.Raw {
		w.seq++
		w.raws = append(w.raws, rawRow{w.seq, b.Name, ts, append([]byte(nil), b.Data...)})
	}
	if len(r.Values) > 0 || len(r.Raw) > 0 {
		// The time the values were measured, not the tick: a source that goes
		// quiet must stop advancing last_reading.
		at := r.MeasuredAt
		if at.IsZero() {
			at = r.At
		}
		if at.After(w.state.LastReading) {
			w.state.LastReading = at.UTC()
			w.stateDirty = true
		}
	}
	w.trimLocked(r.At)
}

// trimLocked drops the oldest pending rows beyond maxPending and counts them
// for logDropsLocked. now is the caller's clock (a reading's time, or Flush's),
// so the log rate limit is testable.
func (w *Writer) trimLocked(now time.Time) {
	if over := len(w.samples) - w.maxPending; over > 0 {
		w.droppedSamples += over
		w.samples = w.samples[over:]
	}
	if over := len(w.minutes) - w.maxPending; over > 0 {
		w.droppedMinutes += over
		w.minutes = w.minutes[over:]
	}
	if over := len(w.raws) - max(w.maxPending/100, 1); over > 0 {
		w.droppedRaws += over
		w.raws = w.raws[over:]
	}
	w.logDropsLocked(now, false)
}

// logDropsLocked reports the rows trimmed since the last report, at most once
// a minute (force: now), so a database that stays unwritable does not flood
// the log at 1 Hz.
func (w *Writer) logDropsLocked(now time.Time, force bool) {
	if w.droppedSamples+w.droppedMinutes+w.droppedRaws == 0 {
		return
	}
	if !force && now.Sub(w.lastDropLog) < dropLogEvery {
		return
	}
	log.Printf("recorder: dropped %d unwritten samples, %d minute roll-ups, %d raw blocks (database not accepting writes)",
		w.droppedSamples, w.droppedMinutes, w.droppedRaws)
	w.droppedSamples, w.droppedMinutes, w.droppedRaws = 0, 0, 0
	w.lastDropLog = now
}

// SetStatus records what the source is doing and, for PhaseError, why. The
// source counts as connected while it is running or stalled. It is written
// with the next flush, and handed to StatusTap (the live stream) when one is
// set.
func (w *Writer) SetStatus(phase, errText string) {
	w.mu.Lock()
	connected := phase == PhaseRunning || phase == PhaseStalled
	if w.state.Phase == phase && w.state.Connected == connected && w.state.LastError == errText {
		w.mu.Unlock()
		return
	}
	w.state.Phase, w.state.Connected, w.state.LastError = phase, connected, errText
	w.stateDirty = true
	tap := w.StatusTap
	w.mu.Unlock()
	if tap != nil {
		tap(phase, errText)
	}
}

// setDisconnected marks the source as no longer connected (shutdown) without
// changing what it last reported.
func (w *Writer) setDisconnected() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.state.Connected {
		w.state.Connected = false
		w.stateDirty = true
	}
}

// Flush writes everything pending in one transaction. Minutes that are over at
// now are closed first; with final set, the minute in progress is written too
// (merged into any row a restart in the same minute adds). On error nothing is
// lost: the rows stay pending for the next flush.
func (w *Writer) Flush(now time.Time, final bool) error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	w.mu.Lock()
	cur := now.Unix() / 60 * 60
	for name, a := range w.accs {
		if final || a.minute < cur {
			w.seq++
			w.minutes = append(w.minutes, minuteRow{w.seq, name, *a})
			delete(w.accs, name)
		}
	}
	w.trimLocked(now)
	w.logDropsLocked(now, final)
	samples, minutes, raws := w.samples, w.minutes, w.raws
	upTo := w.seq // every row taken here has a sequence number <= upTo
	st, stDirty := w.state, w.stateDirty
	w.mu.Unlock()
	if len(samples) == 0 && len(minutes) == 0 && len(raws) == 0 && !stDirty {
		return nil
	}

	if w.beforeWrite != nil {
		w.beforeWrite(len(samples), len(minutes), len(raws))
	}
	if err := w.write(samples, minutes, raws, st, stDirty); err != nil {
		return err
	}

	w.mu.Lock()
	// Drop what was written, by sequence number: rows added while the
	// transaction ran are newer, and a trim may have removed older ones, so
	// a count of rows would drop the wrong ones.
	w.samples = dropThrough(w.samples, upTo, func(r sampleRow) uint64 { return r.seq })
	w.minutes = dropThrough(w.minutes, upTo, func(r minuteRow) uint64 { return r.seq })
	w.raws = dropThrough(w.raws, upTo, func(r rawRow) uint64 { return r.seq })
	if w.state == st {
		w.stateDirty = false
	}
	w.mu.Unlock()
	return nil
}

func (w *Writer) write(samples []sampleRow, minutes []minuteRow, raws []rawRow, st State, stDirty bool) error {
	tx, err := w.st.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Metric ids this transaction created are only cached once it commits:
	// a rolled-back metric row must not stay in the store's cache.
	created := map[string]int64{}
	ids := map[string]int64{}
	id := func(name string) (int64, error) {
		if v, ok := ids[name]; ok {
			return v, nil
		}
		v, err := w.st.metricIDTx(tx, name)
		if err != nil {
			return 0, err
		}
		ids[name] = v
		created[name] = v
		return v, nil
	}

	var newStarts []string
	if len(samples) > 0 {
		// The last row of a timestamp wins, as a replacing insert per row
		// would leave it; one statement cannot name a key twice.
		rows := make([][]any, 0, len(samples))
		for _, s := range lastPerKey(samples, func(r sampleRow) [2]any { return [2]any{r.name, r.ts} }) {
			mid, err := id(s.name)
			if err != nil {
				return err
			}
			rows = append(rows, []any{mid, s.ts, s.v})
		}
		if _, err := insertRows(tx, `INSERT INTO sample (metric_id, ts_ms, value)`,
			`ON CONFLICT (metric_id, ts_ms) DO UPDATE SET value = EXCLUDED.value`, 3, rows); err != nil {
			return err
		}
		// Remember where live recording started for each metric, once: a
		// history import stops there, and sample's MIN(ts_ms) moves forward as
		// pruning runs, so it cannot be the source of that.
		for name, mid := range ids {
			if w.started[name] {
				continue
			}
			// ids only holds metrics this transaction inserted a sample row
			// for, so the statement either inserts the row now or finds the
			// one an earlier process wrote; both mean the recorder has started
			// recording the metric, so the name is marked once the statement
			// ran and the transaction commits. Marking only on
			// RowsAffected() > 0 would leave the flag false whenever the row
			// already exists and re-run the statement on every flush.
			// MIN(ts_ms) is a single seek on the primary key, and HAVING
			// refuses to insert a NULL for a metric with no sample row.
			if _, err := tx.Exec(`INSERT INTO live_start (metric_id, ts_ms)
				SELECT $1::bigint, MIN(ts_ms) FROM sample WHERE metric_id = $1 HAVING MIN(ts_ms) IS NOT NULL
				ON CONFLICT (metric_id) DO NOTHING`, mid); err != nil {
				return err
			}
			newStarts = append(newStarts, name)
		}
	}
	if len(minutes) > 0 {
		// Merging upsert: a restart inside a minute adds to the row the
		// previous run wrote at shutdown instead of replacing it (see
		// minuteUpsertTail). Two rows of one minute in this batch (a clock
		// that stepped back) go into consecutive statements, so the second
		// merges into the first as it would one by one.
		type key struct {
			name   string
			minute int64
		}
		runs := uniqueRuns(minutes, func(m minuteRow) key { return key{m.name, m.acc.minute} },
			func(a, b minuteRow) int {
				return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.acc.minute, b.acc.minute))
			})
		for _, run := range runs {
			rows := make([][]any, 0, len(run))
			for _, m := range run {
				mid, err := id(m.name)
				if err != nil {
					return err
				}
				// n is capped here too: the invariant belongs to the column,
				// not to the conflict path, and a source faster than 1 Hz
				// would otherwise store more seconds than a minute has.
				rows = append(rows, []any{mid, m.acc.minute, min(m.acc.n, 60), m.acc.sum / float64(m.acc.n), m.acc.min, m.acc.max})
			}
			if _, err := insertRows(tx, minuteInsertHead, minuteUpsertTail, 6, rows); err != nil {
				return err
			}
		}
	}
	if len(raws) > 0 {
		rows := make([][]any, 0, len(raws))
		for _, r := range lastPerKey(raws, func(r rawRow) [2]any { return [2]any{r.name, r.ts} }) {
			rows = append(rows, []any{r.name, r.ts, r.data})
		}
		if _, err := insertRows(tx, `INSERT INTO raw_block (name, ts_ms, data)`,
			`ON CONFLICT (name, ts_ms) DO UPDATE SET data = EXCLUDED.data`, 3, rows); err != nil {
			return err
		}
	}
	if stDirty {
		var last int64
		if !st.LastReading.IsZero() {
			last = st.LastReading.UnixMilli()
		}
		if _, err := tx.Exec(`INSERT INTO recorder_state (id, source, connected, phase, last_reading_ms, last_error, started_ms)
			VALUES (1, $1, $2, $3, $4, $5, $6)
			ON CONFLICT (id) DO UPDATE SET source = EXCLUDED.source, connected = EXCLUDED.connected, phase = EXCLUDED.phase,
				last_reading_ms = EXCLUDED.last_reading_ms, last_error = EXCLUDED.last_error, started_ms = EXCLUDED.started_ms`,
			st.Source, boolInt(st.Connected), st.Phase, last, st.LastError, st.StartedAt.UnixMilli()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	for name, id := range created {
		w.st.rememberMetric(name, id)
	}
	for _, name := range newStarts {
		w.started[name] = true
	}
	return nil
}

// dropThrough is s without its leading rows whose sequence number is <= upTo
// (s is in ascending order), copied so the written prefix can be freed.
func dropThrough[T any](s []T, upTo uint64, seq func(T) uint64) []T {
	i := 0
	for i < len(s) && seq(s[i]) <= upTo {
		i++
	}
	if i >= len(s) {
		return nil
	}
	return append([]T(nil), s[i:]...)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
