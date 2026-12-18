package tray

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"cc-dailyuse-bar/src/internal/testhelpers"
	"cc-dailyuse-bar/src/lib"
	"cc-dailyuse-bar/src/models"
	"cc-dailyuse-bar/src/services"
)

func TestMain(m *testing.M) {
	os.Exit(testhelpers.RunSilenced(m))
}

func newTestRunner() *Runner {
	config := models.ConfigDefaults()
	usageService := services.NewUsageService(config)
	return NewRunner(config, usageService)
}

func TestEmojiForStatus(t *testing.T) {
	runner := newTestRunner()

	tests := []struct {
		status   models.AlertStatus
		expected string
	}{
		{models.Green, "🟢"},
		{models.Yellow, "🟡"},
		{models.Red, "🔴"},
		{models.Unknown, "⚪️"},
		{models.AlertStatus(99), "⚪️"}, // default case
	}

	for _, tt := range tests {
		t.Run(tt.status.String(), func(t *testing.T) {
			assert.Equal(t, tt.expected, runner.emojiForStatus(tt.status))
		})
	}
}

func TestNewRunner_Fields(t *testing.T) {
	config := models.ConfigDefaults()
	usageService := services.NewUsageService(config)

	runner := NewRunner(config, usageService)

	require.NotNil(t, runner)
	assert.Equal(t, config, runner.config)
	assert.Equal(t, usageService, runner.usageService)
	assert.NotNil(t, runner.menuItems)
	assert.NotNil(t, runner.logger)
}

func TestFailureMenuText(t *testing.T) {
	assert.Equal(t, "❌ Failed to fetch data", failureMenuText(errors.New("boom")))

	cmdErr := &services.CommandError{Err: errors.New("exit status 127"), Stderr: "env: node: No such file or directory"}
	wrapped := fmt.Errorf("ccusage command failed: %w", cmdErr)
	assert.Equal(t, "❌ ccusage failed: env: node: No such file or directory", failureMenuText(wrapped))

	long := &services.CommandError{Err: errors.New("x"), Stderr: strings.Repeat("a", 200)}
	text := failureMenuText(long)
	assert.True(t, strings.HasSuffix(text, "…"))
	assert.Equal(t, maxMenuErrorLength, len([]rune(strings.TrimPrefix(text, "❌ ccusage failed: "))))
}

func TestUnavailableMenuText(t *testing.T) {
	assert.Equal(t, "⚠️ Usage data unavailable", unavailableMenuText(nil))
	assert.Equal(t, "⚠️ Usage data unavailable", unavailableMenuText(errors.New("ccusage is not available")))

	// Polling wraps the command error in an AppError; the stderr must survive.
	cmdErr := &services.CommandError{Err: errors.New("exit status 127"), Stderr: "env: node: No such file or directory"}
	wrapped := lib.WrapError(cmdErr, lib.ErrCodeCCUsage, "ccusage command failed")
	assert.Equal(t, "❌ ccusage failed: env: node: No such file or directory", unavailableMenuText(wrapped))
}

// writeFakeCCUsage writes an executable script that prints body as ccusage's
// `daily --json` output.
func writeFakeCCUsage(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ccusage")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\necho '"+body+"'\n"), 0o755)) //nolint:gosec // test fixture must be executable
	return path
}

// Regression test for #49: a day with no usage yet must render as green
// $0.00, not "CC Error".
func TestDisplayForUpdate_NoDataForToday(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	config := models.ConfigDefaults()
	config.CCUsagePath = writeFakeCCUsage(t,
		`{"daily":[{"date":"2020-01-01","totalTokens":5,"totalCost":1.5}],"totals":{"totalTokens":5,"totalCost":1.5}}`)
	runner := NewRunner(config, services.NewUsageService(config))

	title, items := runner.displayForUpdate(runner.usageService.UpdateUsage())

	assert.Equal(t, "CC 🟢 $0.00", title)
	require.NotEmpty(t, items)
	assert.Equal(t, "💰 Daily Cost: $0.00", items[0])
}

// With yellow_threshold: 0, a day with no usage must still show green, in
// both the service state and the tray's recomputed status.
func TestDisplayForUpdate_NoDataForToday_ZeroYellowThreshold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	config := models.ConfigDefaults()
	config.YellowThreshold = 0
	config.RedThreshold = 10
	config.CCUsagePath = writeFakeCCUsage(t,
		`{"daily":[{"date":"2020-01-01","totalTokens":5,"totalCost":1.5}],"totals":{"totalTokens":5,"totalCost":1.5}}`)
	runner := NewRunner(config, services.NewUsageService(config))

	state, err := runner.usageService.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, models.Green, state.Status)

	title, _ := runner.displayForUpdate(state, err)
	assert.Equal(t, "CC 🟢 $0.00", title)
}

func TestDisplayForUpdate_Error(t *testing.T) {
	runner := newTestRunner()
	title, items := runner.displayForUpdate(nil, errors.New("boom"))
	assert.Equal(t, "CC Error", title)
	assert.Equal(t, []string{"❌ Failed to fetch data"}, items)
}

func TestDisplayForState_UnavailableAndNil(t *testing.T) {
	runner := newTestRunner()

	title, _ := runner.displayForState(nil, nil)
	assert.Equal(t, "CC Error", title)

	title, _ = runner.displayForState(&models.UsageState{IsAvailable: false}, nil)
	assert.Equal(t, "CC ⚪️ Unknown", title)

	// A polled failure caused by ccusage itself shows its stderr (from #48).
	cmdErr := &services.CommandError{Err: errors.New("exit status 127"), Stderr: "env: node: No such file or directory"}
	title, items := runner.displayForState(&models.UsageState{IsAvailable: false}, lib.WrapError(cmdErr, lib.ErrCodeCCUsage, "ccusage command failed"))
	assert.Equal(t, "CC ⚪️ Unknown", title)
	assert.Equal(t, []string{"❌ ccusage failed: env: node: No such file or directory"}, items)
}
