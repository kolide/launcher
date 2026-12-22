// runner spawns child processes to run the unprivileged launcher for all users
// logged in.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	syncatomic "sync/atomic"
	"time"

	"github.com/kolide/kit/ulid"
	"github.com/kolide/kit/version"
	"github.com/kolide/krypto/pkg/echelper"
	"github.com/kolide/launcher/v2/ee/agent"
	"github.com/kolide/launcher/v2/ee/agent/flags/keys"
	"github.com/kolide/launcher/v2/ee/agent/types"
	"github.com/kolide/launcher/v2/ee/allowedcmd"
	"github.com/kolide/launcher/v2/ee/consoleuser"
	"github.com/kolide/launcher/v2/ee/currentprocess"
	runnerserver "github.com/kolide/launcher/v2/ee/desktop/runner/server"
	"github.com/kolide/launcher/v2/ee/desktop/user/client"
	"github.com/kolide/launcher/v2/ee/desktop/user/menu"
	"github.com/kolide/launcher/v2/ee/desktop/user/notify"
	"github.com/kolide/launcher/v2/ee/gowrapper"
	"github.com/kolide/launcher/v2/ee/log"
	"github.com/kolide/launcher/v2/ee/observability"
	"github.com/kolide/launcher/v2/ee/presencedetection"
	"github.com/kolide/launcher/v2/ee/ui/assets"
	"github.com/kolide/launcher/v2/pkg/atomic"
	"github.com/kolide/launcher/v2/pkg/backoff"
	"github.com/kolide/launcher/v2/pkg/rungroup"
	"github.com/shirou/gopsutil/v4/process"
	"golang.org/x/exp/maps"
)

const nonWindowsDesktopSocketPrefix = "desktop.sock"

type desktopUsersProcessesRunnerOption func(*DesktopUsersProcessesRunner)

// WithExecutablePath sets the path to the executable that will be run for each desktop.
func WithExecutablePath(path string) desktopUsersProcessesRunnerOption {
	return func(r *DesktopUsersProcessesRunner) {
		r.executablePath = path
	}
}

// WithInterruptTimeout sets the timeout for the runner to wait for processes to exit when interrupted.
func WithInterruptTimeout(timeout time.Duration) desktopUsersProcessesRunnerOption {
	return func(r *DesktopUsersProcessesRunner) {
		r.interruptTimeout = timeout
	}
}

// WithAuthToken sets the auth token for the runner
func WithAuthToken(token string) desktopUsersProcessesRunnerOption {
	return func(r *DesktopUsersProcessesRunner) {
		r.userServerAuthToken = token
	}
}

// WithUsersFilesRoot sets the launcher root dir with will be the parent dir
// for kolide desktop files on a per user basis
func WithUsersFilesRoot(usersFilesRoot string) desktopUsersProcessesRunnerOption {
	return func(r *DesktopUsersProcessesRunner) {
		r.usersFilesRoot = usersFilesRoot
	}
}

var instance *DesktopUsersProcessesRunner
var instanceSet = &sync.Once{}

func setInstance(r *DesktopUsersProcessesRunner) {
	instanceSet.Do(func() {
		instance = r
	})
}

func InstanceDesktopProcessRecords() map[string]processRecord {
	if instance == nil {
		return nil
	}

	return instance.uidProcs
}

func InstanceDesktopAuthToken() string {
	if instance == nil {
		return ""
	}

	return instance.userServerAuthToken
}

type NoExplorerProcessError struct {
	uid string
}

func (e NoExplorerProcessError) Error() string {
	return fmt.Sprintf("no explorer process found for uid: %s", e.uid)
}

func (e NoExplorerProcessError) Is(target error) bool {
	_, ok := target.(NoExplorerProcessError)
	return ok
}

// DesktopUsersProcessesRunner creates a launcher desktop process each time it detects
// a new console (GUI) user. If the current console user's desktop process dies, it
// will create a new one.
// Initialize with New().
type DesktopUsersProcessesRunner struct {
	slogger *slog.Logger
	// updateInterval is the interval on which desktop processes will be spawned, if necessary
	updateInterval *atomic.Duration
	// updateTicker is the ticker for the update interval, stored so it can be reset when interval changes
	updateTicker *time.Ticker
	// menuRefreshInterval is the interval on which the desktop menu will be refreshed
	menuRefreshInterval time.Duration
	interrupt           chan struct{}
	interrupted         syncatomic.Bool
	// uidProcs is a map of uid to desktop process
	uidProcs     map[string]processRecord
	uidProcsLock *sync.Mutex
	// procsWg is a WaitGroup to wait for all desktop processes to finish during an interrupt
	procsWg *sync.WaitGroup
	// interruptTimeout how long to wait for desktop proccesses to finish on interrupt
	interruptTimeout time.Duration
	// executablePath is the path to the launcher executable. Currently this is only set during testing
	// due to needing to build the binary to test as a result of some test harness weirdness.
	// See runner_test.go for more details.
	executablePath string
	// userServerAuthToken is the auth token to use when connecting to the launcher user server
	userServerAuthToken string
	// usersFilesRoot is the launcher root dir with will be the parent dir
	// for kolide desktop files on a per user basis
	usersFilesRoot string
	// knapsack is the almighty sack of knaps
	knapsack types.Knapsack
	// runnerServer is a local server that desktop processes call to monitor parent
	runnerServer *runnerserver.RunnerServer
	// osVersion is the version of the OS, cached in new
	osVersion string
	// currentUid is the process owning uid, cached in new
	currentUid string
	// elevated is whether the process runs elevated, cached in new
	elevated bool
	// cachedMenuData is the cached label values of the currently displayed menu data, used for detecting changes
	cachedMenuData *menuItemCache
	// deviceTrustRebrand is the cached value of the DeviceTrustRebrand flag
	deviceTrustRebrand syncatomic.Bool
	// desktopGoMaxProcs is the cached value of the DesktopGoMaxProcs flag
	desktopGoMaxProcs syncatomic.Int64
	// desktopEnabled is the cached value of the DesktopEnabled flag
	desktopEnabled syncatomic.Bool
	// kolideServerURL is the cached value of the KolideServerURL flag
	kolideServerURL syncatomic.Value
}

// processRecord is used to track spawned desktop processes.
// The path is used to ensure another process has not taken the same pid.
// The existence of a process record does not mean the process is running.
// If, for example, a user logs out, the process record will remain until the
// user logs in again and it is replaced.
type processRecord struct {
	Process                    *os.Process
	StartTime, LastHealthCheck time.Time
	path                       string
	socketPath                 string
}

func (pr processRecord) String() string {
	return fmt.Sprintf("%s [socket: %s, started: %s, last_health_check: %s])",
		pr.path,
		pr.socketPath,
		pr.StartTime.String(),
		pr.LastHealthCheck.String(),
	)
}

// New creates and returns a new DesktopUsersProcessesRunner runner and initializes all required fields
func New(k types.Knapsack, messenger runnerserver.Messenger, opts ...desktopUsersProcessesRunnerOption) (*DesktopUsersProcessesRunner, error) {
	runner := &DesktopUsersProcessesRunner{
		interrupt:           make(chan struct{}),
		uidProcs:            make(map[string]processRecord),
		uidProcsLock:        &sync.Mutex{},
		updateInterval:      atomic.NewDuration(k.DesktopUpdateInterval()),
		menuRefreshInterval: k.DesktopMenuRefreshInterval(),
		procsWg:             &sync.WaitGroup{},
		interruptTimeout:    time.Second * 5,
		usersFilesRoot:      agent.TempPath("kolide-desktop"),
		knapsack:            k,
		cachedMenuData:      newMenuItemCache(),
	}

	runner.slogger = k.Slogger().With("component", "desktop_runner")
	runner.deviceTrustRebrand.Store(k.DeviceTrustRebrand())
	runner.desktopGoMaxProcs.Store(int64(k.DesktopGoMaxProcs()))
	runner.desktopEnabled.Store(k.DesktopEnabled())
	runner.kolideServerURL.Store(k.KolideServerURL())

	elevated, err := currentprocess.IsElevated()
	if err != nil {
		runner.slogger.Log(context.TODO(), slog.LevelWarn,
			"failed to check if process is elevated, will assume process is privileged",
			"err", err,
		)
		elevated = true // fail loud: maybe succeed rather than never try
	}
	runner.elevated = elevated

	runner.currentUid, err = currentprocess.Uid()
	if err != nil {
		runner.slogger.Log(context.TODO(), slog.LevelWarn,
			"failed to get current process uid, will behave like system process if privileged",
			"elevated", elevated,
			"err", err,
		)
	}

	for _, opt := range opts {
		opt(runner)
	}

	runner.writeIconFiles()
	runner.writeDefaultMenuTemplateFile()
	runner.refreshMenu()

	// Initialize the update ticker
	runner.updateTicker = time.NewTicker(runner.updateInterval.Load())

	// Observe DesktopEnabled changes to know when to enable/disable process spawning
	runner.knapsack.RegisterChangeObserver(runner, keys.DesktopEnabled)
	// Observe DesktopUpdateInterval changes to adjust the update interval
	runner.knapsack.RegisterChangeObserver(runner, keys.DesktopUpdateInterval)
	// Observe DesktopGoMaxProcs changes to restart processes with new GOMAXPROCS limit
	runner.knapsack.RegisterChangeObserver(runner, keys.DesktopGoMaxProcs)
	// Observe KolideServerURL changes to update the hostname displayed in the debug menu
	runner.knapsack.RegisterChangeObserver(runner, keys.KolideServerURL)
	// Observe DeviceTrustRebrand changes to restart desktop processes with the matching icons
	runner.knapsack.RegisterChangeObserver(runner, keys.DeviceTrustRebrand)

	rs, err := runnerserver.New(runner.slogger, k, messenger)
	if err != nil {
		return nil, fmt.Errorf("creating desktop runner server: %w", err)
	}

	runner.runnerServer = rs

	if runtime.GOOS == "darwin" {
		runner.osVersion, err = osversion() //nolint:staticcheck // Ignore SA4023 on Windows/Linux; this only runs on darwin, where err is not always nil
		if err != nil {                     //nolint:staticcheck // Ignore SA4023 on Windows/Linux; this only runs on darwin, where err is not always nil
			runner.slogger.Log(context.TODO(), slog.LevelError,
				"getting os version",
				"err", err,
			)
		}
	}

	setInstance(runner)
	return runner, nil
}

// Execute immediately checks if the current console user has a desktop process running. If not, it will start a new one.
// Then repeats based on the executionInterval.
func (r *DesktopUsersProcessesRunner) Execute() error {
	gowrapper.Go(context.TODO(), r.slogger, func() {
		if err := r.runnerServer.Serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"running monitor server",
				"err", err,
			)
		}
	})

	// Write the localization file once at startup so it is available before
	// any desktop child process is spawned. Failures here are non-fatal --
	// child processes fall back to English when the file is missing.
	if err := r.writeLocalizationFile(); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelWarn,
			"failed to write initial localization file",
			"err", err,
		)
	}

	defer r.updateTicker.Stop()
	menuRefreshTicker := time.NewTicker(r.menuRefreshInterval)
	defer menuRefreshTicker.Stop()
	osUpdateCheckTicker := time.NewTicker(1 * time.Minute)
	defer osUpdateCheckTicker.Stop()

	for {
		// Check immediately on each iteration, avoiding the initial ticker delay
		if err := r.runConsoleUserDesktop(); err != nil {

			if errors.Is(err, NoExplorerProcessError{}) {
				r.slogger.Log(context.TODO(), slog.LevelDebug,
					"no explorer proc, user may not have desktop session",
					"err", err,
				)
			} else {
				r.slogger.Log(context.TODO(), slog.LevelError,
					"could not run console user desktop process",
					"err", err,
				)
			}
		}

		select {
		case <-r.updateTicker.C:
			continue
		case <-menuRefreshTicker.C:
			r.refreshMenu()
			continue
		case <-osUpdateCheckTicker.C:
			r.checkOsUpdate()
			continue
		case <-r.interrupt:
			r.slogger.Log(context.TODO(), slog.LevelDebug,
				"interrupt received, exiting desktop execute loop",
			)
			return nil
		}
	}
}

// Interrupt stops creating launcher desktop processes and kills any existing ones.
// It also signals the execute loop to exit, so new desktop processes cease to spawn.
func (r *DesktopUsersProcessesRunner) Interrupt(_ error) {
	// Only perform shutdown tasks on first call to interrupt -- no need to repeat on potential extra calls.
	if r.interrupted.Swap(true) {
		return
	}

	// Tell the execute loop to stop checking, and exit
	r.interrupt <- struct{}{}

	// The timeout for `Interrupt` is the desktop process interrupt timeout (r.interruptTimeout)
	// plus a small buffer for killing processes that couldn't be shut down gracefully during r.interuptTimeout.
	// This timeout for `Interrupt` should not be larger than rungroup.interruptTimeout.
	shutdownTimeout := min(r.interruptTimeout+3*time.Second, rungroup.InterruptTimeout)

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Kill any desktop processes that may exist
	r.killDesktopProcesses(ctx)

	if err := r.runnerServer.Shutdown(ctx); err != nil {
		r.slogger.Log(ctx, slog.LevelError,
			"shutting down monitor server",
			"err", err,
		)
	}

	r.slogger.Log(ctx, slog.LevelInfo,
		"desktop runner shutdown complete",
	)
}

func (r *DesktopUsersProcessesRunner) DetectPresence(reason string, interval time.Duration) (time.Duration, error) {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	if len(r.uidProcs) == 0 {
		return presencedetection.DetectionFailedDurationValue, errors.New("no desktop processes running")
	}

	var lastErr error

	for _, proc := range r.uidProcs {
		client := client.New(r.userServerAuthToken, proc.socketPath, client.WithTimeout(presencedetection.DetectionTimeout))

		durationSinceLastDetection, err := client.DetectPresence(reason, interval)
		if err != nil {
			lastErr = err
			continue
		}

		return durationSinceLastDetection, nil
	}

	return presencedetection.DetectionFailedDurationValue, fmt.Errorf("no desktop processes detected presence, last error: %w", lastErr)
}

func (r *DesktopUsersProcessesRunner) CreateSecureEnclaveKey(ctx context.Context, uid string) (*ecdsa.PublicKey, error) {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	if len(r.uidProcs) == 0 {
		return nil, errors.New("no desktop processes running")
	}

	proc, ok := r.uidProcs[uid]
	if !ok {
		return nil, fmt.Errorf("no desktop process for uid: %s", uid)
	}

	client := client.New(r.userServerAuthToken, proc.socketPath)
	keyBytes, err := client.CreateSecureEnclaveKey(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating secure enclave key: %w", err)
	}

	key, err := echelper.PublicB64DerToEcdsaKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("converting key bytes to ecdsa key: %w", err)
	}

	return key, nil
}

// VerifySecureEnclaveKey verifies that the public key exists in the secure enclave.
// Returns:
// true, nil if the key exists;
// false, nil if the key does not exist;
// false, error don't know if key exists because of some other error
func (r *DesktopUsersProcessesRunner) VerifySecureEnclaveKey(ctx context.Context, uid string, pubKey *ecdsa.PublicKey) (bool, error) {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	if len(r.uidProcs) == 0 {
		return false, errors.New("no desktop processes running")
	}

	proc, ok := r.uidProcs[uid]
	if !ok {
		return false, fmt.Errorf("no desktop process for uid: %s", uid)
	}

	client := client.New(r.userServerAuthToken, proc.socketPath)
	return client.VerifySecureEnclaveKey(ctx, pubKey)
}

// killDesktopProcesses kills any existing desktop processes
func (r *DesktopUsersProcessesRunner) killDesktopProcesses(ctx context.Context) {
	ctx, span := observability.StartSpan(ctx)
	defer span.End()

	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	wgDone := make(chan struct{})
	gowrapper.Go(context.TODO(), r.slogger, func() {
		defer close(wgDone)
		r.procsWg.Wait()
	})

	shutdownRequestCount := 0
	for uid, proc := range r.uidProcs {
		// unregistering client from runner server so server will not respond to its requests
		r.runnerServer.DeRegisterClient(uid)

		client := client.New(r.userServerAuthToken, proc.socketPath)
		if err := client.Shutdown(ctx); err != nil {
			r.slogger.Log(ctx, slog.LevelError,
				"sending shutdown command to user desktop process",
				"uid", uid,
				"pid", proc.Process.Pid,
				"path", proc.path,
				"err", err,
			)
			continue
		}
		shutdownRequestCount++
	}

	select {
	case <-wgDone:
		if shutdownRequestCount > 0 {
			r.slogger.Log(ctx, slog.LevelDebug,
				"successfully completed desktop process shutdown requests",
				"count", shutdownRequestCount,
			)
		}

		maps.Clear(r.uidProcs) //nolint:govet // fine not to inline this
		return
	case <-time.After(r.interruptTimeout):
		r.slogger.Log(ctx, slog.LevelInfo,
			"timeout waiting for desktop processes to exit, now killing",
		)

		for uid, processRecord := range r.uidProcs {
			if !r.processExists(processRecord) {
				continue
			}
			if err := processRecord.Process.Kill(); err != nil {
				r.slogger.Log(ctx, slog.LevelError,
					"killing desktop process",
					"uid", uid,
					"pid", processRecord.Process.Pid,
					"path", processRecord.path,
					"err", err,
				)
			}
		}
	}

	r.slogger.Log(ctx, slog.LevelInfo,
		"killed user desktop processes",
	)
}

// killDesktopProcess kills the existing desktop process for the given uid
func (r *DesktopUsersProcessesRunner) killDesktopProcess(ctx context.Context, uid string) error {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	proc, ok := r.uidProcs[uid]
	if !ok {
		return fmt.Errorf("could not find desktop proc for uid %s, cannot kill process", uid)
	}

	// unregistering client from runner server so server will not respond to its requests
	r.runnerServer.DeRegisterClient(uid)

	client := client.New(r.userServerAuthToken, proc.socketPath)
	err := client.Shutdown(ctx)
	if err == nil {
		r.slogger.Log(ctx, slog.LevelInfo,
			"shut down user desktop process",
			"uid", uid,
		)
		delete(r.uidProcs, uid)
		return nil
	}

	// We didn't successfully send a shutdown request -- check to see if it's because
	// the process is already gone.
	if !r.processExists(proc) {
		delete(r.uidProcs, uid)
		return nil
	}

	r.slogger.Log(ctx, slog.LevelWarn,
		"failed to send shutdown command to user desktop process, killing process instead",
		"uid", uid,
		"pid", proc.Process.Pid,
		"path", proc.path,
		"err", err,
	)

	if err := proc.Process.Kill(); err != nil {
		return fmt.Errorf("could not kill desktop process for uid %s with pid %d: %w", uid, proc.Process.Pid, err)
	}

	// Successfully killed process
	r.slogger.Log(ctx, slog.LevelInfo,
		"killed user desktop process",
		"uid", uid,
	)
	delete(r.uidProcs, uid)
	return nil
}

func (r *DesktopUsersProcessesRunner) SendNotification(n notify.Notification) error {
	if r.knapsack.InModernStandby() {
		r.slogger.Log(context.TODO(), slog.LevelDebug,
			"modern standby detected, skipping notification send",
		)
		return errors.New("modern standby detected, skipping notification send")
	}

	if !r.knapsack.DesktopEnabled() {
		return errors.New("desktop is not enabled, cannot send notification")
	}

	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	if len(r.uidProcs) == 0 {
		return errors.New("cannot send notification, no child desktop processes")
	}

	atLeastOneSuccess := false
	errs := make([]error, 0)
	for uid, proc := range r.uidProcs {
		client := client.New(r.userServerAuthToken, proc.socketPath)
		if err := client.Notify(n); err != nil {
			errs = append(errs, err)
			continue
		}

		r.slogger.Log(context.TODO(), slog.LevelDebug,
			"sent notification",
			"uid", uid,
		)
		atLeastOneSuccess = true
	}

	// We just need to be able to notify one user successfully.
	if atLeastOneSuccess {
		return nil
	}

	return fmt.Errorf("errors sending notifications: %+v", errs)
}

// Update handles control server updates for the desktop-menu subsystem
func (r *DesktopUsersProcessesRunner) Update(data io.Reader) error {
	if data == nil {
		return errors.New("data is nil")
	}

	// Replace the menu template file
	dataBytes, err := io.ReadAll(data)
	if err != nil {
		return fmt.Errorf("error reading control data: %w", err)
	}
	if err := r.writeSharedFile(r.menuTemplatePath(), dataBytes); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelWarn,
			"menu template file did not exist, could not create it",
			"err", err,
		)
	}

	// Regardless, we will write the menu data out to a file that can be grabbed by
	// any desktop user processes, either when they refresh, or when they are spawned.
	r.refreshMenu()

	return nil
}

// Ping handles notifications from the control service that a subscribed
// subsystem (e.g. localizations) has been updated. Refreshing the menu
// re-writes the shared localization file so desktop child processes pick up
// the new translations on their next read, and refreshes any localized menu
// strings so they reflect the new locale as well.
//
// We deliberately do not restart the desktop process here. Most localized
// strings (menu items, and notification labels on Windows/Linux) are read
// fresh and update live via the menu refresh. The one exception is the macOS
// notification "Learn More" label, which is baked into the registered
// notification category at listener startup and so only picks up a new locale
// after the desktop process restarts. Since that label changes very rarely and
// restarting is disruptive (drops the menu bar item, notification listener, and
// presence sessions), we leave it to update on the next natural desktop
// process restart rather than forcing one on every update.
func (r *DesktopUsersProcessesRunner) Ping() {
	r.refreshMenu()
}

func (r *DesktopUsersProcessesRunner) FlagsChanged(ctx context.Context, flagKeys ...keys.FlagKey) {
	ctx, span := observability.StartSpan(ctx)
	defer span.End()

	// Handle KolideServerURL changes -- update the hostname displayed in the debug menu
	if keys.Contains(flagKeys, keys.KolideServerURL) {
		newValue := r.knapsack.KolideServerURL()
		if oldValue, _ := r.kolideServerURL.Swap(newValue).(string); oldValue != newValue {
			r.refreshMenu()
		}
	}

	// Handle DesktopUpdateInterval changes
	if keys.Contains(flagKeys, keys.DesktopUpdateInterval) {
		r.updateIntervalChanged(ctx, r.knapsack.DesktopUpdateInterval())
	}

	// Next, check all flags that might require restarting the desktop processes
	// if their values changed.
	shouldRestart := false

	// If the DT rebrand flag has changed, we have to restart the desktop processes
	// so they display the correct icons.
	if keys.Contains(flagKeys, keys.DeviceTrustRebrand) {
		newValue := r.knapsack.DeviceTrustRebrand()
		if oldValue := r.deviceTrustRebrand.Swap(newValue); oldValue != newValue {
			r.slogger.Log(ctx, slog.LevelInfo,
				"device trust rebrand changed by control server, restarting desktop processes",
				"new_device_trust_rebrand", newValue,
				"old_device_trust_rebrand", oldValue,
			)
			shouldRestart = true
		}
	}

	// If the GOMAXPROCS desktop value has changed, we have to restart the processes
	// for the new GOMAXPROCS value to apply.
	if keys.Contains(flagKeys, keys.DesktopGoMaxProcs) {
		newValue := int64(r.knapsack.DesktopGoMaxProcs())
		if oldValue := r.desktopGoMaxProcs.Swap(newValue); oldValue != newValue {
			r.slogger.Log(ctx, slog.LevelInfo,
				"desktop go max procs changed by control server, restarting desktop processes",
				"new_value", newValue,
				"old_value", oldValue,
			)
			shouldRestart = true
		}
	}

	// If DesktopEnabled has changed, then we MIGHT need to restart existing processes.
	// If DesktopEnabled has changed from false to true, then we can call the "show"
	// server endpoint without restarting the processes. It's not possible to "hide",
	// however, so if DesktopEnabled has changed from true to false, we instead have to kill
	// the existing processes so they respawn in "silent" mode.
	desktopEnabledChanged := false
	if keys.Contains(flagKeys, keys.DesktopEnabled) {
		desktopEnabled := r.knapsack.DesktopEnabled()
		if oldValue := r.desktopEnabled.Swap(desktopEnabled); oldValue != desktopEnabled {
			desktopEnabledChanged = true
			r.slogger.Log(ctx, slog.LevelDebug,
				"desktop enabled set by control server",
				"new_desktop_enabled", desktopEnabled,
				"old_desktop_enabled", oldValue,
			)
			if !desktopEnabled {
				// Need to hide the menu, have to kill existing processes.
				shouldRestart = true
			}
		}
	}

	// Handle all required restarts
	if shouldRestart {
		// Processes will automatically restart on the next update interval
		r.killDesktopProcesses(ctx)
		return
	}

	if !desktopEnabledChanged {
		return
	}

	// DesktopEnabled() has just changed to true --
	// tell any running desktop user processes that they should show the menu
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()
	for uid, proc := range r.uidProcs {
		client := client.New(r.userServerAuthToken, proc.socketPath)
		if err := client.ShowDesktop(); err != nil {
			r.slogger.Log(ctx, slog.LevelError,
				"sending refresh command to user desktop process after DesktopEnabled flag change",
				"uid", uid,
				"pid", proc.Process.Pid,
				"path", proc.socketPath,
				"err", err,
			)
		}
	}
}

func (r *DesktopUsersProcessesRunner) updateIntervalChanged(ctx context.Context, newInterval time.Duration) {
	ctx, span := observability.StartSpan(ctx)
	defer span.End()

	currentUpdateInterval := r.updateInterval.Load()
	if newInterval == currentUpdateInterval {
		return
	}

	if newInterval < currentUpdateInterval {
		r.slogger.Log(ctx, slog.LevelDebug,
			"accelerating desktop update interval",
			"new_interval", newInterval.String(),
			"old_interval", currentUpdateInterval.String(),
		)
	} else {
		r.slogger.Log(ctx, slog.LevelDebug,
			"resetting desktop update interval after acceleration",
			"new_interval", newInterval.String(),
			"old_interval", currentUpdateInterval.String(),
		)
	}

	// Update the interval atomically and reset the ticker
	r.updateInterval.Store(newInterval)
	r.updateTicker.Reset(newInterval)
}

// writeSharedFile writes data to a shared file for user processes to access
func (r *DesktopUsersProcessesRunner) writeSharedFile(path string, data []byte) error {
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("creating file: %w", err)
	}

	if err := os.Chmod(path, 0644); err != nil {
		return fmt.Errorf("os.Chmod: %w", err)
	}

	defer file.Close()
	_, err = file.Write(data)
	if err != nil {
		return fmt.Errorf("writing file: %w", err)
	}

	return nil
}

// refreshMenu updates the menu file and tells desktop processes to refresh their menus
func (r *DesktopUsersProcessesRunner) refreshMenu() {
	if err := r.generateMenuFile(); err != nil {
		if r.knapsack.DebugServerData() {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"failed to generate menu file",
				"err", err,
			)
		}
	}

	// Defensively re-write the localization file alongside the menu so the
	// shared file stays in sync with the latest translations even if the
	// localizations subsystem update was missed.
	if err := r.writeLocalizationFile(); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelWarn,
			"failed to write localization file during menu refresh",
			"err", err,
		)
	}

	if r.knapsack.InModernStandby() {
		r.slogger.Log(context.TODO(), slog.LevelDebug,
			"modern standby detected, skipping menu refresh",
		)
		return
	}

	// Tell any running desktop user processes that they should refresh the latest menu data
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()
	for uid, proc := range r.uidProcs {
		client := client.New(r.userServerAuthToken, proc.socketPath)
		if err := client.Refresh(); err != nil {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"sending refresh command to user desktop process",
				"uid", uid,
				"pid", proc.Process.Pid,
				"path", proc.path,
				"err", err,
			)
		}
	}
}

// generateMenuFile generates and writes menu data to a shared file
func (r *DesktopUsersProcessesRunner) generateMenuFile() error {
	// First generate fresh template data to use for parsing
	v := version.Version()

	info, err := os.Stat(r.menuTemplatePath())
	if err != nil {
		return fmt.Errorf("failed to stat menu template file: %w", err)
	}

	td := &menu.TemplateData{
		menu.LauncherVersion:    v.Version,
		menu.LauncherRevision:   v.Revision,
		menu.GoVersion:          v.GoVersion,
		menu.ServerHostname:     r.knapsack.KolideServerURL(),
		menu.LastMenuUpdateTime: info.ModTime().Unix(),
		menu.MenuVersion:        menu.CurrentMenuVersion,
	}

	menuTemplateFileBytes, err := os.ReadFile(r.menuTemplatePath())
	if err != nil {
		return fmt.Errorf("failed to read menu template file: %w", err)
	}

	// Convert the raw JSON to a string and feed it to the parser for template expansion
	parser := menu.NewTemplateParser(td, r.knapsack.LocalizationData())
	parsedMenuDataStr, err := parser.Parse(string(menuTemplateFileBytes))
	if err != nil {
		return fmt.Errorf("failed to parse menu data: %w", err)
	}

	// Convert the parsed string back to bytes, which can now be decoded per usual
	parsedMenuDataBytes := []byte(parsedMenuDataStr)

	// Write the menu data out to a file that can be grabbed by
	// any desktop user processes, either when they refresh, or when they are spawned.
	if err := r.writeSharedFile(r.menuPath(), parsedMenuDataBytes); err != nil {
		return err
	}

	menuChanges, err := r.cachedMenuData.recordMenuUpdates(parsedMenuDataBytes)
	if err != nil {
		r.slogger.Log(context.TODO(), slog.LevelWarn,
			"error recording updates to cached menu items",
			"err", err,
		)
	}

	if len(menuChanges) > 0 {
		r.slogger.Log(context.TODO(), slog.LevelInfo,
			"detected changes to menu bar items",
			"changes", menuChanges,
		)
	}

	return nil
}

// writeDefaultMenuTemplateFile will create the menu template file, if it does not already exist
func (r *DesktopUsersProcessesRunner) writeDefaultMenuTemplateFile() {
	menuTemplatePath := r.menuTemplatePath()
	_, err := os.Stat(menuTemplatePath)

	if os.IsNotExist(err) {
		if err := r.writeSharedFile(menuTemplatePath, menu.InitialMenu); err != nil {
			r.slogger.Log(context.TODO(), slog.LevelWarn,
				"menu template file did not exist, could not create it",
				"err", err,
			)
		}
	} else if err != nil {
		r.slogger.Log(context.TODO(), slog.LevelError,
			"could not check if menu template file exists",
			"err", err,
		)
	}
}

// isCurrentUser reports whether uid is the user this process runs as. Windows UIDs
// are fully qualified names, hence the case insensitive check.
func (r *DesktopUsersProcessesRunner) isCurrentUser(uid string) bool {
	return strings.EqualFold(uid, r.currentUid)
}

// Fans out over all users on this device. We can spawn a launcher desktop subprocess
// for console users if required and we have permission. At minimum, we check for ourselves.
func (r *DesktopUsersProcessesRunner) runConsoleUserDesktop() error {
	if r.knapsack.InModernStandby() {
		r.slogger.Log(context.TODO(), slog.LevelDebug,
			"modern standby detected, skipping desktop process spawning and health checks",
		)
		return nil
	}

	// We use a slightly longer timeout here in case we've just booted up
	// and are waiting for dependent services to start before we start up
	// the desktop process.
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	var consoleUsers []string

	// Querying console users on Windows requires privilege, other platforms
	// use session information to establish process configuration even when ran
	// unprivileged
	if runtime.GOOS == "windows" && !r.elevated {
		consoleUsers = []string{r.currentUid}
	} else {
		var err error
		if consoleUsers, err = consoleuser.CurrentUids(ctx); err != nil {
			return fmt.Errorf("getting console users: %w", err)
		}
	}

	for _, uid := range consoleUsers {
		if r.userHasDesktopProcess(uid) {
			continue
		}

		// Only a privileged process can start a process for somebody else.
		if !r.isCurrentUser(uid) && !r.elevated {
			continue
		}

		// Check to see if necessary dependencies are running on macOS before we spawn the desktop process.
		// This will block for up to 30 seconds, at which point we proceed with trying to spawn anyway.
		r.waitForReadyToSpawnDesktopState(ctx, uid)

		// we've decided to spawn a new desktop user process for this user
		if err := r.spawnForUser(ctx, uid); err != nil {
			return fmt.Errorf("spawning new desktop user process for %s: %w", uid, err)
		}
	}

	return nil
}

func (r *DesktopUsersProcessesRunner) spawnForUser(ctx context.Context, uid string) error {
	ctx, span := observability.StartSpan(ctx, "uid", uid)
	defer span.End()

	// make sure any existing user desktop processes stop being
	// recognized by the runner server
	r.runnerServer.DeRegisterClient(uid)

	socketPath, err := r.setupSocketPath(uid)
	if err != nil {
		observability.SetError(span, fmt.Errorf("getting socket path: %w", err))
		return fmt.Errorf("getting socket path: %w", err)
	}

	cmd, err := r.desktopCommand(uid, socketPath, r.menuPath())
	if err != nil {
		observability.SetError(span, fmt.Errorf("creating desktop command: %w", err))
		return fmt.Errorf("creating desktop command: %w", err)
	}

	if err := r.runAsUser(ctx, uid, cmd); err != nil {
		observability.SetError(span, fmt.Errorf("running desktop command as user: %w", err))
		return fmt.Errorf("running desktop command as user: %w", err)
	}
	// Extra nil check to ensure we can access cmd.Process.Pid safely later
	if cmd.Process == nil {
		observability.SetError(span, fmt.Errorf("starting desktop command: %w", err))
		return fmt.Errorf("starting desktop command: %w", err)
	}

	span.AddEvent("command_started")

	r.waitOnProcessAsync(uid, cmd.Process)

	client := client.New(r.userServerAuthToken, socketPath)

	pingFunc := client.Ping

	// if the desktop is enabled, we want to show the desktop
	// just perform this instead of ping to verify the desktop is running
	// and show it right away
	if r.knapsack.DesktopEnabled() {
		pingFunc = client.ShowDesktop
	}

	// If the process isn't responsive after 10 seconds, kill it and return an error
	if err := backoff.WaitFor(pingFunc, 10*time.Second, 1*time.Second); err != nil {
		observability.SetError(span, fmt.Errorf("pinging user desktop server after startup: pid %d: %w", cmd.Process.Pid, err))

		// unregister proc from desktop server so server will not respond to its requests
		r.runnerServer.DeRegisterClient(uid)

		// Try to kill the process. It may already be gone, in which case Process.Kill() will return an error --
		// we can ignore those.
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) && err.Error() != "invalid argument" {
			return fmt.Errorf("killing user desktop process after startup failed: %w", err)
		}

		return fmt.Errorf("user desktop server not responsive to ping after startup: pid %d: %w", cmd.Process.Pid, err)
	}

	r.slogger.Log(ctx, slog.LevelDebug,
		"desktop process started",
		"uid", uid,
		"pid", cmd.Process.Pid,
	)

	span.AddEvent("desktop_started")

	if err := r.addProcessTrackingRecordForUser(uid, socketPath, cmd.Process); err != nil {
		observability.SetError(span, fmt.Errorf("adding process to internal tracking state: %w", err))
		return fmt.Errorf("adding process to internal tracking state: %w", err)
	}

	return nil
}

// addProcessTrackingRecordForUser adds process information to the internal tracking state
func (r *DesktopUsersProcessesRunner) addProcessTrackingRecordForUser(uid string, socketPath string, osProcess *os.Process) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()

	psutilProc, err := process.NewProcessWithContext(ctx, int32(osProcess.Pid))
	if err != nil {
		return fmt.Errorf("creating process record: %w", err)
	}

	path, err := psutilProc.ExeWithContext(ctx)
	if err != nil {
		return fmt.Errorf("getting process path: %w", err)
	}

	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	r.uidProcs[uid] = processRecord{
		Process:    osProcess,
		StartTime:  time.Now().UTC(),
		path:       path,
		socketPath: socketPath,
	}

	return nil
}

// waitForProcess adds 1 to DesktopUserProcessRunner.procsWg and runs a goroutine to wait on the process to exit.
// The go routine will decrement DesktopUserProcessRunner.procsWg when it exits. This is necessary because if
// the process dies and we do not wait for it, it will live as a zombie and not get cleaned up by the parent.
// The wait group is needed to prevent races.
func (r *DesktopUsersProcessesRunner) waitOnProcessAsync(uid string, proc *os.Process) {
	r.procsWg.Add(1)
	gowrapper.Go(context.TODO(), r.slogger.With("uid", uid, "pid", proc.Pid), func() {
		defer r.procsWg.Done()
		// waiting here gives the parent a chance to clean up
		state, err := proc.Wait()
		if err != nil {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"desktop process died",
				"uid", uid,
				"pid", proc.Pid,
				"err", err,
				"state", state,
			)
		}
	})
}

func (r *DesktopUsersProcessesRunner) userHasDesktopProcess(uid string) bool {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	// have no record of process
	proc, ok := r.uidProcs[uid]
	if !ok {
		return false
	}

	// have a record of process, but it died for some reason, log it
	if !r.processExists(proc) {
		r.slogger.Log(context.TODO(), slog.LevelInfo,
			"found existing desktop process dead for console user",
			"pid", proc.Process.Pid,
			"process_path", proc.path,
			"uid", uid,
		)

		return false
	}

	if _, err := os.Stat(proc.socketPath); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelDebug,
			"error stating desktop process socket path",
			"uid", uid,
			"socket_path", proc.socketPath,
			"err", err,
		)

		if err := proc.Process.Kill(); err != nil {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"error killing desktop process after socket path does not exist",
				"uid", uid,
				"pid", proc.Process.Pid,
				"err", err,
			)
		}

		delete(r.uidProcs, uid)

		return false
	}

	proc.LastHealthCheck = time.Now().UTC()
	r.uidProcs[uid] = proc

	// have running process
	return true
}

func (r *DesktopUsersProcessesRunner) processExists(processRecord processRecord) bool {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*2)
	defer cancel()

	// the call to process.NewProcessWithContext ensures process exists
	proc, err := process.NewProcessWithContext(ctx, int32(processRecord.Process.Pid))
	if err != nil {
		r.slogger.Log(ctx, slog.LevelInfo,
			"error checking existing desktop process",
			"pid", processRecord.Process.Pid,
			"process_path", processRecord.path,
			"err", err,
		)
		return false
	}

	path, err := proc.ExeWithContext(ctx)
	if err != nil || path != processRecord.path {
		r.slogger.Log(ctx, slog.LevelInfo,
			"error or path mismatch checking existing desktop process path",
			"pid", processRecord.Process.Pid,
			"process_record_path", processRecord.path,
			"err", err,
			"found_path", path,
		)
		return false
	}

	return true
}

// setupSocketPath returns standard pipe path for windows.
// On posix systems, it creates a directory and changes owner to the user,
// deletes any existing desktop sockets in the directory,
// then provides a path to the socket in that folder.
func (r *DesktopUsersProcessesRunner) setupSocketPath(uid string) (string, error) {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`\\.\pipe\kolide_desktop_%s`, ulid.New()), nil
	}

	userFolderPath := filepath.Join(r.usersFilesRoot, fmt.Sprintf("desktop_%s", uid))
	if err := os.MkdirAll(userFolderPath, 0700); err != nil {
		return "", fmt.Errorf("creating user folder: %w", err)
	}

	uidInt, err := strconv.Atoi(uid)
	if err != nil {
		return "", fmt.Errorf("converting uid to int: %w", err)
	}

	if err := os.Chown(userFolderPath, uidInt, -1); err != nil {
		return "", fmt.Errorf("chowning user folder: %w", err)
	}

	if err := removeFilesWithPrefix(userFolderPath, nonWindowsDesktopSocketPrefix); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelInfo,
			"removing existing desktop sockets for user",
			"uid", uid,
			"err", err,
		)
	}

	// using random 4 digit number instead of ulid to keep name short so we don't
	// exceed char limit
	path := filepath.Join(userFolderPath, fmt.Sprintf("%s_%d", nonWindowsDesktopSocketPrefix, rand.Intn(10000)))
	const maxSocketLength = 103
	if len(path) > maxSocketLength {
		return "", fmt.Errorf("socket path %s (length %d) is too long, max is %d", path, len(path), maxSocketLength)
	}

	return path, nil
}

// menuPath returns the path to the menu file
func (r *DesktopUsersProcessesRunner) menuPath() string {
	return filepath.Join(r.usersFilesRoot, "menu.json")
}

// menuTemplatePath returns the path to the menu template file
func (r *DesktopUsersProcessesRunner) menuTemplatePath() string {
	return filepath.Join(r.usersFilesRoot, "menu_template.json")
}

// localizationPath returns the path to the localization data file shared
// with the desktop child processes.
func (r *DesktopUsersProcessesRunner) localizationPath() string {
	return filepath.Join(r.usersFilesRoot, "localization.json")
}

// writeLocalizationFile serializes the current LocalizationData from the
// knapsack and writes it to the shared file consumed by desktop child processes.
func (r *DesktopUsersProcessesRunner) writeLocalizationFile() error {
	data, err := json.Marshal(r.knapsack.LocalizationData())
	if err != nil {
		return fmt.Errorf("marshalling localization data: %w", err)
	}
	if err := r.writeSharedFile(r.localizationPath(), data); err != nil {
		return fmt.Errorf("writing localization file: %w", err)
	}
	return nil
}

// desktopCommand invokes the launcher desktop executable with configuration
// to interface with this process over a socket and URL
func (r *DesktopUsersProcessesRunner) desktopCommand(uid, socketPath, menuPath string) (*allowedcmd.TracedCmd, error) {
	// desktop subcommand runs the more limited desktop launcher
	cmd, err := allowedcmd.Launcher.Cmd(context.TODO(), "desktop")
	if err != nil {
		return nil, fmt.Errorf("creating launcher desktop command: %w", err)
	}

	// Carve-out for tests: allow for overriding executable path
	if r.executablePath != "" {
		cmd.Path = r.executablePath
		// cmd.Args[0] will also always be the executable path, but we do the length check just in case.
		if len(cmd.Args) >= 1 {
			cmd.Args[0] = r.executablePath
		}
	}

	cmd.Env = []string{
		// When we set cmd.Env (as we're doing here/below), cmd will no longer include the default cmd.Environ()
		// when running the command. We need PATH (e.g. to be able to look up powershell and xdg-open) in the
		// desktop process, so we set it explicitly here.
		fmt.Sprintf("PATH=%s", os.Getenv("PATH")),
		// without passing the temp var, the desktop icon will not appear on windows and emit the error:
		// unable to write icon data to temp file: open C:\\windows\\systray_temp_icon_...: Access is denied
		fmt.Sprintf("TEMP=%s", os.Getenv("TEMP")),
		fmt.Sprintf("USER_SERVER_AUTH_TOKEN=%s", r.userServerAuthToken),
		fmt.Sprintf("USER_SERVER_SOCKET_PATH=%s", socketPath),
		fmt.Sprintf("ICON_PATH=%s", r.iconFileLocation(false)),
		fmt.Sprintf("DEVICE_TRUST_ICON_PATH=%s", r.iconFileLocation(true)),
		fmt.Sprintf("MENU_PATH=%s", menuPath),
		fmt.Sprintf("LOCALIZATION_PATH=%s", r.localizationPath()),
		fmt.Sprintf("PPID=%d", os.Getpid()),
		fmt.Sprintf("RUNNER_SERVER_URL=%s", r.runnerServer.Url()),
		fmt.Sprintf("RUNNER_SERVER_AUTH_TOKEN=%s", r.runnerServer.RegisterClient(uid)),
		fmt.Sprintf("DEBUG=%v", r.knapsack.Debug()),
		// needed for windows to find various allowed commands
		fmt.Sprintf("WINDIR=%s", os.Getenv("WINDIR")),
		// pass the desktop enabled flag so if it's already enabled, we show desktop immeadiately
		fmt.Sprintf("DESKTOP_ENABLED=%v", r.knapsack.DesktopEnabled()),
		fmt.Sprintf("DEVICE_TRUST_REBRAND=%v", r.knapsack.DeviceTrustRebrand()),
		// Set GOMAXPROCS for the desktop subprocess (Go respects this natively).
		// This overrides the GOMAXPROCS value set by allowedcmd.
		fmt.Sprintf("GOMAXPROCS=%d", r.knapsack.DesktopGoMaxProcs()),
		"LAUNCHER_SKIP_UPDATES=true", // run the _exact_ binary that we run and dodge cross-version incompatibility
	}

	stdErr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("getting stderr pipe: %w", err)
	}

	stdOut, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("getting stdout pipe: %w", err)
	}

	gowrapper.Go(context.TODO(), r.slogger, func() {
		r.processLogs(uid, stdErr, stdOut)
	})

	return cmd, nil
}

// processLogs scans logs from the desktop process stdout/stderr, logs them,
// and examines them to see if any action should be taken in response.
func (r *DesktopUsersProcessesRunner) processLogs(uid string, stdErr io.ReadCloser, stdOut io.ReadCloser) {
	combined := io.MultiReader(stdErr, stdOut)
	scanner := bufio.NewScanner(combined)

	slogger := r.slogger.With("uid", uid, "subprocess", "desktop")

	for scanner.Scan() {
		logLine := scanner.Text()

		// First, log the incoming log.
		log.LogRawLogRecord(context.TODO(), []byte(logLine), slogger)

		// Now, check log to see if we need to restart systray.
		// Only perform the restart if the feature flag is enabled.
		if !r.knapsack.SystrayRestartEnabled() {
			continue
		}

		// We don't want to perform restarts when in modern standby.
		if r.knapsack.InModernStandby() {
			continue
		}

		// Check to see if the log line contains systrayNeedsRestartErr.
		// systray is not able to self-recover from the systrayNeedsRestartErr,
		// so if we see it even once, we should take action.
		if !logIndicatesSystrayNeedsRestart(logLine) {
			continue
		}

		// We know that systray needs to restart, which means we need to kill this desktop
		// process in order to restart it fully. However, this process is still starting up --
		// we may not have a record for it yet in r.uidProcs. We want to delay slightly before
		// attempting to kill the process. We usually see the process show up in under a second
		// after we detect that systray needs a restart, so delaying five seconds should be sufficient.
		time.Sleep(5 * time.Second)

		r.slogger.Log(context.TODO(), slog.LevelInfo,
			"noticed systray error -- shutting down and restarting desktop processes",
			"systray_log", logLine,
			"uid", uid,
		)

		// We want to perform some retries if we can't kill the process -- we aren't likely to get
		// another log indicating that systray needs to restart, so we really want to fix this now.
		// The call to `Shutdown` has a 30-second timeout, so we have a 35-second retry interval.
		if err := backoff.WaitFor(func() error {
			if err := r.killDesktopProcess(context.Background(), uid); err != nil {
				r.slogger.Log(context.TODO(), slog.LevelWarn,
					"could not kill desktop process, will retry",
					"err", err,
					"uid", uid,
				)
			}

			return nil
		}, 3*time.Minute, 35*time.Second); err != nil {
			r.slogger.Log(context.TODO(), slog.LevelError,
				"could not kill desktop process after detecting systray initialization error",
				"err", err,
				"uid", uid,
			)
			// Keep processing logs, since we couldn't kill the process
			continue
		}

		// Successfully killed desktop process -- no need to keep processing logs.
		break
	}

	r.slogger.Log(context.TODO(), slog.LevelDebug,
		"ending log processing for desktop process",
		"uid", uid,
	)
}

func (r *DesktopUsersProcessesRunner) writeIconFiles() {
	r.writeIconFile(r.iconFileLocation(false), assets.MenubarDefaultLightmodeIco)
	r.writeIconFile(r.iconFileLocation(true), deviceTrustIconData())
}

// writeIconFile overwrites differing files so that updated icons take effect after a launcher upgrade.
func (r *DesktopUsersProcessesRunner) writeIconFile(path string, data []byte) {
	existing, err := os.ReadFile(path)
	if err == nil && bytes.Equal(existing, data) {
		return
	}
	if err != nil && !os.IsNotExist(err) {
		r.slogger.Log(context.TODO(), slog.LevelWarn,
			"could not read existing icon file, will overwrite it",
			"path", path,
			"err", err,
		)
	}

	if err := os.WriteFile(path, data, 0644); err != nil {
		r.slogger.Log(context.TODO(), slog.LevelError,
			"could not write icon file",
			"path", path,
			"err", err,
		)
	}
}

func deviceTrustIconData() []byte {
	if runtime.GOOS == "windows" {
		return assets.DeviceTrustIco
	}
	return assets.DeviceTrustPng
}

func iconFilename(deviceTrustRebrand bool) string {
	name := "kolide"
	if deviceTrustRebrand {
		name = "device-trust"
	}

	if runtime.GOOS == "windows" {
		return name + ".ico"
	}
	return name + ".png"
}

func (r *DesktopUsersProcessesRunner) iconFileLocation(deviceTrustRebrand bool) string {
	return filepath.Join(r.usersFilesRoot, iconFilename(deviceTrustRebrand))
}

func removeFilesWithPrefix(folderPath, prefix string) error {
	return filepath.WalkDir(folderPath, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() {
			return nil
		}

		if !strings.HasPrefix(d.Name(), prefix) {
			return nil
		}

		// not dir, has prefix
		return os.Remove(path)
	})
}

func (r *DesktopUsersProcessesRunner) checkOsUpdate() {
	// on darwin, sometimes the desktop disappears after an OS update
	// eventhough the process is still there, so lets restart desktop
	// via killing the process and letting the runner restart it
	if runtime.GOOS != "darwin" {
		return
	}

	currentOsVersion, err := osversion() //nolint:staticcheck // Ignore SA4023 on Windows/Linux; this only runs on darwin, where err is not always nil
	if err != nil {                      //nolint:staticcheck // Ignore SA4023 on Windows/Linux; this only runs on darwin, where err is not always nil
		r.slogger.Log(context.TODO(), slog.LevelError,
			"getting os version",
			"err", err,
		)
		return
	}

	if currentOsVersion != r.osVersion {
		r.slogger.Log(context.TODO(), slog.LevelInfo,
			"os version changed, restarting desktop",
			"old", r.osVersion,
			"new", currentOsVersion,
		)
		r.osVersion = currentOsVersion
		r.killDesktopProcesses(context.Background())
	}
}

// RequestProfile implements types.DesktopRunner
func (r *DesktopUsersProcessesRunner) RequestProfile(ctx context.Context, profileType string) ([]string, error) {
	r.uidProcsLock.Lock()
	defer r.uidProcsLock.Unlock()

	if len(r.uidProcs) == 0 {
		// No desktop processes running, this is not an error
		return nil, nil
	}

	var profilePaths []string
	var errs []error

	for uid, proc := range r.uidProcs {
		client := client.New(r.userServerAuthToken, proc.socketPath, client.WithTimeout(30*time.Second))

		profilePath, err := client.RequestProfile(ctx, profileType)
		if err != nil {
			r.slogger.Log(ctx, slog.LevelWarn,
				"failed to request profile from desktop process",
				"uid", uid,
				"pid", proc.Process.Pid,
				"profile_type", profileType,
				"err", err,
			)
			errs = append(errs, fmt.Errorf("desktop process %s: %w", uid, err))
			continue
		}

		r.slogger.Log(ctx, slog.LevelDebug,
			"successfully requested profile from desktop process",
			"uid", uid,
			"profile_type", profileType,
			"file_path", profilePath,
		)

		profilePaths = append(profilePaths, profilePath)
	}

	// Return successfully collected profiles even if some failed
	if len(profilePaths) > 0 {
		if len(errs) > 0 {
			r.slogger.Log(ctx, slog.LevelInfo,
				"collected profiles with some failures",
				"successful_count", len(profilePaths),
				"failed_count", len(errs),
			)
		}
		return profilePaths, nil
	}

	// All requests failed
	if len(errs) > 0 {
		return nil, fmt.Errorf("all profile requests failed: %v", errs)
	}

	return nil, nil
}

// SetDesktopRunner implements types.DesktopRunner (no-op since this is the runner itself)
func (r *DesktopUsersProcessesRunner) SetDesktopRunner(runner types.DesktopRunner) {
	// No-op: this method is only used by the knapsack to store the runner reference
}
