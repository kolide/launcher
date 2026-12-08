package tablewrapper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/pprof"
	"slices"
	"sync"
	"time"

	"github.com/kolide/launcher/v2/ee/agent/flags/keys"
	"github.com/kolide/launcher/v2/ee/agent/types"
	"github.com/kolide/launcher/v2/ee/gowrapper"
	"github.com/kolide/launcher/v2/ee/observability"
	"github.com/osquery/osquery-go/plugin/table"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/semaphore"
)

const (
	DefaultTableTimeout = 4 * time.Minute
	numWorkers          = 5
)

type wrappedTable struct {
	flagsController types.Flags
	slogger         *slog.Logger
	name            string
	gen             table.GenerateFunc
	genTimeout      time.Duration
	genTimeoutLock  *sync.Mutex
	workers         *semaphore.Weighted
	tableOpts       []table.TableOpt
	metricAttrs     metric.MeasurementOption
}

type TablePluginOption func(*wrappedTable)

// WithTableGenerateTimeout overrides the default table timeout of four minutes.
// The control server may override this value.
func WithTableGenerateTimeout(genTimeout time.Duration) TablePluginOption {
	return func(w *wrappedTable) {
		w.genTimeout = genTimeout
	}
}

// WithDescription sets the informational table description passed to the underlying osquery table plugin.
func WithDescription(description string) TablePluginOption {
	return func(w *wrappedTable) {
		w.tableOpts = append(w.tableOpts, table.WithDescription(description))
	}
}

// WithNote sets the informational table note passed to the underlying osquery table plugin.
func WithNote(note string) TablePluginOption {
	return func(w *wrappedTable) {
		w.tableOpts = append(w.tableOpts, table.WithNotes(note))
	}
}

// WithExample adds an example, which will be passed to the underlying osquery table plugin
func WithExample(example string) TablePluginOption {
	return func(w *wrappedTable) {
		w.tableOpts = append(w.tableOpts, table.WithExample(example))
	}
}

type generateResult struct {
	rows []map[string]string
	err  error
}

// New returns a table plugin that will attempt to execute a query up until the given timeout,
// at which point it will instead return no rows and a timeout error.
func New(flags types.Flags, slogger *slog.Logger, name string, columns []table.ColumnDefinition, gen table.GenerateFunc, opts ...TablePluginOption) *table.Plugin {
	wt := newWrappedTable(flags, slogger, name, gen, opts...)
	return table.NewPlugin(name, columns, wt.generate, wt.tableOpts...) //nolint:forbidigo // This is our one allowed usage of table.NewPlugin
}

// newWrappedTable returns a new `wrappedTable`. We split the constructor out for ease of testing
// specific wrappedTable functionality around flag changes.
func newWrappedTable(flags types.Flags, slogger *slog.Logger, name string, gen table.GenerateFunc, opts ...TablePluginOption) *wrappedTable {
	wt := &wrappedTable{
		flagsController: flags,
		slogger:         slogger.With("table_name", name),
		name:            name,
		gen:             gen,
		genTimeout:      flags.TableGenerateTimeout(),
		genTimeoutLock:  &sync.Mutex{},
		workers:         semaphore.NewWeighted(numWorkers),
		// Building the attribute set on every counter increment is slower and allocates
		// more than reusing it, so construct it once here.
		metricAttrs: metric.WithAttributeSet(attribute.NewSet(attribute.String("table_name", name))),
	}

	for _, opt := range opts {
		opt(wt)
	}

	flags.RegisterChangeObserver(wt, keys.TableGenerateTimeout)

	return wt
}

// FlagsChanged satisfies the types.FlagsChangeObserver interface -- handles updates to flags
// that we care about, which is just `TableGenerateTimeout`
func (wt *wrappedTable) FlagsChanged(ctx context.Context, flagKeys ...keys.FlagKey) {
	ctx, span := observability.StartSpan(ctx)
	defer span.End()

	if !slices.Contains(flagKeys, keys.TableGenerateTimeout) {
		return
	}

	wt.genTimeoutLock.Lock()
	defer wt.genTimeoutLock.Unlock()

	newGenTimeout := wt.flagsController.TableGenerateTimeout()
	if newGenTimeout == wt.genTimeout {
		return
	}

	wt.slogger.Log(ctx, slog.LevelInfo,
		"received changed value for table_generate_timeout",
		"old_timeout", wt.genTimeout.String(),
		"new_timeout", newGenTimeout.String(),
	)

	wt.genTimeout = newGenTimeout
}

// generate wraps `wt.gen`, ensuring the function is traced and that it does not run for longer
// than `wt.genTimeout`.
func (wt *wrappedTable) generate(ctx context.Context, queryContext table.QueryContext) ([]map[string]string, error) {
	ctx, span := observability.StartSpan(ctx, "table_name", wt.name, "table_generate_timeout", wt.genTimeout.String())
	defer span.End()

	// Get the current timeout value -- this value can change per the control server
	wt.genTimeoutLock.Lock()
	genTimeout := wt.genTimeout
	wt.genTimeoutLock.Unlock()

	ctx, cancel := context.WithTimeout(ctx, genTimeout)
	defer cancel()

	// A worker must be available for us to try to run the generate function --
	// we don't want too many calls to the same table piling up.
	if !wt.workers.TryAcquire(1) {
		span.AddEvent("no_workers_available")
		tableHealth.record(wt.name, outcomeNoWorker, 0)
		return nil, fmt.Errorf("no workers available (limit %d)", numWorkers)
	}

	// Prepare pprof labels
	labels := pprof.Labels("table_name", wt.name)

	// channel to hold results
	resultChan := make(chan *generateResult, 1)

	// Tables call all kinds of external libraries, sometimes they panic.
	// To prevent our channel read from blocking, we need to ensure we write something.
	// (this recovery function is passed to our GoWithRecoveryAction tablewrapper)
	onPanic := func(r any) {
		span.AddEvent("panic")
		if recoveredErr, ok := r.(error); ok {
			resultChan <- &generateResult{nil, fmt.Errorf("panic in %s: %w", wt.name, recoveredErr)}
		} else {
			// Handle cases where something other than an error was panicked
			resultChan <- &generateResult{nil, fmt.Errorf("panic in %s: %v", wt.name, r)}
		}
	}

	// Kick off running the query
	queryStartTime := time.Now()
	pprof.Do(ctx, labels, func(ctx context.Context) {
		gowrapper.GoWithRecoveryAction(ctx, wt.slogger, func() {
			defer wt.workers.Release(1)

			rows, err := wt.gen(ctx, queryContext)
			span.AddEvent("generate_returned")
			resultChan <- &generateResult{
				rows: rows,
				err:  err,
			}
		}, onPanic)
	})

	// Wait for results up until the timeout
	select {
	case result := <-resultChan:
		observability.TablewrapperQueryCounter.Add(ctx, 1, wt.metricAttrs)
		if result.err != nil {
			observability.TablewrapperErrorCounter.Add(ctx, 1, wt.metricAttrs)
			tableHealth.record(wt.name, outcomeError, time.Since(queryStartTime))
		} else if len(result.rows) == 0 {
			observability.TablewrapperEmptyCounter.Add(ctx, 1, wt.metricAttrs)
			tableHealth.record(wt.name, outcomeEmpty, time.Since(queryStartTime))
		} else {
			tableHealth.record(wt.name, outcomeSuccess, time.Since(queryStartTime))
		}
		return result.rows, result.err
	case <-ctx.Done():
		observability.TablewrapperQueryCounter.Add(ctx, 1, wt.metricAttrs)
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// The caller gave up on the query (e.g. osquery dropped the connection) before our timeout.
			tableHealth.record(wt.name, outcomeCancelled, time.Since(queryStartTime))
			span.AddEvent("generate_cancelled")
			err := fmt.Errorf("querying %s: %w", wt.name, ctx.Err())
			observability.SetError(span, err)
			return nil, err
		}
		queriedColumns := columnsFromConstraints(queryContext)
		wt.slogger.Log(ctx, slog.LevelWarn,
			"query timed out",
			"queried_columns", fmt.Sprintf("%+v", queriedColumns),
			"query_start_time", queryStartTime.String(),
			"query_timeout", genTimeout.String(),
		)
		observability.TablewrapperTimeoutCounter.Add(ctx, 1, wt.metricAttrs)
		tableHealth.record(wt.name, outcomeTimeout, time.Since(queryStartTime))
		span.AddEvent("generate_timed_out")
		err := fmt.Errorf("querying %s timed out after %s (queried columns: %v)", wt.name, genTimeout.String(), queriedColumns)
		observability.SetError(span, err)
		return nil, err
	}
}

// columnsFromConstraints extracts the column names from the query for logging purposes
func columnsFromConstraints(queryContext table.QueryContext) []string {
	keys := make([]string, 0, len(queryContext.Constraints))
	for k := range queryContext.Constraints {
		keys = append(keys, k)
	}

	return keys
}
