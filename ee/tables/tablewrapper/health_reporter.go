package tablewrapper

import (
	"context"
	"log/slog"
	"runtime"
	"slices"
	"sync/atomic"
	"time"

	"github.com/kolide/launcher/v2/ee/agent/types"
	"github.com/kolide/launcher/v2/ee/observability"
)

const (
	healthSummarySchemaVersion = 1
	// healthReportInterval is short because the ticker only advances while the device is awake,
	// and a restart loses the open window: a long interval would miss devices with short sessions.
	healthReportInterval = 1 * time.Hour
	// maxTablesPerRecord keeps each record under the log shipper's 8 KB limit per log line, even with
	// long table names and large counts; a longer line is dropped whole. Windows with more tables
	// are logged as several records that share window_start and window_end.
	maxTablesPerRecord = 25
)

// HealthReporter periodically logs table_health_summary records with the per-table
// outcomes since the previous report, split into parts of at most maxTablesPerRecord tables. The log shipper adds device and org identifiers.
// Counts live in memory, so the open window is lost when launcher stops.
type HealthReporter struct {
	knapsack    types.Knapsack
	slogger     *slog.Logger
	recorder    *healthRecorder
	interval    time.Duration // lowered in tests
	interrupt   chan struct{}
	interrupted atomic.Bool
}

func NewHealthReporter(k types.Knapsack) *HealthReporter {
	return &HealthReporter{
		knapsack:  k,
		slogger:   k.Slogger().With("component", "table_health_reporter"),
		recorder:  tableHealth,
		interval:  healthReportInterval,
		interrupt: make(chan struct{}, 1), // buffered so Interrupt never blocks
	}
}

func (r *HealthReporter) Execute() error {
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.report(context.Background())
		case <-r.interrupt:
			return nil
		}
	}
}

func (r *HealthReporter) Interrupt(_ error) {
	if r.interrupted.Swap(true) {
		return
	}

	r.interrupt <- struct{}{}
}

// report logs the counts since the previous report. The window is reset even when reporting
// is disabled, so turning it back on never reports counts from the disabled period.
func (r *HealthReporter) report(ctx context.Context) {
	ctx, span := observability.StartSpan(ctx)
	defer span.End()

	tables, windowStart, windowEnd := r.recorder.snapshotAndReset()
	if len(tables) == 0 || !r.knapsack.TableHealthReportingEnabled() {
		return
	}

	enrollmentDetails := r.knapsack.GetEnrollmentDetails()
	parts := (len(tables) + maxTablesPerRecord - 1) / maxTablesPerRecord
	part := 0
	for chunk := range slices.Chunk(tables, maxTablesPerRecord) {
		part++
		r.slogger.Log(ctx, slog.LevelInfo,
			"table_health_summary",
			"schema_version", healthSummarySchemaVersion,
			"window_start", windowStart.UTC().Format(time.RFC3339),
			"window_end", windowEnd.UTC().Format(time.RFC3339),
			"part", part,
			"parts", parts,
			"os_name", enrollmentDetails.OSName,
			"os_version", enrollmentDetails.OSVersion,
			"arch", runtime.GOARCH,
			"tables", chunk,
		)
	}
}
