package filewalker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/kolide/launcher/v2/ee/agent/types"
	"github.com/kolide/launcher/v2/ee/observability"
)

// filewalker stores a configured walk definition and where the results go
type filewalker struct {
	name string   // the name of this walker
	spec walkSpec // what to walk

	slogger      *slog.Logger
	resultsStore types.GetterSetterDeleter
}

func newFilewalker(spec walkSpec, resultsStore types.GetterSetterDeleter, slogger *slog.Logger) *filewalker {
	names := make([]string, 0, len(spec.matchers))
	for _, m := range spec.matchers {
		names = append(names, m.name)
	}
	name := strings.Join(names, ",")
	return &filewalker{
		name:         name,
		spec:         spec,
		slogger:      slogger.With("filewalker_name", name),
		resultsStore: resultsStore,
	}
}

// Filewalk executes the configured walkSpec once and stores the results in resultStore. Context
// is respected and interrupts walks and result storage.
func (f *filewalker) Filewalk(ctx context.Context) {
	ctx, span := observability.StartSpan(ctx, "filewalk_name", f.name)
	defer span.End()

	walkStart := time.Now()
	results := make(map[string][]string, len(f.spec.matchers))
	for _, m := range f.spec.matchers {
		results[m.name] = make([]string, 0)
	}
	errorCounts := make(map[string]int)
	var pathsWalked, dirsSkipped int

	for _, match := range f.spec.roots {
		// filepath.WalkDir, but directories return a state which is passed to every child of that directory walked.
		// Approach below uses state to track for a folder which matchers are active or can become active.
		//
		// Descent into a directory stops when all matchers are removed and no roots in walkSpec specify matchers
		// for a child path.
		if err := walkDirWithState(match, newMatcherSet(), func(path string, d fs.DirEntry, err error, activeMatchers matcherSet) (matcherSet, error) {
			// activate holds all top-most paths at which matchers apply. They get added here from walkSpec
			// and pruned below.
			// NB: a file can activate a matcher.
			activeMatchers = activeMatchers.with(f.spec.activate[canonicalize(path)])

			// Prune matchers which skip this folder's children. Descent to children can stop here
			// when all matchers are exhausted and our spec has no additional roots underneath with more.
			// d may be nil on a stat failure (err != nil).
			if d != nil && d.IsDir() {
				activeMatchers = activeMatchers.withoutSkipping(path)
				// Keep descending with nothing active if another config's root lies below.
				if activeMatchers.empty() && !f.spec.hasRootBelow(path) {
					dirsSkipped++
					return newMatcherSet(), fs.SkipDir
				}
			}

			// This function is called twice on error, once without, and we return matchers both times in case
			// there was a partial read of dir contents.
			if err != nil {
				key, expected := classifyWalkError(err)
				errorCounts[key]++
				if !expected {
					f.slogger.Log(ctx, slog.LevelWarn,
						"error while filewalking",
						"start_dir", match,
						"path", path,
						"err", err,
					)
				}
				return activeMatchers, nil
			}
			if ctx.Err() != nil {
				f.slogger.Log(ctx, slog.LevelDebug, "file walk interrupted by context error", "err", ctx.Err())
				return matcherSet{}, filepath.SkipAll
			}

			pathsWalked++

			// Add this file to our results.
			for m := range activeMatchers.matching(path, d) {
				results[m.name] = append(results[m.name], path)
			}
			return activeMatchers, nil
		}); err != nil {
			// Log error, but continue on to process other root dirs
			f.slogger.Log(ctx, slog.LevelError,
				"could not complete filewalk in directory",
				"start_dir", match,
				"err", err,
			)
		}
		if ctx.Err() != nil {
			f.slogger.Log(ctx, slog.LevelDebug, "file walk interrupted by context error", "err", ctx.Err())
			return
		}
	}

	span.AddEvent("walk_complete")

	filesMatched := make(map[string]int, len(results))
	for _, m := range f.spec.matchers {
		if ctx.Err() != nil {
			f.slogger.Log(ctx, slog.LevelDebug, "file walk interrupted by context error", "err", ctx.Err())
			return
		}
		f.storeResults(ctx, m.name, results[m.name])
		filesMatched[m.name] = len(results[m.name])
	}

	span.AddEvent("walk_results_stored")

	f.slogger.Log(ctx, slog.LevelInfo,
		"completed filewalk",
		"walk_duration", time.Since(walkStart).String(),
		"error_counts", errorCounts,
		"paths_walked", pathsWalked,
		"dirs_skipped", dirsSkipped,
		"files_matched", filesMatched,
	)
}

// storeResults stores one matcher's results, then its last walk time.
func (f *filewalker) storeResults(ctx context.Context, name string, paths []string) {
	resultsRaw, err := json.Marshal(paths)
	if err != nil {
		f.slogger.Log(ctx, slog.LevelError,
			"could not marshal filewalk results for storage",
			"config_name", name,
			"err", err,
		)
		return
	}
	if err := f.resultsStore.Set([]byte(name), resultsRaw); err != nil {
		f.slogger.Log(ctx, slog.LevelError,
			"could not set filewalk results in storage",
			"config_name", name,
			"err", err,
		)
		return
	}

	// Since we've successfully walked and stored the results, store the last walk time
	lastWalkTimeBuffer := &bytes.Buffer{}
	if err := binary.Write(lastWalkTimeBuffer, binary.NativeEndian, time.Now().Unix()); err != nil {
		f.slogger.Log(ctx, slog.LevelError,
			"could not convert last walk timestamp to bytes",
			"config_name", name,
			"err", err,
		)
		return
	}
	if err := f.resultsStore.Set(LastWalkTimeKey(name), lastWalkTimeBuffer.Bytes()); err != nil {
		f.slogger.Log(ctx, slog.LevelError,
			"could not set last walk time in storage",
			"config_name", name,
			"err", err,
		)
	}
}

// LastWalkTimeKey gives the key to query the results store to retrieve the last walk time for the given filewalker.
func LastWalkTimeKey(filewalkName string) []byte {
	return fmt.Appendf(nil, "%s_last_walk", filewalkName)
}
