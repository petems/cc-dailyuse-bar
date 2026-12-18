package services

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"cc-dailyuse-bar/src/models"
)

// fakeCCUsage writes a ccusage stand-in that logs each invocation's args to a
// file and answers `claude daily` and `daily` with the given behaviour.
type fakeCCUsage struct {
	path string
	log  string
}

func newFakeCCUsage(t *testing.T, claudeBranch, dailyBranch string) *fakeCCUsage {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	dir := t.TempDir()
	f := &fakeCCUsage{path: filepath.Join(dir, "ccusage"), log: filepath.Join(dir, "calls.log")}
	f.write(t, claudeBranch, dailyBranch)
	return f
}

func (f *fakeCCUsage) write(t *testing.T, claudeBranch, dailyBranch string) {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
if [ "$1" = "claude" ]; then
%s
fi
%s
`, f.log, claudeBranch, dailyBranch)
	require.NoError(t, os.WriteFile(f.path, []byte(script), 0o755)) //nolint:gosec // test fixture must be executable
}

func (f *fakeCCUsage) calls(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func todayRow(cost float64) string {
	return fmt.Sprintf(`{"daily":[{"date":"%s","totalTokens":100,"totalCost":%g}],"totals":{"totalTokens":100,"totalCost":%g}}`,
		time.Now().Format("2006-01-02"), cost, cost)
}

func todayPeriodRow(cost float64) string {
	return fmt.Sprintf(`{"daily":[{"agent":"all","period":"%s","totalTokens":900,"totalCost":%g}],"totals":{"totalTokens":900,"totalCost":%g}}`,
		time.Now().Format("2006-01-02"), cost, cost)
}

const unknownClaudeV17 = `echo 'Error: Command not found: claude' >&2; exit 1`

func serviceFor(path string) *UsageService {
	service := newTestUsageService()
	service.ccusagePath = path
	return service
}

// ccusage v19+: `daily` adds up every agent, so the Claude-only
// `claude daily` report must be used and its cost shown.
func TestUpdateUsage_PrefersClaudeDailyReport(t *testing.T) {
	f := newFakeCCUsage(t,
		fmt.Sprintf("echo '%s'; exit 0", todayRow(4.5)),
		fmt.Sprintf("echo '%s'", todayPeriodRow(99.0))) // all agents: must not be used
	service := serviceFor(f.path)

	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, 4.5, state.DailyCost)
	assert.Equal(t, []string{"claude daily --json"}, f.calls(t))
	assert.True(t, service.ClaudeOnlyReport())
	assert.Equal(t, "ccusage claude daily --json", service.ReportCommand())
}

// ccusage v18 and earlier: no claude subcommand, so fall back to `daily`
// once and remember it.
func TestUpdateUsage_FallsBackWhenClaudeCommandMissing(t *testing.T) {
	f := newFakeCCUsage(t, unknownClaudeV17, fmt.Sprintf("echo '%s'", todayRow(7.25)))
	service := serviceFor(f.path)

	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, 7.25, state.DailyCost)
	assert.False(t, service.ClaudeOnlyReport())
	assert.Equal(t, "ccusage daily --json", service.ReportCommand())

	// Second refresh reuses the detected command: no new claude attempt.
	service.lastQuery = time.Time{}
	_, err = service.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, []string{"claude daily --json", "daily --json", "daily --json"}, f.calls(t))
}

// Any other claude failure (crash, missing node, timeout) must not switch to
// the all-agents `daily` report, and must not be remembered.
func TestUpdateUsage_NoFallbackOnOtherClaudeErrors(t *testing.T) {
	f := newFakeCCUsage(t,
		`echo 'env: node: No such file or directory' >&2; exit 127`,
		fmt.Sprintf("echo '%s'", todayPeriodRow(99.0)))
	service := serviceFor(f.path)

	_, err := service.UpdateUsage()
	require.Error(t, err)
	var cmdErr *CommandError
	require.ErrorAs(t, err, &cmdErr)
	assert.Equal(t, "env: node: No such file or directory", cmdErr.Detail())
	assert.Equal(t, []string{"claude daily --json"}, f.calls(t))
	assert.Equal(t, "not detected yet", service.ReportCommand())
}

// If the fallback also fails, nothing is remembered and detection runs again.
func TestUpdateUsage_FailedFallbackNotRemembered(t *testing.T) {
	f := newFakeCCUsage(t, unknownClaudeV17, `echo 'boom' >&2; exit 2`)
	service := serviceFor(f.path)

	_, err := service.UpdateUsage()
	require.Error(t, err)
	assert.Equal(t, "not detected yet", service.ReportCommand())

	service.lastQuery = time.Time{}
	_, err = service.UpdateUsage()
	require.Error(t, err)
	assert.Equal(t, []string{"claude daily --json", "daily --json", "claude daily --json", "daily --json"}, f.calls(t))
}

// Upgrading ccusage replaces the binary; the detected command must be
// re-checked so a v17 -> v20 upgrade moves to `claude daily`.
func TestUpdateUsage_RedetectsAfterUpgrade(t *testing.T) {
	f := newFakeCCUsage(t, unknownClaudeV17, fmt.Sprintf("echo '%s'", todayRow(1.0)))
	service := serviceFor(f.path)

	_, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, "ccusage daily --json", service.ReportCommand())

	// "Upgrade": claude now works, and daily becomes the all-agents report.
	f.write(t, fmt.Sprintf("echo '%s'; exit 0", todayRow(2.0)), fmt.Sprintf("echo '%s'", todayPeriodRow(99.0)))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(f.path, later, later))

	service.lastQuery = time.Time{}
	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.Equal(t, 2.0, state.DailyCost)
	assert.Equal(t, "ccusage claude daily --json", service.ReportCommand())
}

// ccusage prints a bare [] when it has no usage data at all; that is a $0.00
// day, not Unknown.
func TestUpdateUsage_EmptyArrayIsNoUsage(t *testing.T) {
	f := newFakeCCUsage(t, `echo '[]'; exit 0`, `echo '[]'`)
	service := serviceFor(f.path)

	state, err := service.UpdateUsage()
	require.NoError(t, err)
	assert.True(t, state.IsAvailable)
	assert.Equal(t, 0.0, state.DailyCost)
	assert.Equal(t, models.Green, state.Status)
}

func TestParseCCUsageResponse_BareArrays(t *testing.T) {
	resp, err := parseCCUsageResponse([]byte(" [] \n"))
	require.NoError(t, err)
	assert.Empty(t, resp.Daily)

	_, err = parseCCUsageResponse([]byte(`[{"date":"2026-01-01"}]`))
	assert.Error(t, err, "a non-empty top-level array is not a known format")
}

func TestIsUnknownClaudeCommand(t *testing.T) {
	mk := func(stderr string) error {
		return &CommandError{Err: errors.New("exit status 1"), Stderr: stderr}
	}
	assert.True(t, isUnknownClaudeCommand(mk("Error: Command not found: claude\n    at cli (...)")))
	assert.True(t, isUnknownClaudeCommand(mk("Unknown command: 'claude'")))
	assert.True(t, isUnknownClaudeCommand(mk("unknown subcommand claude")))

	assert.False(t, isUnknownClaudeCommand(mk("env: node: No such file or directory")))
	assert.False(t, isUnknownClaudeCommand(mk("/bin/sh: node: command not found")))
	assert.False(t, isUnknownClaudeCommand(errors.New("Command not found: claude")), "only process failures count")
}

// doctor's .app probe uses the same detection.
func TestProbeCCUsage_UsesClaudeReportWithFallback(t *testing.T) {
	f := newFakeCCUsage(t, unknownClaudeV17, fmt.Sprintf("echo '%s'", todayRow(1.0)))
	require.NoError(t, ProbeCCUsage(f.path, LaunchServicesPath, 10*time.Second))
	assert.Equal(t, []string{"claude daily --json", "daily --json"}, f.calls(t))
}
