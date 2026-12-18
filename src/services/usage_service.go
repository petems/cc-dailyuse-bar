package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"cc-dailyuse-bar/src/lib"
	"cc-dailyuse-bar/src/models"
)

const maxLoggedOutputLength = 128

var errCCUsageUnavailable = errors.New("ccusage is not available")

const (
	// resetCheckInterval is how often the daily reset monitor checks for a
	// day rollover.
	resetCheckInterval = 1 * time.Minute

	// defaultCallbackDrainTimeout bounds how long Stop*/StartPolling wait for
	// an in-flight state callback to finish. It is bounded rather than
	// open-ended because the tray's onExit runs on the macOS main thread,
	// while the tray callback dispatches to that same thread synchronously
	// (systray's performSelectorOnMainThread waitUntilDone:YES). An unbounded
	// wait there would deadlock shutdown.
	defaultCallbackDrainTimeout = 2 * time.Second
)

// tickerFactory returns a tick channel and a stop function. Real code uses
// time.NewTicker; tests inject a manually driven channel.
type tickerFactory func(d time.Duration) (<-chan time.Time, func())

func realTicker(d time.Duration) (<-chan time.Time, func()) {
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// StateCallback receives the state from a polling tick or daily reset, along
// with the error from that same update (nil on success). The tray uses the
// error to show ccusage's stderr instead of a generic "unavailable".
type StateCallback func(*models.UsageState, error)

// UsageService implements Claude Code usage tracking via ccusage integration
type UsageService struct {
	lastQuery      time.Time
	state          *models.UsageState
	lastErr        error // wrapped error for cached failure state; nil after a successful refresh
	logger         *lib.Logger
	stopPollTicker func() // stops the active polling ticker; nil when not polling
	pollStopChan   chan struct{}
	resetStopChan  chan struct{}
	updateCallback StateCallback
	// deliverSlot (capacity 1) is held while a state callback runs. Loops
	// re-check their stop channel after acquiring it, and Stop*/StartPolling
	// acquire it after closing that channel, so once a stop returns no retired
	// loop can start a new callback and any callback already running has
	// finished (or the bounded drain timed out).
	deliverSlot          chan struct{}
	callbackDrainTimeout time.Duration
	// Seams for deterministic tests; set by NewUsageService.
	newTicker       tickerFactory
	now             func() time.Time
	pollRefresh     func(maxRetries int) (*models.UsageState, error)
	ccusagePath     string
	cacheWindow     time.Duration
	mutex           sync.RWMutex // Protect shared state access
	cmdTimeout      time.Duration
	yellowThreshold float64
	redThreshold    float64
	fallbackLogOnce sync.Once
	// reportMode is the detected ccusage report command and reportKey the
	// install it was detected for (see reportCacheKey). Guarded by mutex.
	reportMode reportMode
	reportKey  string
}

// NewUsageService creates a new UsageService instance
func NewUsageService(config *models.Config) *UsageService {
	us := &UsageService{
		ccusagePath:          config.CCUsagePath,
		state:                models.NewUsageState(),
		cacheWindow:          time.Duration(config.CacheWindow) * time.Second,
		logger:               lib.NewLogger("usage-service"),
		pollStopChan:         make(chan struct{}),
		resetStopChan:        make(chan struct{}),
		deliverSlot:          make(chan struct{}, 1),
		callbackDrainTimeout: defaultCallbackDrainTimeout,
		newTicker:            realTicker,
		now:                  time.Now,
		cmdTimeout:           time.Duration(config.CmdTimeout) * time.Second,
		yellowThreshold:      config.YellowThreshold,
		redThreshold:         config.RedThreshold,
	}
	us.pollRefresh = us.updateWithRetry
	return us
}

// CCUsageOutput represents the JSON structure returned by ccusage
type CCUsageOutput struct {
	// Date is the row's day (YYYY-MM-DD). ccusage up to v19 and the focused
	// `ccusage claude daily` report use "date"; the unified `ccusage daily`
	// report in v20+ uses "period". parseCCUsageResponse copies Period into
	// Date so the rest of the code only reads Date.
	Date        string  `json:"date"`
	Period      string  `json:"period,omitempty"`
	TotalTokens int     `json:"totalTokens"`
	TotalCost   float64 `json:"totalCost"`
}

// CCUsageResponse represents the full JSON response from ccusage
type CCUsageResponse struct {
	Daily  []CCUsageOutput `json:"daily"`
	Totals struct {
		TotalTokens int     `json:"totalTokens"`
		TotalCost   float64 `json:"totalCost"`
	} `json:"totals"`
}

// GetDailyUsage queries ccusage and returns current daily statistics. Returns
// cached data if the last query was within the cache window, including cached
// failure states so a sustained ccusage outage doesn't spawn one invocation
// per call. Cached failures are returned with the original wrapped error
// (parse error / command exit / missing binary / zero values) so callers and
// logs keep the real root cause for the duration of the throttle window.
func (us *UsageService) GetDailyUsage() (*models.UsageState, error) {
	us.mutex.RLock()
	if time.Since(us.lastQuery) < us.cacheWindow {
		// Copy the cached state and error while still holding the read lock
		// to avoid check-then-act races with concurrent writers.
		stateCopy := *us.state
		cachedErr := us.lastErr
		us.mutex.RUnlock()
		if !stateCopy.IsAvailable {
			return &stateCopy, cachedFailureError(cachedErr)
		}
		return &stateCopy, nil
	}
	us.mutex.RUnlock()

	us.mutex.Lock()
	defer us.mutex.Unlock()

	if time.Since(us.lastQuery) < us.cacheWindow {
		state := us.getStateCopyLocked()
		if !state.IsAvailable {
			return state, cachedFailureError(us.lastErr)
		}
		return state, nil
	}

	return us.performUpdateLocked(1)
}

// cachedFailureError returns the stored wrapped failure error, falling back
// to a generic unavailable error only when the cache predates a recorded
// cause (e.g. a manually-seeded failure state).
func cachedFailureError(cached error) error {
	if cached != nil {
		return cached
	}
	return lib.WrapError(errCCUsageUnavailable, lib.ErrCodeCCUsage, "serving cached ccusage failure state")
}

// newCCUsageUnavailableError wraps the bare sentinel with ErrCodeCCUsage so
// callers using errors.As(*lib.AppError) see the structured type. The chain
// preserves the sentinel, so errors.Is(err, errCCUsageUnavailable) still
// matches.
func newCCUsageUnavailableError() error {
	return lib.WrapError(errCCUsageUnavailable, lib.ErrCodeCCUsage, "ccusage is not available")
}

// UpdateUsage forces a fresh query to ccusage, bypassing cache
// Used for immediate updates when user requests refresh
// Returns error if ccusage command fails or data is invalid
func (us *UsageService) UpdateUsage() (*models.UsageState, error) {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	return us.performUpdateLocked(1)
}

func (us *UsageService) getStateCopyLocked() *models.UsageState {
	stateCopy := *us.state
	return &stateCopy
}

// setUnknownState marks the usage data as unavailable/unknown
func (us *UsageService) setUnknownState() {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	us.setUnknownStateLocked()
}

func (us *UsageService) setUnknownStateLocked() {
	us.setStateMetricsLocked(0, 0, false)
	us.state.Status = models.Unknown
}

// recordFailureLocked transitions the cached state to Unknown and stores the
// wrapped cause so subsequent cached reads can surface the real error
// instead of a synthesized "unavailable" message.
func (us *UsageService) recordFailureLocked(err error) {
	us.setUnknownStateLocked()
	us.lastErr = err
}

// setNoDataForToday sets state for when ccusage works but has no data for today
func (us *UsageService) setNoDataForToday() {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	us.setNoDataForTodayLocked()
}

func (us *UsageService) setNoDataForTodayLocked() {
	us.setStateMetricsLocked(0, 0, true)
	us.updateStatusLocked() // $0.00 cost should evaluate to Green
	us.lastErr = nil        // success state — clear any prior cached failure
}

func (us *UsageService) setStateMetricsLocked(tokens int, cost float64, available bool) {
	now := time.Now()
	us.state.DailyCount = tokens
	us.state.DailyCost = cost
	us.state.LastUpdate = now
	us.state.IsAvailable = available
	us.lastQuery = now
}

// ResetDaily resets counters for a new day
// Called automatically at midnight or manually by user
// Returns error only for system clock issues
func (us *UsageService) ResetDaily() error {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	us.state.Reset()
	us.lastQuery = time.Time{} // Clear cache
	return nil
}

// IsAvailable checks if ccusage is accessible
// Performs quick validation without full query
// Returns false if binary not found or not executable
func (us *UsageService) IsAvailable() bool {
	if us.ccusagePath == "" {
		return false
	}

	// ResolveCCUsagePath mirrors exec.CommandContext's PATH-only lookup for
	// bare names and adds a macOS Homebrew fallback so .app bundles launched
	// from /Applications (with a stripped PATH) can still find ccusage.
	// Both lookup paths (exec.LookPath and isExecutableFile) already verify
	// the result is an executable regular file, so we trust the resolver and
	// skip a redundant Stat — that redundant check used POSIX mode bits and
	// would incorrectly mark valid .exe files as unavailable on Windows.
	resolvedPath, fallback, err := ResolveCCUsagePath(us.ccusagePath)
	if err != nil {
		return false
	}

	if fallback {
		us.logFallbackOnce(resolvedPath)
	}
	return true
}

// logFallbackOnce surfaces a one-shot warning when ResolveCCUsagePath had to
// fall back to a Homebrew dir because PATH lookup failed. Helps users notice
// the .app-bundle PATH issue and pin ccusage_path to an absolute location.
func (us *UsageService) logFallbackOnce(resolvedPath string) {
	us.fallbackLogOnce.Do(func() {
		us.logger.Warn("ccusage not found on PATH; resolved via Homebrew fallback. Set ccusage_path to an absolute path in config to silence this.",
			map[string]interface{}{
				"configured": us.ccusagePath,
				"resolved":   resolvedPath,
			})
	})
}

// SetCCUsagePath updates the path to ccusage binary
// Validates that the new path is executable
// Returns error if path is invalid or not executable
func (us *UsageService) SetCCUsagePath(path string) error {
	if path == "" {
		return lib.ValidationError("ccusage path cannot be empty")
	}

	oldPath := us.ccusagePath
	us.ccusagePath = path

	if !us.IsAvailable() {
		us.ccusagePath = oldPath
		return lib.ValidationError("ccusage path is not executable: " + path)
	}

	return nil
}

// SetThresholds updates the alert thresholds and recalculates status
func (us *UsageService) SetThresholds(yellowThreshold, redThreshold float64) {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	us.yellowThreshold = yellowThreshold
	us.redThreshold = redThreshold
	us.updateStatusLocked()
}

// T025: Connect to ccusage binary with retry logic
func (us *UsageService) updateWithRetry(maxRetries int) (*models.UsageState, error) {
	us.mutex.Lock()
	defer us.mutex.Unlock()
	return us.performUpdateLocked(maxRetries)
}

// performUpdateLocked assumes us.mutex is already held by the caller.
// It returns a copy of the current state after attempting to refresh usage data.
func (us *UsageService) performUpdateLocked(maxRetries int) (*models.UsageState, error) {
	if maxRetries < 1 {
		maxRetries = 1
	}

	var lastErr error

	for attempt := 1; attempt <= maxRetries; attempt++ {
		if maxRetries > 1 {
			us.logger.Debug("Attempting ccusage query", map[string]interface{}{
				"attempt":     attempt,
				"maxRetries":  maxRetries,
				"ccusagePath": us.ccusagePath,
			})
		}

		if !us.IsAvailable() {
			lastErr = newCCUsageUnavailableError()
			us.logger.Warn("ccusage not available", map[string]interface{}{
				"attempt": attempt,
				"path":    us.ccusagePath,
			})

			if attempt < maxRetries {
				us.sleepForRetry(attempt)
				continue
			}

			us.recordFailureLocked(lastErr)
			return us.getStateCopyLocked(), lastErr
		}

		output, err := us.executeCCUsage()
		if err != nil {
			wrapped := lib.WrapError(err, lib.ErrCodeCCUsage, "ccusage command failed")
			if wrapped != nil {
				lastErr = wrapped
			} else {
				lastErr = err
			}

			extra := map[string]interface{}{}
			if maxRetries > 1 {
				extra["attempt"] = attempt
				extra["maxRetries"] = maxRetries
			}
			us.state.IsAvailable = false
			us.logCommandFailure(err, output, extra)

			if attempt < maxRetries {
				us.sleepForRetry(attempt)
				continue
			}

			if lastErr == nil {
				lastErr = err
			}
			us.recordFailureLocked(lastErr)
			return us.getStateCopyLocked(), lastErr
		}

		response, err := parseCCUsageResponse(output)
		if err != nil {
			us.logger.Warn("ccusage JSON parsing failed, marking as unknown", map[string]interface{}{
				"error":   err.Error(),
				"out_len": len(output),
				"output":  truncateOutput(output),
			})
			wrapped := lib.WrapError(err, lib.ErrCodeCCUsage, "failed to parse ccusage JSON output")
			us.recordFailureLocked(wrapped)
			return us.getStateCopyLocked(), wrapped
		}

		today := time.Now().Format("2006-01-02")
		ccusageOutput, found := findTodayOutput(response, today)
		if !found {
			us.logger.Info("No data found for today, setting to $0.00", map[string]interface{}{
				"today":          today,
				"availableDates": availableDates(response.Daily),
			})
			// Not an error: ccusage ran fine and today simply has no usage yet
			// (normal at the start of each day). Returning an error here made
			// callers that check err first show "CC Error" and fail doctor.
			us.setNoDataForTodayLocked()
			return us.getStateCopyLocked(), nil
		}

		if ccusageOutput.TotalCost == 0 && ccusageOutput.TotalTokens == 0 {
			us.logger.Warn("ccusage returned zero values, marking as unknown", map[string]interface{}{
				"totalTokens": ccusageOutput.TotalTokens,
				"totalCost":   ccusageOutput.TotalCost,
				"date":        ccusageOutput.Date,
			})
			wrapped := lib.WrapError(errors.New("ccusage returned zero values"), lib.ErrCodeCCUsage, "ccusage returned invalid zero values")
			us.recordFailureLocked(wrapped)
			return us.getStateCopyLocked(), wrapped
		}

		us.applyUsageDataLocked(ccusageOutput)

		context := map[string]interface{}{
			"totalTokens": ccusageOutput.TotalTokens,
			"totalCost":   ccusageOutput.TotalCost,
			"date":        ccusageOutput.Date,
		}
		if maxRetries > 1 {
			context["attempt"] = attempt
		}
		us.logger.Info("Successfully parsed ccusage data", context)

		return us.getStateCopyLocked(), nil
	}

	if lastErr == nil {
		lastErr = newCCUsageUnavailableError()
	}
	us.recordFailureLocked(lastErr)
	return us.getStateCopyLocked(), lastErr
}

func (us *UsageService) executeCCUsage() ([]byte, error) {
	// Use the resolved path so the macOS Homebrew fallback applies here too —
	// otherwise exec.CommandContext re-runs PATH lookup and fails for bare
	// names under launchd / LaunchServices' stripped PATH.
	resolvedPath, _, resolveErr := ResolveCCUsagePath(us.ccusagePath)
	if resolveErr != nil {
		return nil, lib.WrapError(resolveErr, lib.ErrCodeCCUsage,
			fmt.Sprintf("ccusage path %q could not be resolved", us.ccusagePath))
	}

	ctx, cancel := context.WithTimeout(context.Background(), us.cmdTimeout)
	defer cancel()

	// Reuse the detected report command while the same ccusage install is in
	// place; otherwise detect it again (one extra process on ccusage <= v18).
	key := reportCacheKey(resolvedPath)
	mode := reportUnknown
	if key != "" && key == us.reportKey {
		mode = us.reportMode
	}

	// Pass an augmented PATH so npm/Homebrew-installed ccusage (a Node script
	// with `#!/usr/bin/env node`) can find node when the app was launched by
	// LaunchServices with PATH=/usr/bin:/bin:/usr/sbin:/sbin.
	output, used, err := runDailyReport(ctx, resolvedPath, os.Environ(), mode)
	if err == nil && (used != us.reportMode || key != us.reportKey) {
		us.logger.Info("Using ccusage report command", map[string]interface{}{
			"command": used.String(),
			"path":    resolvedPath,
		})
		us.reportMode, us.reportKey = used, key
	}
	if err != nil {
		// When the context deadline fires, Go kills the child with SIGKILL and
		// surfaces a generic "signal: killed". Translate it so users see what
		// actually happened and how to fix it.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return output, fmt.Errorf("ccusage timed out after %s; increase cmd_timeout in config", us.cmdTimeout)
		}
		return output, err
	}

	us.logger.Debug("ccusage command successful", map[string]interface{}{
		"out_len": len(output),
	})

	return output, nil
}

// ReportCommand describes the ccusage command used for the last successful
// report, e.g. "ccusage claude daily --json".
func (us *UsageService) ReportCommand() string {
	us.mutex.RLock()
	defer us.mutex.RUnlock()
	return us.reportMode.String()
}

// ClaudeOnlyReport reports whether the detected command is the explicit
// Claude Code-only report (`ccusage claude daily`).
func (us *UsageService) ClaudeOnlyReport() bool {
	us.mutex.RLock()
	defer us.mutex.RUnlock()
	return us.reportMode == reportClaudeDaily
}

func parseCCUsageResponse(output []byte) (*CCUsageResponse, error) {
	// ccusage prints a bare [] when it has no usage data at all (e.g. v17
	// `daily` and v19 `claude daily`). That is a valid "no usage" report.
	if strings.TrimSpace(string(output)) == "[]" {
		return &CCUsageResponse{Daily: []CCUsageOutput{}}, nil
	}

	var response CCUsageResponse
	if err := json.Unmarshal(output, &response); err != nil {
		return nil, err
	}
	// A missing or null "daily" field means the output isn't the schema we
	// expect. Treat it as an error so it isn't mistaken for "no usage today"
	// ($0.00). An empty array is fine and does mean no usage.
	if response.Daily == nil {
		return nil, errors.New(`ccusage JSON output is missing the "daily" field`)
	}
	// Every row must carry a recognisable day. Otherwise a format change in
	// ccusage would mean no row ever matches today, and real spend would be
	// reported as a healthy $0.00 day instead of an error.
	for i := range response.Daily {
		row := &response.Daily[i]
		if row.Date == "" {
			row.Date = row.Period
		}
		if row.Date == "" {
			return nil, fmt.Errorf(`ccusage daily row %d has neither a "date" nor a "period" field; unsupported ccusage output format`, i)
		}
		if _, err := time.Parse("2006-01-02", row.Date); err != nil {
			return nil, fmt.Errorf("ccusage daily row %d has date %q, expected YYYY-MM-DD; unsupported ccusage output format", i, row.Date)
		}
	}
	return &response, nil
}

func findTodayOutput(response *CCUsageResponse, today string) (CCUsageOutput, bool) {
	for _, daily := range response.Daily {
		if daily.Date == today {
			return daily, true
		}
	}
	return CCUsageOutput{}, false
}

func availableDates(daily []CCUsageOutput) []string {
	dates := make([]string, len(daily))
	for i, d := range daily {
		dates[i] = d.Date
	}
	return dates
}

func (us *UsageService) applyUsageDataLocked(output CCUsageOutput) {
	us.setStateMetricsLocked(output.TotalTokens, output.TotalCost, true)
	us.updateStatusLocked()
	us.lastErr = nil // success — clear any prior cached failure
}

func (us *UsageService) updateStatusLocked() {
	us.state.UpdateStatus(us.yellowThreshold, us.redThreshold)
}

func (us *UsageService) logCommandFailure(err error, output []byte, extra map[string]interface{}) {
	context := map[string]interface{}{
		"error":   err.Error(),
		"out_len": len(output),
		"output":  truncateOutput(output),
		"path":    us.ccusagePath,
	}
	for k, v := range extra {
		context[k] = v
	}

	us.logger.Warn("ccusage command failed", context)
}

func truncateOutput(output []byte) string {
	if len(output) <= maxLoggedOutputLength {
		return string(output)
	}
	return string(output[:maxLoggedOutputLength]) + "..."
}

func (us *UsageService) sleepForRetry(attempt int) {
	time.Sleep(time.Duration(attempt) * time.Second)
}

// StartPolling starts a configurable-interval polling timer that invokes
// callback with the latest state, and the error from that update (nil on
// success), on each tick (T030). Any previous polling
// run is retired first; its callback is never invoked after StartPolling
// returns (subject to the bounded drain described on StopPolling).
//
// Do not call StartPolling or StopPolling from inside the callback: the drain
// would wait on the callback itself until callbackDrainTimeout expires.
func (us *UsageService) StartPolling(intervalSeconds int, callback StateCallback) error {
	if intervalSeconds <= 0 {
		return lib.ValidationError("polling interval must be positive")
	}

	// Fold previous-stop, ticker creation, and goroutine launch into one
	// locked section so a concurrent StopPolling cannot slip between them and
	// close the stop channel that the new pollingLoop is about to capture.
	us.mutex.Lock()
	if us.stopPollTicker != nil {
		us.stopPollTicker()
	}
	oldStopChan := us.replaceStopChan(&us.pollStopChan)
	tickC, stopTicker := us.newTicker(time.Duration(intervalSeconds) * time.Second)
	us.updateCallback = callback
	us.stopPollTicker = stopTicker
	// The callback is bound to this run, so a retired loop can never deliver
	// to a replacement callback registered by a later StartPolling.
	go us.pollingLoop(tickC, us.pollStopChan, callback)
	us.mutex.Unlock()

	if oldStopChan != nil {
		close(oldStopChan)
		us.drainDeliveries("StartPolling")
	}

	us.logger.Info("Starting usage polling", map[string]interface{}{
		"intervalSeconds": intervalSeconds,
	})

	return nil
}

// StopPolling stops the polling timer and unregisters the polling callback.
// When it returns, the retired polling loop cannot start another callback,
// and any callback already running has finished — unless it is still running
// after callbackDrainTimeout, in which case StopPolling logs a warning and
// returns anyway rather than risk deadlocking the tray's main thread.
//
// It does NOT stop the daily reset monitor — call StopDailyResetMonitor for
// that. Splitting them lets callers restart polling without tearing down a
// running midnight monitor. Because the callback is unregistered, a reset
// monitor left running will no longer publish to it.
func (us *UsageService) StopPolling() {
	us.mutex.Lock()
	if us.stopPollTicker != nil {
		us.stopPollTicker()
		us.stopPollTicker = nil
	}
	us.updateCallback = nil
	pollStopChan := us.replaceStopChan(&us.pollStopChan)
	us.mutex.Unlock()

	if pollStopChan != nil {
		close(pollStopChan)
	}
	us.drainDeliveries("StopPolling")

	us.logger.Info("Usage polling stopped")
}

// StopDailyResetMonitor stops the midnight detection goroutine started by
// StartDailyResetMonitor. Idempotent. Like StopPolling, it waits (bounded)
// for any callback the monitor is currently delivering.
func (us *UsageService) StopDailyResetMonitor() {
	us.mutex.Lock()
	resetStopChan := us.replaceStopChan(&us.resetStopChan)
	us.mutex.Unlock()

	if resetStopChan != nil {
		close(resetStopChan)
	}
	us.drainDeliveries("StopDailyResetMonitor")

	us.logger.Info("Daily reset monitor stopped")
}

func (us *UsageService) replaceStopChan(chPtr *chan struct{}) chan struct{} {
	oldChan := *chPtr
	if oldChan != nil {
		*chPtr = make(chan struct{})
	}
	return oldChan
}

// deliver invokes the callback returned by getCallback while holding the
// delivery slot, unless stopChan was closed first. getCallback runs inside
// the slot so a callback unregistered by StopPolling is never picked up late.
// Returns true if a callback ran.
func (us *UsageService) deliver(stopChan <-chan struct{}, getCallback func() StateCallback, state *models.UsageState, err error) bool {
	us.deliverSlot <- struct{}{}
	defer func() { <-us.deliverSlot }()

	if stopped(stopChan) {
		return false
	}

	callback := getCallback()
	if callback == nil {
		return false
	}
	callback(state, err)
	return true
}

// stopped reports whether stopChan has been closed, without blocking.
func stopped(stopChan <-chan struct{}) bool {
	select {
	case <-stopChan:
		return true
	default:
		return false
	}
}

// drainDeliveries waits until no callback is in flight, bounded by
// callbackDrainTimeout. Callers must have already closed the relevant stop
// channel (or unregistered the callback) so no new delivery can begin.
func (us *UsageService) drainDeliveries(caller string) {
	timer := time.NewTimer(us.callbackDrainTimeout)
	defer timer.Stop()

	select {
	case us.deliverSlot <- struct{}{}:
		<-us.deliverSlot
	case <-timer.C:
		us.logger.Warn("Timed out waiting for in-flight usage callback", map[string]interface{}{
			"caller":  caller,
			"timeout": us.callbackDrainTimeout.String(),
		})
	}
}

// pollingLoop runs the polling loop in a goroutine. callback is bound to this
// run; it is only invoked while stopChan is open.
func (us *UsageService) pollingLoop(tickC <-chan time.Time, stopChan <-chan struct{}, callback StateCallback) {
	if tickC == nil {
		us.logger.Error("Polling loop started without ticker")
		return
	}

	boundCallback := func() StateCallback { return callback }

	for {
		select {
		case <-tickC:
			if stopped(stopChan) {
				return
			}
			us.logger.Debug("Polling timer triggered")

			state, err := us.pollRefresh(3) // 3 retries for polling
			if err != nil {
				us.logger.Error("Polling update failed", map[string]interface{}{
					"error": err.Error(),
				})
			}

			// The refresh can take seconds; a stop may have landed meanwhile.
			// deliver re-checks stopChan inside the delivery slot.
			if callback != nil && !us.deliver(stopChan, boundCallback, state, err) && stopped(stopChan) {
				us.logger.Debug("Polling loop stopped before delivering result")
				return
			}

		case <-stopChan:
			us.logger.Debug("Polling loop stopped")
			return
		}
	}
}

// StartDailyResetMonitor starts the daily reset scheduler with midnight
// detection (T031).
func (us *UsageService) StartDailyResetMonitor() {
	// Fold previous-stop and goroutine launch into one locked section so a
	// concurrent StopDailyResetMonitor cannot slip between them and close the
	// stop channel the new dailyResetLoop just captured. Mirrors StartPolling.
	us.mutex.Lock()
	oldStopChan := us.replaceStopChan(&us.resetStopChan)
	tickC, stopTicker := us.newTicker(resetCheckInterval)
	// Capture the starting day here rather than in the goroutine, so a
	// rollover between this call and the goroutine being scheduled is still
	// detected.
	go us.dailyResetLoop(tickC, stopTicker, us.resetStopChan, us.now().Day())
	us.mutex.Unlock()

	if oldStopChan != nil {
		close(oldStopChan)
		us.drainDeliveries("StartDailyResetMonitor")
	}

	us.logger.Info("Daily reset monitor started")
}

// currentCallback returns the callback registered by StartPolling, if any.
func (us *UsageService) currentCallback() StateCallback {
	us.mutex.RLock()
	defer us.mutex.RUnlock()
	return us.updateCallback
}

// dailyResetLoop monitors for midnight and resets daily counters
func (us *UsageService) dailyResetLoop(tickC <-chan time.Time, stopTicker func(), stopChan <-chan struct{}, lastResetDay int) {
	defer stopTicker()

	for {
		select {
		case <-tickC:
			// select picks randomly when both cases are ready; never act on a
			// tick that raced with a stop.
			if stopped(stopChan) {
				return
			}
			now := us.now()
			if now.Day() != lastResetDay {
				us.logger.Info("Daily reset triggered", map[string]interface{}{
					"newDay":       now.Format("2006-01-02"),
					"lastResetDay": lastResetDay,
				})

				if err := us.ResetDaily(); err != nil {
					us.logger.Error("Daily reset failed", map[string]interface{}{
						"error": err.Error(),
					})
				} else {
					us.logger.Info("Daily usage reset successfully")
					if us.currentCallback() != nil {
						state, err := us.GetDailyUsage()
						us.deliver(stopChan, us.currentCallback, state, err)
					}
				}
				lastResetDay = now.Day()
			}

		case <-stopChan:
			us.logger.Debug("Daily reset loop stopped")
			return
		}
	}
}
