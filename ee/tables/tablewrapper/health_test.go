package tablewrapper

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kolide/launcher/v2/ee/agent/flags/keys"
	"github.com/kolide/launcher/v2/ee/agent/types"
	typesmocks "github.com/kolide/launcher/v2/ee/agent/types/mocks"
	"github.com/kolide/launcher/v2/ee/gowrapper"
	"github.com/kolide/launcher/v2/pkg/log/multislogger"
	"github.com/kolide/launcher/v2/pkg/threadsafebuffer"
	"github.com/osquery/osquery-go/plugin/table"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// countsFor returns the current counts for one table without resetting the window.
func (h *healthRecorder) countsFor(tableName string) TableCounts {
	h.lock.Lock()
	defer h.lock.Unlock()

	if s, ok := h.tables[tableName]; ok {
		return s.read()
	}
	return TableCounts{Name: tableName}
}

// since returns the counts added after an earlier reading. The process-wide recorder keeps
// its counts across runs of a test (-count=N), so tests against it compare deltas.
// TotalMs and MaxMs are left out: they depend on how long the calls really took.
func (c TableCounts) since(earlier TableCounts) TableCounts {
	return TableCounts{
		Name:      c.Name,
		Query:     c.Query - earlier.Query,
		Error:     c.Error - earlier.Error,
		Empty:     c.Empty - earlier.Empty,
		Timeout:   c.Timeout - earlier.Timeout,
		Cancelled: c.Cancelled - earlier.Cancelled,
		NoWorker:  c.NoWorker - earlier.NoWorker,
	}
}

func TestHealthRecorder_record(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name     string
		outcomes []queryOutcome
		expected TableCounts
	}{
		{name: "success", outcomes: []queryOutcome{outcomeSuccess}, expected: TableCounts{Query: 1}},
		{name: "empty", outcomes: []queryOutcome{outcomeEmpty}, expected: TableCounts{Query: 1, Empty: 1}},
		{name: "error", outcomes: []queryOutcome{outcomeError}, expected: TableCounts{Query: 1, Error: 1}},
		{name: "timeout is a query but not an error", outcomes: []queryOutcome{outcomeTimeout}, expected: TableCounts{Query: 1, Timeout: 1}},
		{name: "cancelled is a query but not an error", outcomes: []queryOutcome{outcomeCancelled}, expected: TableCounts{Query: 1, Cancelled: 1}},
		{name: "no worker is not a query", outcomes: []queryOutcome{outcomeNoWorker}, expected: TableCounts{NoWorker: 1}},
		{
			name:     "mixed",
			outcomes: []queryOutcome{outcomeSuccess, outcomeEmpty, outcomeError, outcomeTimeout, outcomeNoWorker, outcomeError},
			expected: TableCounts{Query: 5, Error: 2, Empty: 1, Timeout: 1, NoWorker: 1},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHealthRecorder()
			for _, o := range tt.outcomes {
				h.record("test_table", o, 0)
			}

			tt.expected.Name = "test_table"
			require.Equal(t, tt.expected, h.countsFor("test_table"))
		})
	}
}

func TestHealthRecorder_recordDurations(t *testing.T) {
	t.Parallel()

	type call struct {
		outcome queryOutcome
		elapsed time.Duration
	}

	for _, tt := range []struct {
		name            string
		calls           []call
		expectedTotalMs int64
		expectedMaxMs   int64
	}{
		{
			name:            "single call",
			calls:           []call{{outcomeSuccess, 40 * time.Millisecond}},
			expectedTotalMs: 40,
			expectedMaxMs:   40,
		},
		{
			name: "every outcome that counts as a query adds its time",
			calls: []call{
				{outcomeSuccess, 10 * time.Millisecond},
				{outcomeEmpty, 20 * time.Millisecond},
				{outcomeError, 30 * time.Millisecond},
				{outcomeTimeout, 4 * time.Minute},
			},
			expectedTotalMs: 240_060,
			expectedMaxMs:   240_000,
		},
		{
			name:            "no worker adds no time",
			calls:           []call{{outcomeNoWorker, time.Second}, {outcomeSuccess, 5 * time.Millisecond}},
			expectedTotalMs: 5,
			expectedMaxMs:   5,
		},
		{
			name: "sub-millisecond calls add up before rounding",
			calls: []call{
				{outcomeSuccess, 400 * time.Microsecond},
				{outcomeSuccess, 400 * time.Microsecond},
				{outcomeSuccess, 400 * time.Microsecond},
				{outcomeSuccess, 400 * time.Microsecond},
				{outcomeSuccess, 400 * time.Microsecond},
			},
			expectedTotalMs: 2,
			expectedMaxMs:   0,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			h := newHealthRecorder()
			for _, c := range tt.calls {
				h.record("test_table", c.outcome, c.elapsed)
			}

			counts, _, _ := h.snapshotAndReset()
			require.Len(t, counts, 1)
			require.Equal(t, tt.expectedTotalMs, counts[0].TotalMs, "total_ms")
			require.Equal(t, tt.expectedMaxMs, counts[0].MaxMs, "max_ms")

			// Durations start over with the next window
			h.record("test_table", outcomeSuccess, time.Millisecond)
			counts, _, _ = h.snapshotAndReset()
			require.Len(t, counts, 1)
			require.Equal(t, int64(1), counts[0].TotalMs, "total_ms after reset")
			require.Equal(t, int64(1), counts[0].MaxMs, "max_ms after reset")
		})
	}
}

func TestHealthRecorder_snapshotAndReset(t *testing.T) {
	t.Parallel()

	h := newHealthRecorder()
	h.record("b_table", outcomeSuccess, 0)
	h.record("b_table", outcomeEmpty, 0)
	h.record("b_table", outcomeError, 0)
	h.record("b_table", outcomeTimeout, 0)
	h.record("a_table", outcomeNoWorker, 0)

	counts, windowStart, windowEnd := h.snapshotAndReset()
	require.Equal(t, []TableCounts{
		{Name: "a_table", NoWorker: 1},
		{Name: "b_table", Query: 4, Error: 1, Empty: 1, Timeout: 1},
	}, counts, "only tables with counts are listed, sorted by name")
	require.False(t, windowEnd.Before(windowStart))

	// The next window starts where the last one ended, with no counts
	counts, nextWindowStart, _ := h.snapshotAndReset()
	require.Empty(t, counts)
	require.Equal(t, windowEnd, nextWindowStart)
}

func TestHealthRecorder_concurrentRecordsAndSnapshots(t *testing.T) {
	t.Parallel()

	h := newHealthRecorder()
	var total atomic.Int64
	snapshot := func() {
		counts, _, _ := h.snapshotAndReset()
		for _, c := range counts {
			total.Add(c.Error)
		}
	}

	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			for range 100 {
				h.record("concurrent_table", outcomeError, 0)
			}
		})
	}
	for range 5 {
		wg.Go(snapshot)
	}
	wg.Wait()
	snapshot()

	// Every record lands in exactly one snapshot
	require.Equal(t, int64(5000), total.Load())
}

func TestGenerate_recordsTimeoutAndNoWorker(t *testing.T) {
	t.Parallel()

	mockFlags := typesmocks.NewFlags(t)
	mockFlags.On("TableGenerateTimeout").Return(4 * time.Minute)
	mockFlags.On("RegisterChangeObserver", mock.Anything, keys.TableGenerateTimeout).Return()

	tableName := "test_health_timeout_no_worker"
	before := tableHealth.countsFor(tableName)
	wt := newWrappedTable(mockFlags, multislogger.NewNopLogger(), tableName, func(ctx context.Context, queryContext table.QueryContext) ([]map[string]string, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, WithTableGenerateTimeout(10*time.Millisecond))

	_, err := wt.generate(t.Context(), table.QueryContext{})
	require.Error(t, err)

	// Occupy every worker so the next call is turned away. The timed-out call's worker is
	// released shortly after generate returns, so wait for it.
	require.Eventually(t, func() bool { return wt.workers.TryAcquire(numWorkers) }, 5*time.Second, time.Millisecond)
	_, err = wt.generate(t.Context(), table.QueryContext{})
	require.ErrorContains(t, err, "no workers available")
	wt.workers.Release(numWorkers)

	after := tableHealth.countsFor(tableName)
	require.Equal(t, TableCounts{Name: tableName, Query: 1, Timeout: 1, NoWorker: 1}, after.since(before))

	// The timed-out call counts for at least as long as we waited for it
	require.GreaterOrEqual(t, after.TotalMs-before.TotalMs, int64(10), "total_ms")
	require.GreaterOrEqual(t, after.MaxMs, int64(10), "max_ms")
}

// newTestHealthReporter returns a reporter with its own recorder that logs JSON to logs.
func newTestHealthReporter(t *testing.T, enabled bool) (*HealthReporter, *threadsafebuffer.ThreadSafeBuffer) {
	t.Helper()

	logs := &threadsafebuffer.ThreadSafeBuffer{}
	k := typesmocks.NewKnapsack(t)
	k.On("Slogger").Return(slog.New(slog.NewJSONHandler(logs, nil)))
	k.On("TableHealthReportingEnabled").Return(enabled).Maybe()
	k.On("GetEnrollmentDetails").Return(types.EnrollmentDetails{OSName: "macOS", OSVersion: "26.7.1"}).Maybe()

	r := NewHealthReporter(k)
	r.recorder = newHealthRecorder()
	return r, logs
}

type loggedSummary struct {
	Msg           string        `json:"msg"`
	Level         string        `json:"level"`
	SchemaVersion int           `json:"schema_version"`
	WindowStart   time.Time     `json:"window_start"`
	WindowEnd     time.Time     `json:"window_end"`
	Part          int           `json:"part"`
	Parts         int           `json:"parts"`
	OSName        string        `json:"os_name"`
	OSVersion     string        `json:"os_version"`
	Arch          string        `json:"arch"`
	Tables        []TableCounts `json:"tables"`
}

// summaries returns every table_health_summary record logged so far.
func summaries(t *testing.T, logs *threadsafebuffer.ThreadSafeBuffer) []loggedSummary {
	t.Helper()

	var found []loggedSummary
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if line == "" {
			continue
		}
		var s loggedSummary
		require.NoError(t, json.Unmarshal([]byte(line), &s))
		if s.Msg == "table_health_summary" {
			found = append(found, s)
		}
	}
	return found
}

func TestHealthReporter_report(t *testing.T) {
	t.Parallel()

	r, logs := newTestHealthReporter(t, true)
	r.recorder.record("kolide_plist", outcomeEmpty, 40*time.Millisecond)
	r.recorder.record("kolide_wifi_networks", outcomeError, 250*time.Millisecond)
	r.recorder.record("kolide_wifi_networks", outcomeNoWorker, 0)
	r.recorder.record("kolide_zero_ms", outcomeSuccess, 0)

	r.report(t.Context())

	// Check the raw keys, not just what unmarshals into the struct. Zero outcome counts are
	// left out; query, total_ms and max_ms are always present.
	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(logs.String()), &raw))
	for _, key := range []string{"msg", "level", "schema_version", "window_start", "window_end", "part", "parts", "os_name", "os_version", "arch", "tables", "component"} {
		require.Contains(t, raw, key)
	}
	require.Equal(t, []any{
		map[string]any{"name": "kolide_plist", "query": float64(1), "empty": float64(1), "total_ms": float64(40), "max_ms": float64(40)},
		map[string]any{"name": "kolide_wifi_networks", "query": float64(1), "error": float64(1), "no_worker": float64(1), "total_ms": float64(250), "max_ms": float64(250)},
		map[string]any{"name": "kolide_zero_ms", "query": float64(1), "total_ms": float64(0), "max_ms": float64(0)},
	}, raw["tables"])

	logged := summaries(t, logs)
	require.Len(t, logged, 1)
	require.Equal(t, "INFO", logged[0].Level)
	require.Equal(t, healthSummarySchemaVersion, logged[0].SchemaVersion)
	require.False(t, logged[0].WindowEnd.Before(logged[0].WindowStart))
	require.Equal(t, 1, logged[0].Part)
	require.Equal(t, 1, logged[0].Parts)
	require.Equal(t, "macOS", logged[0].OSName)
	require.Equal(t, "26.7.1", logged[0].OSVersion)
	require.Equal(t, runtime.GOARCH, logged[0].Arch)

	// Nothing is logged when no table was queried
	r.report(t.Context())
	require.Len(t, summaries(t, logs), 1)
}

// sendBufferMaxWriteBytes mirrors maxWriteBytes in pkg/sendbuffer: the log shipper drops any
// longer log line whole.
const sendBufferMaxWriteBytes = 8 * 1024

func TestHealthReporter_reportStaysUnderShipperLineLimit(t *testing.T) {
	t.Parallel()

	// Log the way the log shipper does (see logshipper.SlogHandler): JSON with the source block,
	// plus the identifying attributes it adds. Values are longer than real ones on purpose.
	logs := &threadsafebuffer.ThreadSafeBuffer{}
	long := strings.Repeat("x", 64)
	slogger := slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{AddSource: true})).With(
		"launcher_version", long, "os", long, "osquery_version", long, "device_id", long,
		"munemo", long, "organization_id", long, "serial_number", long,
	)
	k := typesmocks.NewKnapsack(t)
	k.On("Slogger").Return(slogger)
	k.On("TableHealthReportingEnabled").Return(true)
	k.On("GetEnrollmentDetails").Return(types.EnrollmentDetails{OSName: long, OSVersion: long})

	r := NewHealthReporter(k)
	r.recorder = newHealthRecorder()

	// Worst case: more tables than launcher registers, long names, every count non-zero and large.
	const tableCount = 150
	names := make(map[string]bool, tableCount)
	for i := range tableCount {
		name := fmt.Sprintf("kolide_%03d_%s", i, strings.Repeat("n", 56))
		names[name] = true
		r.recorder.tables[name] = &tableStats{
			counts: TableCounts{Name: name, Query: 99_999_999, Error: 99_999_999, Empty: 99_999_999, Timeout: 99_999_999, Cancelled: 99_999_999, NoWorker: 99_999_999},
			total:  999_999 * time.Hour,
			max:    999 * time.Hour,
		}
	}

	r.report(t.Context())

	expectedParts := (tableCount + maxTablesPerRecord - 1) / maxTablesPerRecord
	var parts []loggedSummary
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		require.LessOrEqual(t, len(line), sendBufferMaxWriteBytes, "a record over the limit is dropped by the log shipper")
		var s loggedSummary
		require.NoError(t, json.Unmarshal([]byte(line), &s))
		parts = append(parts, s)
	}
	require.Len(t, parts, expectedParts)

	// The parts share the window, are numbered 1..parts, and list every table exactly once
	for i, p := range parts {
		require.Equal(t, i+1, p.Part)
		require.Equal(t, expectedParts, p.Parts)
		require.Equal(t, parts[0].WindowStart, p.WindowStart)
		require.Equal(t, parts[0].WindowEnd, p.WindowEnd)
		require.LessOrEqual(t, len(p.Tables), maxTablesPerRecord)
		for _, table := range p.Tables {
			require.True(t, names[table.Name], "unexpected or repeated table %s", table.Name)
			delete(names, table.Name)
		}
	}
	require.Empty(t, names, "every table must be reported")
}

func TestHealthReporter_reportWhenDisabled(t *testing.T) {
	t.Parallel()

	r, logs := newTestHealthReporter(t, false)
	r.recorder.record("kolide_plist", outcomeSuccess, 0)

	r.report(t.Context())
	require.Empty(t, summaries(t, logs))

	// The window is still reset, so re-enabling never reports the disabled period
	counts, _, _ := r.recorder.snapshotAndReset()
	require.Empty(t, counts)
}

func TestHealthReporter_Execute(t *testing.T) {
	t.Parallel()

	r, logs := newTestHealthReporter(t, true)
	r.interval = 10 * time.Millisecond

	done := make(chan error, 1)
	gowrapper.Go(t.Context(), multislogger.NewNopLogger(), func() {
		done <- r.Execute()
	})

	require.Eventually(t, func() bool {
		r.recorder.record("kolide_plist", outcomeSuccess, 0)
		return len(summaries(t, logs)) > 0
	}, 5*time.Second, 5*time.Millisecond, "no summary was logged on the ticker")

	r.Interrupt(nil)
	r.Interrupt(nil) // extra calls must not block
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Execute did not return after Interrupt")
	}
}
