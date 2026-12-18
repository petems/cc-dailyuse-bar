package services

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"cc-dailyuse-bar/src/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"cc-dailyuse-bar/src/lib"
)

// Helper function to create a usage service with default config
func newTestUsageService() *UsageService {
	config := models.ConfigDefaults()
	return NewUsageService(config)
}

// manualTicker is a tickerFactory whose channels are driven by the test.
// Channels are recorded per requested duration so polling (seconds) and the
// reset monitor (resetCheckInterval) can be told apart.
type manualTicker struct {
	mu    sync.Mutex
	chans map[time.Duration][]chan time.Time
}

func newManualTicker() *manualTicker {
	return &manualTicker{chans: map[time.Duration][]chan time.Time{}}
}

func (m *manualTicker) factory(d time.Duration) (<-chan time.Time, func()) {
	c := make(chan time.Time)
	m.mu.Lock()
	m.chans[d] = append(m.chans[d], c)
	m.mu.Unlock()
	return c, func() {}
}

// channel returns the i-th ticker channel created for duration d.
func (m *manualTicker) channel(t *testing.T, d time.Duration, i int) chan time.Time {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	require.Greater(t, len(m.chans[d]), i, "ticker %d for %s was never created", i, d)
	return m.chans[d][i]
}

// tick sends one tick and reports whether a live loop received it.
func tick(c chan time.Time) bool {
	select {
	case c <- time.Now():
		return true
	case <-time.After(200 * time.Millisecond):
		return false
	}
}

// fakeClock is a concurrency-safe settable clock.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// callRecorder counts callback invocations safely.
type callRecorder struct {
	mu sync.Mutex
	n  int
}

func (r *callRecorder) cb(_ *models.UsageState, _ error) {
	r.mu.Lock()
	r.n++
	r.mu.Unlock()
}

func (r *callRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// newLifecycleTestService returns a service wired to a manual ticker and fake
// clock, with ccusage pointed at a path that doesn't exist so nothing shells
// out to a real binary.
func newLifecycleTestService(t *testing.T) (*UsageService, *manualTicker, *fakeClock) {
	t.Helper()
	service := newTestUsageService()
	service.ccusagePath = filepath.Join(t.TempDir(), "no-such-ccusage")
	ticker := newManualTicker()
	clock := &fakeClock{now: time.Date(2026, 12, 17, 23, 59, 0, 0, time.Local)}
	service.newTicker = ticker.factory
	service.now = clock.Now
	service.pollRefresh = func(int) (*models.UsageState, error) {
		return models.NewUsageState(), nil
	}
	t.Cleanup(func() {
		service.StopPolling()
		service.StopDailyResetMonitor()
	})
	return service, ticker, clock
}

func (us *UsageService) dailyCountForTest() int {
	us.mutex.RLock()
	defer us.mutex.RUnlock()
	return us.state.DailyCount
}

func (us *UsageService) setDailyCountForTest(n int) {
	us.mutex.Lock()
	us.state.DailyCount = n
	us.mutex.Unlock()
}

func TestNewUsageService(t *testing.T) {
	config := models.ConfigDefaults()
	service := NewUsageService(config)

	assert.NotNil(t, service)
	assert.Equal(t, "ccusage", service.ccusagePath)
	assert.NotNil(t, service.state)
	assert.NotNil(t, service.logger)
	// Logger component is not exported, so we can't test it directly
	assert.Equal(t, 10*time.Second, service.cacheWindow)
	assert.Equal(t, 30*time.Second, service.cmdTimeout)
	assert.NotNil(t, service.pollStopChan)
}

func TestUsageService_IsAvailable(t *testing.T) {
	service := newTestUsageService()

	// Test with default path (should be available if ccusage is in PATH)
	available := service.IsAvailable()
	// This might be true or false depending on the test environment
	_ = available

	// Test with empty path
	service.ccusagePath = ""
	assert.False(t, service.IsAvailable())

	// Test with non-existent path
	service.ccusagePath = "/non/existent/path"
	assert.False(t, service.IsAvailable())

	// Test with directory instead of file
	service.ccusagePath = "/tmp"
	assert.False(t, service.IsAvailable())
}

// TestUsageService_IsAvailable_ResolvedViaPath covers the IsAvailable code
// path where exec.LookPath resolves a bare command name from $PATH and
// os.Stat then verifies the resolved binary. This mirrors the resolution
// exec.CommandContext uses, so a bare name (e.g. "ccusage") in $PATH must
// be reported available.
func TestUsageService_IsAvailable_ResolvedViaPath(t *testing.T) {
	service := newTestUsageService()

	tempDir := t.TempDir()
	binName := "cc-fake-shim"
	binPath := filepath.Join(tempDir, binName)
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/bash\nexit 0"), 0o755))

	// Prepend tempDir to PATH so LookPath resolves the bare name.
	t.Setenv("PATH", tempDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	service.ccusagePath = binName
	assert.True(t, service.IsAvailable(),
		"bare command name resolvable via PATH should be reported available")

	// Sanity: a bare name that is *not* in PATH must still be unavailable.
	service.ccusagePath = "definitely-not-on-path-cc-shim-xyz"
	assert.False(t, service.IsAvailable())
}

// TestUsageService_IsAvailable_BareNameInCWDNotOnPath guards against the
// false-positive where IsAvailable used to report a bare command name as
// available just because a same-named file existed in the cwd. exec.Command
// resolves bare names via PATH only (never the cwd since Go 1.19), so the
// availability check must stay aligned with that.
func TestUsageService_IsAvailable_BareNameInCWDNotOnPath(t *testing.T) {
	service := newTestUsageService()

	tempDir := t.TempDir()
	binName := "cc-cwd-only-shim"
	require.NoError(t, os.WriteFile(filepath.Join(tempDir, binName),
		[]byte("#!/bin/bash\nexit 0"), 0o755))

	// Make tempDir the cwd but exclude it from PATH so the only way to
	// "find" the binary is via the (incorrect) cwd-stat code path.
	t.Chdir(tempDir)
	t.Setenv("PATH", "/usr/bin:/bin")

	service.ccusagePath = binName
	assert.False(t, service.IsAvailable(),
		"bare name resolvable only via cwd (not PATH) must report unavailable")
}

func TestUsageService_SetCCUsagePath(t *testing.T) {
	service := newTestUsageService()

	// Test with empty path
	err := service.SetCCUsagePath("")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be empty")

	// Test with non-existent path
	err = service.SetCCUsagePath("/non/existent/path")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not executable")

	// Test with directory
	err = service.SetCCUsagePath("/tmp")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not executable")

	// Test with valid path (if available)
	if _, err := exec.LookPath("ccusage"); err == nil {
		err = service.SetCCUsagePath("ccusage")
		assert.NoError(t, err)
		assert.Equal(t, "ccusage", service.ccusagePath)
	}
}

func TestUsageService_ResetDaily(t *testing.T) {
	service := newTestUsageService()

	// Set some data
	service.state.DailyCount = 100
	service.state.DailyCost = 25.0
	service.state.Status = models.Red
	service.state.IsAvailable = true
	service.lastQuery = time.Now()

	// Reset
	err := service.ResetDaily()
	require.NoError(t, err)

	// Verify reset
	assert.Equal(t, 0, service.state.DailyCount)
	assert.Equal(t, 0.0, service.state.DailyCost)
	assert.Equal(t, models.Green, service.state.Status)
	assert.True(t, service.state.IsAvailable)  // Should be preserved
	assert.True(t, service.lastQuery.IsZero()) // Should be cleared
}

func TestUsageService_SetThresholds(t *testing.T) {
	service := newTestUsageService()

	// Set some cost
	service.state.DailyCost = 15.0

	// Set thresholds
	service.SetThresholds(10.0, 20.0)

	// Should be yellow (between thresholds)
	assert.Equal(t, models.Yellow, service.state.Status)

	// Change cost and update thresholds
	service.state.DailyCost = 25.0
	service.SetThresholds(10.0, 20.0)

	// Should be red (above red threshold)
	assert.Equal(t, models.Red, service.state.Status)
}

func TestUsageService_SetUnknownState(t *testing.T) {
	service := newTestUsageService()

	// Call setUnknownState
	service.setUnknownState()

	// Verify unknown state
	assert.Equal(t, 0, service.state.DailyCount)
	assert.Equal(t, 0.0, service.state.DailyCost)
	assert.False(t, service.state.IsAvailable)
	assert.Equal(t, models.Unknown, service.state.Status)
	assert.False(t, service.state.LastUpdate.IsZero())
}

func TestUsageService_SetNoDataForToday(t *testing.T) {
	service := newTestUsageService()

	// Call setNoDataForToday
	service.setNoDataForToday()

	// Verify no data for today state
	assert.Equal(t, 0, service.state.DailyCount)
	assert.Equal(t, 0.0, service.state.DailyCost)
	assert.True(t, service.state.IsAvailable)           // ccusage works, just no data today
	assert.Equal(t, models.Green, service.state.Status) // $0.00 = Green
	assert.False(t, service.state.LastUpdate.IsZero())
}

func TestUsageService_UpdateUsage_NotAvailable(t *testing.T) {
	service := newTestUsageService()
	service.ccusagePath = "/non/existent/path"

	state, err := service.UpdateUsage()

	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not available")
	assert.False(t, state.IsAvailable)

	// The unavailability path must surface a structured AppError with
	// ErrCodeCCUsage so callers can branch on type, not just string content.
	var appErr *lib.AppError
	require.ErrorAs(t, err, &appErr, "unavailable error must be a *lib.AppError")
	assert.Equal(t, lib.ErrCodeCCUsage, appErr.Code)

	// The sentinel must still be reachable through Unwrap so existing
	// errors.Is(err, errCCUsageUnavailable) matchers keep working.
	assert.True(t, errors.Is(err, errCCUsageUnavailable),
		"wrapped error must preserve the sentinel in its chain")
}

func TestUsageService_GetDailyUsage_Cache(t *testing.T) {
	service := newTestUsageService()

	// Set up some state
	service.state.DailyCount = 50
	service.state.DailyCost = 10.0
	service.state.IsAvailable = true
	service.lastQuery = time.Now()

	// Should return cached data
	state, err := service.GetDailyUsage()
	require.NoError(t, err)

	assert.Equal(t, 50, state.DailyCount)
	assert.Equal(t, 10.0, state.DailyCost)
	assert.True(t, state.IsAvailable)
}

func TestUsageService_GetDailyUsage_CacheExpired(t *testing.T) {
	service := newTestUsageService()

	// Set up some state with old timestamp
	service.state.DailyCount = 50
	service.state.DailyCost = 10.0
	service.state.IsAvailable = true
	service.lastQuery = time.Now().Add(-20 * time.Second) // Older than cache window

	// Should call UpdateUsage (which will fail if ccusage not available)
	state, err := service.GetDailyUsage()

	// If ccusage is not available, should get error
	if !service.IsAvailable() {
		assert.Error(t, err)
		assert.False(t, state.IsAvailable)
	}
}

// TestUsageService_GetDailyUsage_FailureStateThrottled is the regression test
// for the throttle this PR introduced. When the cached state is a failure
// (IsAvailable=false) and lastQuery is fresh, GetDailyUsage must serve the
// cached failure (with an error) instead of re-running ccusage. Otherwise
// every caller hits ccusage during an outage, defeating the throttle.
func TestUsageService_GetDailyUsage_FailureStateThrottled(t *testing.T) {
	service := newTestUsageService()

	// Point ccusage at a path that would make every fresh call fail loudly,
	// so if the cache is bypassed we'd see lastQuery move forward.
	service.ccusagePath = "/non/existent/cc-shim"

	// Seed a fresh cached failure state.
	pinned := time.Now()
	service.state.IsAvailable = false
	service.state.Status = models.Unknown
	service.state.DailyCount = 0
	service.state.DailyCost = 0
	service.lastQuery = pinned

	state, err := service.GetDailyUsage()

	require.Error(t, err, "cached failure should surface an error to callers")
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
	assert.Equal(t, pinned.UnixNano(), service.lastQuery.UnixNano(),
		"lastQuery must not be touched: a fresh ccusage call would have updated it")
}

// TestUsageService_GetDailyUsage_FailureCausePreserved verifies that the
// cached failure path surfaces the real wrapped cause (parse error, command
// exit, etc.) rather than collapsing every failure into a generic
// "unavailable" error. Without this, callers and logs lose the root cause
// for the duration of the throttle window.
func TestUsageService_GetDailyUsage_FailureCausePreserved(t *testing.T) {
	service := newTestUsageService()

	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "invalid-json-ccusage")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/bash\necho 'not valid json'"), 0o755))
	service.ccusagePath = scriptPath

	// Drive a real failure through performUpdateLocked so lastErr is populated
	// with the wrapped parse error.
	_, firstErr := service.updateWithRetry(1)
	require.Error(t, firstErr)
	require.Contains(t, firstErr.Error(), "failed to parse ccusage JSON output")

	// Now hit the cache and confirm the same wrapped cause comes back, not
	// the synthesized "serving cached ccusage failure state" message.
	state, cachedErr := service.GetDailyUsage()
	require.Error(t, cachedErr)
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
	assert.Contains(t, cachedErr.Error(), "failed to parse ccusage JSON output",
		"cached error must preserve the original cause")
	assert.NotContains(t, cachedErr.Error(), "serving cached ccusage failure state",
		"cached error must not collapse to the generic unavailable message")
}

func TestUsageService_StartPolling_InvalidInterval(t *testing.T) {
	service := newTestUsageService()

	// Test with zero interval
	err := service.StartPolling(0, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must be positive")

	// Test with negative interval
	err = service.StartPolling(-10, nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must be positive")
}

func TestUsageService_StartPolling_ValidInterval(t *testing.T) {
	service := newTestUsageService()

	// Ensure clean state
	service.StopPolling()

	callback := func(state *models.UsageState, err error) {
		// Callback executed
	}

	// Start polling with short interval
	err := service.StartPolling(1, callback)
	require.NoError(t, err)

	// Verify ticker is set
	assert.NotNil(t, service.stopPollTicker)
	assert.NotNil(t, service.updateCallback)

	// Wait a bit for callback to be called
	time.Sleep(2 * time.Second)

	// Stop polling
	service.StopPolling()

	// Verify ticker is cleared
	assert.Nil(t, service.stopPollTicker)
}

func TestUsageService_StopPolling(t *testing.T) {
	service := newTestUsageService()

	// Ensure clean state
	service.StopPolling()

	// Start polling
	err := service.StartPolling(1, nil)
	require.NoError(t, err)

	// Stop polling
	service.StopPolling()

	// Verify ticker is cleared
	assert.Nil(t, service.stopPollTicker)
}

func TestUsageService_StartDailyResetMonitor(t *testing.T) {
	service := newTestUsageService()

	// Ensure clean state
	service.StopPolling()
	service.StopDailyResetMonitor()

	// Set some data
	service.state.DailyCount = 100
	service.state.DailyCost = 25.0

	// Start daily reset monitor
	service.StartDailyResetMonitor()

	// Wait a bit
	time.Sleep(100 * time.Millisecond)

	// Stop the service gracefully — explicitly stop the reset monitor so it
	// doesn't leak into later tests' goroutine baselines.
	service.StopPolling()
	service.StopDailyResetMonitor()
}

// TestUsageService_PollingRestart verifies that StartPolling -> StopPolling ->
// StartPolling produces a working second polling loop. Regression test for the
// race where the second goroutine could observe a closed stop channel and exit
// before its first tick.
//
// To avoid the second-phase assertion being satisfied by a leaked first
// goroutine, each phase uses its own callback/counter, and we confirm the
// first phase's counter stops incrementing after StopPolling before starting
// the second phase.
func TestUsageService_PollingRestart(t *testing.T) {
	service := newTestUsageService()
	service.StopPolling()

	// Point ccusage at a fast shim so updateWithRetry returns immediately and
	// the callback fires within the test's wait window.
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "fake-ccusage")
	today := time.Now().Format("2006-01-02")
	resp := CCUsageResponse{
		Daily: []CCUsageOutput{{Date: today, TotalTokens: 1, TotalCost: 0.01}},
	}
	resp.Totals.TotalTokens = 1
	resp.Totals.TotalCost = 0.01
	jsonData, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(scriptPath,
		[]byte("#!/bin/bash\necho '"+string(jsonData)+"'"), 0o755))
	service.ccusagePath = scriptPath

	makeCounter := func() (cb StateCallback, get func() int) {
		var mu sync.Mutex
		var n int
		cb = func(_ *models.UsageState, _ error) {
			mu.Lock()
			n++
			mu.Unlock()
		}
		get = func() int {
			mu.Lock()
			defer mu.Unlock()
			return n
		}
		return
	}

	cb1, count1 := makeCounter()
	require.NoError(t, service.StartPolling(1, cb1))
	time.Sleep(1500 * time.Millisecond)
	require.GreaterOrEqual(t, count1(), 1, "first polling loop should have fired before stop")
	service.StopPolling()

	// Confirm the first goroutine has actually stopped — no further callbacks
	// for a brief settle window — so the second phase isn't satisfied by a
	// leaked first loop.
	frozen := count1()
	time.Sleep(1200 * time.Millisecond)
	require.Equal(t, frozen, count1(), "first polling loop should not fire after StopPolling")

	cb2, count2 := makeCounter()
	require.NoError(t, service.StartPolling(1, cb2))
	defer service.StopPolling()

	time.Sleep(1500 * time.Millisecond)
	assert.GreaterOrEqual(t, count2(), 1, "restarted polling loop should fire at least once")
}

// TestUsageService_StopPollingTwice asserts that StopPolling is idempotent
// even after channels have been swapped, guarding against double-close panics
// in the channel-swap helper. Also covers StopDailyResetMonitor for the same
// reason.
func TestUsageService_StopPollingTwice(t *testing.T) {
	service := newTestUsageService()

	require.NoError(t, service.StartPolling(1, nil))
	service.StopPolling()
	assert.NotPanics(t, func() { service.StopPolling() })

	service.StartDailyResetMonitor()
	service.StopDailyResetMonitor()
	assert.NotPanics(t, func() { service.StopDailyResetMonitor() })
}

// TestUsageService_StartPollingDoesNotStopResetMonitor guards the bug where
// StartPolling internally called StopPolling, and StopPolling closed both the
// polling and reset channels — so restarting polling silently killed the
// midnight monitor. Asserts observable behaviour: after a polling restart, a
// day rollover still resets the counters and publishes to the new callback.
func TestUsageService_StartPollingDoesNotStopResetMonitor(t *testing.T) {
	service, ticker, clock := newLifecycleTestService(t)

	service.StartDailyResetMonitor()
	first := &callRecorder{}
	second := &callRecorder{}
	require.NoError(t, service.StartPolling(1, first.cb))
	require.NoError(t, service.StartPolling(1, second.cb)) // restart

	service.setDailyCountForTest(100)
	clock.Advance(2 * time.Minute) // crosses midnight
	require.True(t, tick(ticker.channel(t, resetCheckInterval, 0)),
		"reset monitor should still be running after a polling restart")

	require.Eventually(t, func() bool { return second.count() == 1 },
		time.Second, 5*time.Millisecond, "reset should publish to the current callback")
	assert.Equal(t, 0, service.dailyCountForTest(), "reset should clear the daily count")
	assert.Equal(t, 0, first.count(), "retired callback must not receive the reset")
}

// TestUsageService_DailyResetRestart verifies the reset monitor can be
// stopped and restarted, that the restarted loop is live (it resets on a day
// rollover), and that the stopped loop does nothing.
func TestUsageService_DailyResetRestart(t *testing.T) {
	service, ticker, clock := newLifecycleTestService(t)
	rec := &callRecorder{}
	require.NoError(t, service.StartPolling(1, rec.cb))

	service.StartDailyResetMonitor()
	service.StopDailyResetMonitor()

	// A tick that reaches the stopped loop (or nobody) must not reset.
	service.setDailyCountForTest(100)
	clock.Advance(2 * time.Minute)
	tick(ticker.channel(t, resetCheckInterval, 0))
	assert.Equal(t, 100, service.dailyCountForTest(), "stopped monitor must not reset")
	assert.Equal(t, 0, rec.count(), "stopped monitor must not publish")

	// The restarted loop captures the current day at start, so roll over again.
	service.StartDailyResetMonitor()
	clock.Advance(24 * time.Hour)
	require.True(t, tick(ticker.channel(t, resetCheckInterval, 1)),
		"restarted monitor should be receiving ticks")
	require.Eventually(t, func() bool { return rec.count() == 1 },
		time.Second, 5*time.Millisecond, "restarted monitor should publish the reset")
	assert.Equal(t, 0, service.dailyCountForTest())
}

// blockingRefresh returns a pollRefresh seam that signals when it starts and
// blocks until release is closed — simulating a slow ccusage call that is
// in progress when the poller is stopped or replaced.
func blockingRefresh(entered chan<- struct{}, release <-chan struct{}) func(int) (*models.UsageState, error) {
	var once sync.Once
	return func(int) (*models.UsageState, error) {
		blocked := false
		once.Do(func() { blocked = true })
		if blocked {
			entered <- struct{}{}
			<-release
		}
		return models.NewUsageState(), nil
	}
}

// TestUsageService_RetiredPollerCannotPublishAfterStop: a refresh in progress
// when StopPolling runs must not reach the callback once it completes.
func TestUsageService_RetiredPollerCannotPublishAfterStop(t *testing.T) {
	service, ticker, _ := newLifecycleTestService(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	service.pollRefresh = blockingRefresh(entered, release)

	rec := &callRecorder{}
	require.NoError(t, service.StartPolling(1, rec.cb))
	require.True(t, tick(ticker.channel(t, time.Second, 0)))
	<-entered

	service.StopPolling()
	close(release)

	assert.Never(t, func() bool { return rec.count() > 0 },
		200*time.Millisecond, 5*time.Millisecond,
		"stopped poller published a result after StopPolling returned")
}

// TestUsageService_RetiredPollerCannotPublishToReplacement: a refresh in
// progress when StartPolling replaces the run must reach neither the old nor
// the new callback; the new run still works.
func TestUsageService_RetiredPollerCannotPublishToReplacement(t *testing.T) {
	service, ticker, _ := newLifecycleTestService(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	service.pollRefresh = blockingRefresh(entered, release)

	oldRec := &callRecorder{}
	newRec := &callRecorder{}
	require.NoError(t, service.StartPolling(1, oldRec.cb))
	require.True(t, tick(ticker.channel(t, time.Second, 0)))
	<-entered

	require.NoError(t, service.StartPolling(1, newRec.cb))
	close(release)

	assert.Never(t, func() bool { return oldRec.count()+newRec.count() > 0 },
		200*time.Millisecond, 5*time.Millisecond,
		"retired poller published after being replaced")

	require.True(t, tick(ticker.channel(t, time.Second, 1)))
	require.Eventually(t, func() bool { return newRec.count() == 1 },
		time.Second, 5*time.Millisecond, "replacement poller should publish")
	assert.Equal(t, 0, oldRec.count())
}

// TestUsageService_StopPollingWaitsForInFlightCallback: StopPolling must not
// return while a callback is still running (within the drain timeout).
func TestUsageService_StopPollingWaitsForInFlightCallback(t *testing.T) {
	service, ticker, _ := newLifecycleTestService(t)
	inCallback := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, service.StartPolling(1, func(*models.UsageState, error) {
		close(inCallback)
		<-release
	}))
	require.True(t, tick(ticker.channel(t, time.Second, 0)))
	<-inCallback

	stopped := make(chan struct{})
	go func() {
		service.StopPolling()
		close(stopped)
	}()

	select {
	case <-stopped:
		t.Fatal("StopPolling returned while the callback was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopPolling did not return after the callback finished")
	}
}

// TestUsageService_StopPollingDrainIsBounded: a callback that never returns
// (e.g. blocked on the main thread that is itself running onExit) must not
// hang StopPolling past callbackDrainTimeout.
func TestUsageService_StopPollingDrainIsBounded(t *testing.T) {
	service, ticker, _ := newLifecycleTestService(t)
	service.callbackDrainTimeout = 50 * time.Millisecond
	inCallback := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	require.NoError(t, service.StartPolling(1, func(*models.UsageState, error) {
		close(inCallback)
		<-release
	}))
	require.True(t, tick(ticker.channel(t, time.Second, 0)))
	<-inCallback

	start := time.Now()
	service.StopPolling()
	assert.Less(t, time.Since(start), time.Second, "drain should give up after the timeout")
}

func TestUsageService_UpdateWithRetry_NotAvailable(t *testing.T) {
	service := newTestUsageService()

	// Ensure clean state
	service.StopPolling()

	service.ccusagePath = "/non/existent/path"

	state, err := service.updateWithRetry(3)

	assert.Error(t, err)
	assert.False(t, state.IsAvailable)
}

func TestUsageService_UpdateWithRetry_CommandFailure(t *testing.T) {
	service := newTestUsageService()

	// Create a temporary script that always fails
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "failing-ccusage")

	scriptContent := `#!/bin/bash
exit 1`

	err := os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(2)

	assert.Error(t, err)
	assert.False(t, state.IsAvailable)
}

// TestUsageService_CommandFailureSetsUnknownState pins down the contract that
// when ccusage exits non-zero, the cached state is fully rewritten to the
// Unknown sentinel (not left with stale tokens/cost) and lastQuery is bumped
// so subsequent GetDailyUsage calls within the cache window see the failure.
func TestUsageService_CommandFailureSetsUnknownState(t *testing.T) {
	service := newTestUsageService()

	// Seed the service with stale "successful" state so we can prove the
	// failure path zeroes it out rather than preserving it.
	service.state.DailyCount = 999
	service.state.DailyCost = 99.0
	service.state.Status = models.Red
	service.state.IsAvailable = true

	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "failing-ccusage")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/bash\nexit 1"), 0o755))
	service.ccusagePath = scriptPath

	before := time.Now()
	state, err := service.updateWithRetry(1)
	require.Error(t, err)

	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
	assert.Equal(t, 0, state.DailyCount)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.False(t, service.lastQuery.Before(before),
		"lastQuery should be bumped after command failure to throttle retries")
}

// TestUsageService_NoDataForTodayNotOverwritten guards against the regression
// where the post-failure setUnknownStateLocked could clobber the no-data-for-
// today path. The two branches are mutually exclusive — a successful command
// with no entry for today must still leave the state Green/IsAvailable=true.
func TestUsageService_NoDataForTodayNotOverwritten(t *testing.T) {
	service := newTestUsageService()

	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "no-today-ccusage")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	resp := CCUsageResponse{Daily: []CCUsageOutput{{Date: yesterday, TotalTokens: 5, TotalCost: 0.5}}}
	resp.Totals.TotalTokens = 5
	resp.Totals.TotalCost = 0.5
	jsonData, err := json.Marshal(resp)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(scriptPath,
		[]byte("#!/bin/bash\necho '"+string(jsonData)+"'"), 0o755))
	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(1)
	require.NoError(t, err) // no data for today is a valid $0.00 state, not a failure

	assert.True(t, state.IsAvailable)
	assert.Equal(t, models.Green, state.Status)
	assert.Equal(t, 0, state.DailyCount)
	assert.Equal(t, 0.0, state.DailyCost)
}

func TestUsageService_UpdateWithRetry_InvalidJSON(t *testing.T) {
	service := newTestUsageService()

	// Create a temporary script that returns invalid JSON
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "invalid-json-ccusage")

	scriptContent := `#!/bin/bash
echo "invalid json"`

	err := os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(1)

	require.Error(t, err)
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
}

func TestUsageService_UpdateWithRetry_ValidJSON(t *testing.T) {
	service := newTestUsageService()

	// Create a temporary script that returns valid JSON
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "valid-json-ccusage")

	today := time.Now().Format("2006-01-02")
	response := CCUsageResponse{
		Daily: []CCUsageOutput{
			{
				Date:        today,
				TotalTokens: 100,
				TotalCost:   5.0,
			},
		},
		Totals: struct {
			TotalTokens int     `json:"totalTokens"`
			TotalCost   float64 `json:"totalCost"`
		}{
			TotalTokens: 100,
			TotalCost:   5.0,
		},
	}

	jsonData, err := json.Marshal(response)
	require.NoError(t, err)

	scriptContent := `#!/bin/bash
echo '` + string(jsonData) + `'`

	err = os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(1)

	require.NoError(t, err)
	assert.True(t, state.IsAvailable)
	assert.Equal(t, 100, state.DailyCount)
	assert.Equal(t, 5.0, state.DailyCost)
}

func TestUsageService_UpdateWithRetry_NoDataForToday(t *testing.T) {
	service := newTestUsageService()

	// Create a temporary script that returns JSON without today's data
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "no-today-ccusage")

	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	response := CCUsageResponse{
		Daily: []CCUsageOutput{
			{
				Date:        yesterday,
				TotalTokens: 50,
				TotalCost:   2.5,
			},
		},
		Totals: struct {
			TotalTokens int     `json:"totalTokens"`
			TotalCost   float64 `json:"totalCost"`
		}{
			TotalTokens: 50,
			TotalCost:   2.5,
		},
	}

	jsonData, err := json.Marshal(response)
	require.NoError(t, err)

	scriptContent := `#!/bin/bash
echo '` + string(jsonData) + `'`

	err = os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(1)

	require.NoError(t, err)
	assert.True(t, state.IsAvailable)
	assert.Equal(t, 0, state.DailyCount)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.Equal(t, models.Green, state.Status)

	// The cached read path must agree with the fresh one.
	cached, err := service.GetDailyUsage()
	require.NoError(t, err)
	assert.True(t, cached.IsAvailable)
	assert.Equal(t, models.Green, cached.Status)
}

func TestUsageService_UpdateWithRetry_ZeroValues(t *testing.T) {
	service := newTestUsageService()

	// Create a temporary script that returns zero values
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "zero-values-ccusage")

	today := time.Now().Format("2006-01-02")
	response := CCUsageResponse{
		Daily: []CCUsageOutput{
			{
				Date:        today,
				TotalTokens: 0,
				TotalCost:   0.0,
			},
		},
		Totals: struct {
			TotalTokens int     `json:"totalTokens"`
			TotalCost   float64 `json:"totalCost"`
		}{
			TotalTokens: 0,
			TotalCost:   0.0,
		},
	}

	jsonData, err := json.Marshal(response)
	require.NoError(t, err)

	scriptContent := `#!/bin/bash
echo '` + string(jsonData) + `'`

	err = os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	state, err := service.updateWithRetry(1)

	require.Error(t, err)
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
}

func TestUsageService_ConcurrentAccess(t *testing.T) {
	service := newTestUsageService()

	// Prime the cache with valid data so GetDailyUsage() returns in-memory data
	// instead of shelling out to the real ccusage binary which is not present in CI.
	service.cacheWindow = time.Hour
	service.lastQuery = time.Now()
	service.state.IsAvailable = true
	service.state.DailyCount = 100
	service.state.DailyCost = 5.0

	// Test concurrent reads of cached data
	var wg sync.WaitGroup
	wg.Add(10)

	for i := 0; i < 10; i++ {
		go func(id int) {
			defer wg.Done()

			// Test concurrent reads - no writes to avoid data races
			state, err := service.GetDailyUsage()
			assert.NoError(t, err)
			assert.NotNil(t, state)

			// Verify the cached data is returned consistently
			assert.True(t, state.IsAvailable)
			assert.Equal(t, 100, state.DailyCount)
			assert.Equal(t, 5.0, state.DailyCost)

		}(i)
	}

	// Wait for all goroutines to complete
	wg.Wait()
}

func TestUsageService_EdgeCases(t *testing.T) {
	service := newTestUsageService()

	// Test with very large cache window
	service.cacheWindow = 24 * time.Hour

	// Set some data
	service.state.DailyCount = 100
	service.state.DailyCost = 10.0
	service.state.IsAvailable = true
	service.lastQuery = time.Now()

	// Should return cached data even after some time
	state, err := service.GetDailyUsage()
	require.NoError(t, err)
	assert.Equal(t, 100, state.DailyCount)

	// Test with zero cache window
	service.cacheWindow = 0
	service.lastQuery = time.Now().Add(-time.Second)

	// Should call UpdateUsage
	state, err = service.GetDailyUsage()
	// Result depends on ccusage availability
	_ = state
	_ = err
}

func TestUsageService_RealWorldScenarios(t *testing.T) {
	service := newTestUsageService()

	// Test scenario: ccusage not available
	service.ccusagePath = "/non/existent/path"
	state, err := service.GetDailyUsage()
	assert.Error(t, err)
	assert.False(t, state.IsAvailable)

	// Test scenario: valid ccusage with data
	if _, lookErr := exec.LookPath("ccusage"); lookErr == nil {
		service.ccusagePath = "ccusage"
		gotState, gotErr := service.GetDailyUsage()
		// This might succeed or fail depending on environment
		_ = gotState
		_ = gotErr
	}

	// Test scenario: reset and update
	service.state.DailyCount = 100
	service.state.DailyCost = 10.0
	service.state.Status = models.Red

	err = service.ResetDaily()
	require.NoError(t, err)

	assert.Equal(t, 0, service.state.DailyCount)
	assert.Equal(t, 0.0, service.state.DailyCost)
	assert.Equal(t, models.Green, service.state.Status)
}

func TestUsageService_NoDataForToday(t *testing.T) {
	service := newTestUsageService()

	// Create a mock ccusage script that returns data, but not for today
	tempDir := t.TempDir()
	scriptPath := filepath.Join(tempDir, "no-today-ccusage")

	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	response := CCUsageResponse{
		Daily: []CCUsageOutput{
			{
				Date:        yesterday,
				TotalTokens: 100,
				TotalCost:   5.0,
			},
		},
		Totals: struct {
			TotalTokens int     `json:"totalTokens"`
			TotalCost   float64 `json:"totalCost"`
		}{
			TotalTokens: 100,
			TotalCost:   5.0,
		},
	}

	jsonData, err := json.Marshal(response)
	require.NoError(t, err)

	scriptContent := `#!/bin/bash
echo '` + string(jsonData) + `'`

	err = os.WriteFile(scriptPath, []byte(scriptContent), 0755)
	require.NoError(t, err)

	service.ccusagePath = scriptPath

	// Act
	state, err := service.UpdateUsage()

	// Assert - Should show $0.00 for no data today, not Unknown
	require.NoError(t, err) // ccusage worked; no usage today is not a failure
	assert.Equal(t, 0, state.DailyCount)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.True(t, state.IsAvailable)                // ccusage works, just no data for today
	assert.NotEqual(t, models.Unknown, state.Status) // Should not be Unknown
}

func TestUsageService_DataUnavailable(t *testing.T) {
	service := newTestUsageService()

	// Test scenario: ccusage binary doesn't exist
	service.ccusagePath = "/non/existent/ccusage/binary"

	// Act
	state, err := service.UpdateUsage()

	// Assert - Should show Unknown status when ccusage is unavailable
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not available")
	assert.Equal(t, 0, state.DailyCount)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.False(t, state.IsAvailable)            // ccusage itself is unavailable
	assert.Equal(t, models.Unknown, state.Status) // Should be Unknown
}

func TestParseCCUsageResponse_DailyField(t *testing.T) {
	_, err := parseCCUsageResponse([]byte(`{"totals":{"totalTokens":0,"totalCost":0}}`))
	assert.ErrorContains(t, err, `missing the "daily" field`)

	_, err = parseCCUsageResponse([]byte(`{"daily":null}`))
	assert.ErrorContains(t, err, `missing the "daily" field`)

	resp, err := parseCCUsageResponse([]byte(`{"daily":[]}`))
	require.NoError(t, err)
	assert.Empty(t, resp.Daily)
}

// A schema mismatch must surface as Unknown, not as a healthy $0.00 day.
func TestUsageService_MissingDailyFieldIsUnknown(t *testing.T) {
	service := newTestUsageService()
	scriptPath := filepath.Join(t.TempDir(), "ccusage")
	require.NoError(t, os.WriteFile(scriptPath,
		[]byte("#!/bin/sh\necho '{\"totals\":{\"totalTokens\":0,\"totalCost\":0}}'\n"), 0o755)) //nolint:gosec // test fixture must be executable
	service.ccusagePath = scriptPath

	state, err := service.UpdateUsage()
	require.Error(t, err)
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
}

func TestParseCCUsageResponse_RowDates(t *testing.T) {
	// v20+ unified report: "period" instead of "date".
	resp, err := parseCCUsageResponse([]byte(`{"daily":[{"agent":"all","period":"2026-04-21","totalTokens":3500,"totalCost":0.5}]}`))
	require.NoError(t, err)
	require.Len(t, resp.Daily, 1)
	assert.Equal(t, "2026-04-21", resp.Daily[0].Date)

	// v17-style "date" still works.
	resp, err = parseCCUsageResponse([]byte(`{"daily":[{"date":"2026-04-21","totalTokens":1,"totalCost":0.1}]}`))
	require.NoError(t, err)
	assert.Equal(t, "2026-04-21", resp.Daily[0].Date)

	// A row keyed by something else is an unsupported format, not "no data".
	_, err = parseCCUsageResponse([]byte(`{"daily":[{"day":"2026-04-21","totalTokens":1,"totalCost":0.1}]}`))
	assert.ErrorContains(t, err, "unsupported ccusage output format")

	// A non-day period (e.g. a month) is rejected too.
	_, err = parseCCUsageResponse([]byte(`{"daily":[{"period":"2026-04","totalTokens":1,"totalCost":0.1}]}`))
	assert.ErrorContains(t, err, "expected YYYY-MM-DD")
}

func writeCCUsageScript(t *testing.T, body string) string {
	t.Helper()
	scriptPath := filepath.Join(t.TempDir(), "ccusage")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\necho '"+body+"'\n"), 0o755)) //nolint:gosec // test fixture must be executable
	return scriptPath
}

// ccusage v20+ reports today's spend under "period". It must be picked up,
// not reported as a $0.00 day.
func TestUsageService_PeriodRowForToday(t *testing.T) {
	today := time.Now().Format("2006-01-02")
	service := newTestUsageService()
	service.ccusagePath = writeCCUsageScript(t,
		`{"daily":[{"agent":"all","period":"`+today+`","totalTokens":4200,"totalCost":15.5}],"totals":{"totalTokens":4200,"totalCost":15.5}}`)

	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.True(t, state.IsAvailable)
	assert.Equal(t, 15.5, state.DailyCost)
	assert.Equal(t, 4200, state.DailyCount)
	assert.Equal(t, models.Yellow, state.Status) // default thresholds 10/20
}

// A valid v20 report with no row for today is still a $0.00 day.
func TestUsageService_PeriodRowsWithoutToday(t *testing.T) {
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	service := newTestUsageService()
	service.ccusagePath = writeCCUsageScript(t,
		`{"daily":[{"agent":"all","period":"`+yesterday+`","totalTokens":10,"totalCost":2.5}],"totals":{"totalTokens":10,"totalCost":2.5}}`)

	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.True(t, state.IsAvailable)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.Equal(t, models.Green, state.Status)
}

// Rows with an unrecognised date key must surface as Unknown with an error.
func TestUsageService_UnsupportedRowFormatIsUnknown(t *testing.T) {
	service := newTestUsageService()
	service.ccusagePath = writeCCUsageScript(t,
		`{"daily":[{"day":"2026-04-21","totalTokens":10,"totalCost":2.5}],"totals":{"totalTokens":10,"totalCost":2.5}}`)

	state, err := service.UpdateUsage()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported ccusage output format")
	assert.False(t, state.IsAvailable)
	assert.Equal(t, models.Unknown, state.Status)
}
