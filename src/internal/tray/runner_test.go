package tray

import (
	"errors"
	"fmt"
	"os"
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
