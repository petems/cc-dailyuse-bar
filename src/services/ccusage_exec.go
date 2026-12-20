package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// LaunchServicesPath is the minimal PATH macOS LaunchServices hands to .app
// bundles started from Finder, Spotlight or Login Items.
const LaunchServicesPath = "/usr/bin:/bin:/usr/sbin:/sbin"

// CommandError is returned when the ccusage process starts but fails. It
// keeps the child's stderr so the tray can show the real cause (for example
// "env: node: No such file or directory") instead of a generic failure.
type CommandError struct {
	Err    error
	Stderr string
}

func (e *CommandError) Error() string {
	if e.Stderr == "" {
		return e.Err.Error()
	}
	return fmt.Sprintf("%v: %s", e.Err, e.Stderr)
}

func (e *CommandError) Unwrap() error { return e.Err }

// Detail returns a short, single-line description suitable for a menu item:
// the first line of stderr when present, otherwise the underlying error.
func (e *CommandError) Detail() string {
	if line := firstLine(e.Stderr); line != "" {
		return line
	}
	return e.Err.Error()
}

// ccusageCommandEnv returns base with PATH augmented so that script shebangs
// such as `#!/usr/bin/env node` work under a stripped PATH. The inherited
// PATH keeps precedence, so a node chosen by the user's version manager
// (nvm, volta, mise) still wins. The resolved binary's directory (npm and
// Homebrew install node alongside it) and, on macOS, the Homebrew dirs are
// appended only as fallbacks. Duplicates are removed, keeping the first
// occurrence.
func ccusageCommandEnv(resolvedPath string, base []string) []string {
	var extra []string
	// Make the binary's dir absolute so a relative ccusage_path (resolved
	// against the process cwd) still puts its sibling node on PATH.
	if dir, err := filepath.Abs(filepath.Dir(resolvedPath)); err == nil {
		extra = append(extra, dir)
	}
	if runtime.GOOS == "darwin" {
		extra = append(extra, homebrewFallbackDirs...)
	}

	env := make([]string, 0, len(base)+1)
	inherited := ""
	for _, kv := range base {
		key, value, _ := strings.Cut(kv, "=")
		if isPathKey(key) {
			inherited = value
			continue
		}
		env = append(env, kv)
	}

	sep := string(os.PathListSeparator)
	seen := make(map[string]bool)
	var dirs []string
	// filepath.SplitList returns nothing for an empty PATH, but keeps empty
	// components of a non-empty one. On POSIX an empty component means the
	// current directory, so it is kept (once, like any duplicate) to leave
	// the inherited lookup behaviour unchanged.
	for _, d := range filepath.SplitList(inherited) {
		if !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}
	for _, d := range extra {
		if d != "" && !seen[d] {
			seen[d] = true
			dirs = append(dirs, d)
		}
	}

	return append(env, "PATH="+strings.Join(dirs, sep))
}

func isPathKey(key string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(key, "PATH")
	}
	return key == "PATH"
}

// reportMode is the ccusage command used for the daily report.
type reportMode int

const (
	// reportUnknown means the command hasn't been detected yet.
	reportUnknown reportMode = iota
	// reportClaudeDaily is `ccusage claude daily --json` (ccusage v19+). On
	// those versions plain `ccusage daily` is a unified report that adds up
	// every coding agent (Codex, Gemini, ...), so the claude subcommand is the
	// only Claude Code-only report.
	reportClaudeDaily
	// reportLegacyDaily is `ccusage daily --json`, used only when ccusage has
	// no claude subcommand (v18 and earlier), where daily is Claude-only.
	reportLegacyDaily
)

func (m reportMode) args() []string {
	switch m {
	case reportClaudeDaily:
		return []string{"claude", "daily", "--json"}
	case reportLegacyDaily:
		return []string{"daily", "--json"}
	default:
		return nil
	}
}

func (m reportMode) String() string {
	if m == reportUnknown {
		return "not detected yet"
	}
	return "ccusage " + strings.Join(m.args(), " ")
}

// unknownClaudeCommand matches ccusage's error for a missing claude
// subcommand, e.g. v17's "Error: Command not found: claude".
var unknownClaudeCommand = regexp.MustCompile(`(?i)(command not found|unknown (sub)?command)\W+claude\b`)

// isUnknownClaudeCommand reports whether err means this ccusage has no
// claude subcommand. Anything else (timeouts, a missing node) must not
// trigger the fallback, or a transient failure on v19+ would switch to the
// all-agents report.
func isUnknownClaudeCommand(err error) bool {
	var cmdErr *CommandError
	return errors.As(err, &cmdErr) && unknownClaudeCommand.MatchString(cmdErr.Stderr)
}

// errUnifiedLegacyReport is returned when `ccusage daily` prints the unified
// (all-agents) report even though ccusage has no claude subcommand, so no
// Claude Code-only report is available from this install.
var errUnifiedLegacyReport = errors.New("ccusage daily returned a multi-agent report but this ccusage has no 'claude' subcommand; can't get Claude Code-only usage")

// runDailyReport runs the Claude Code-only daily report. cachedMode is reused
// only when cachedKey still matches the install (see reportCacheKey), purely
// to save a process; otherwise the command is detected again. It returns the
// output, the mode that produced it and the install key that mode belongs to.
//
// Correctness doesn't depend on the key: version-manager shims (volta, mise,
// asdf) and wrapper scripts keep the same path and mtime while the ccusage
// behind them changes. So every `ccusage daily` result is checked with
// isUnifiedReport, and an all-agents report (ccusage v19+) is discarded and
// the command re-detected.
func runDailyReport(ctx context.Context, resolvedPath string, baseEnv []string, cachedMode reportMode, cachedKey string) ([]byte, reportMode, string, error) {
	key := reportCacheKey(resolvedPath)
	mode := reportUnknown
	if key != "" && key == cachedKey {
		mode = cachedMode
	}

	output, used, err := runReportOnce(ctx, resolvedPath, baseEnv, mode)
	if err != nil || used != reportLegacyDaily || !isUnifiedReport(output) {
		return output, used, key, err
	}

	// `daily` produced the all-agents report: ccusage was upgraded (possibly
	// behind an unchanged shim, or mid-run). Detect again from scratch.
	key = reportCacheKey(resolvedPath)
	output, used, err = runReportOnce(ctx, resolvedPath, baseEnv, reportUnknown)
	if err == nil && used == reportLegacyDaily && isUnifiedReport(output) {
		return nil, reportUnknown, "", errUnifiedLegacyReport
	}
	return output, used, key, err
}

// isUnifiedReport reports whether output looks like ccusage v19+'s unified
// daily report, which adds up every coding agent, rather than the Claude
// Code-only report. v19's unified report is {"type":"daily","data":[...]};
// v20's rows carry agent, metadata and period. The Claude-only report (from
// `ccusage claude daily`, or `ccusage daily` on v18 and earlier) has none of
// these. Output that isn't a JSON object is left to the parser to reject.
func isUnifiedReport(output []byte) bool {
	trimmed := bytes.TrimSpace(output)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var probe struct {
		Type  json.RawMessage              `json:"type"`
		Data  json.RawMessage              `json:"data"`
		Daily []map[string]json.RawMessage `json:"daily"`
	}
	if err := json.Unmarshal(trimmed, &probe); err != nil {
		return false
	}
	if probe.Type != nil || probe.Data != nil {
		return true
	}
	for _, row := range probe.Daily {
		for _, field := range []string{"agent", "agents", "metadata", "period"} {
			if _, ok := row[field]; ok {
				return true
			}
		}
	}
	return false
}

// runReportOnce runs the report for mode. With mode == reportUnknown it
// detects the command: it tries `ccusage claude daily` and falls back to
// `ccusage daily` only when ccusage says the claude subcommand doesn't exist.
func runReportOnce(ctx context.Context, resolvedPath string, baseEnv []string, mode reportMode) ([]byte, reportMode, error) {
	if mode != reportUnknown {
		output, err := runCCUsage(ctx, resolvedPath, baseEnv, mode.args())
		return output, mode, err
	}

	output, err := runCCUsage(ctx, resolvedPath, baseEnv, reportClaudeDaily.args())
	if err == nil {
		return output, reportClaudeDaily, nil
	}
	if !isUnknownClaudeCommand(err) {
		return output, reportUnknown, err
	}

	output, err = runCCUsage(ctx, resolvedPath, baseEnv, reportLegacyDaily.args())
	if err != nil {
		return output, reportUnknown, err
	}
	return output, reportLegacyDaily, nil
}

// reportCacheKey identifies the ccusage install a detected reportMode belongs
// to: its resolved path plus the target file's modification time, so an
// upgrade (which replaces the file) triggers detection again. Returns "" when
// the file can't be read; callers then don't reuse a cached mode.
func reportCacheKey(resolvedPath string) string {
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s|%d", resolvedPath, info.ModTime().UnixNano())
}

// runCCUsage executes ccusage at resolvedPath with args and an environment
// derived from baseEnv (see ccusageCommandEnv).
func runCCUsage(ctx context.Context, resolvedPath string, baseEnv, args []string) ([]byte, error) {
	// Running a non-literal command is this app's purpose: resolvedPath is the
	// user's own ccusage_path from their config file (resolved by
	// ResolveCCUsagePath), so anyone who can change it can already run code as
	// that user. args always come from reportMode's fixed lists and no shell is
	// involved, so nothing can be injected. Reviewed audit finding; see PR #48.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command
	cmd := exec.CommandContext(ctx, resolvedPath, args...)
	cmd.Env = ccusageCommandEnv(resolvedPath, baseEnv)
	output, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return output, &CommandError{Err: err, Stderr: strings.TrimSpace(string(exitErr.Stderr))}
		}
		return output, err
	}
	return output, nil
}

// ProbeCCUsage simulates the app being launched with PATH=pathValue: it
// resolves configured the way the app would under that PATH (including the
// macOS Homebrew fallback for bare names), then runs it with the same
// environment the tray uses. `doctor` calls it with LaunchServicesPath so it
// catches both "ccusage not found" and "node not found" under the .app PATH.
func ProbeCCUsage(configured, pathValue string, timeout time.Duration) error {
	resolved, err := resolveCCUsagePathIn(configured, pathValue)
	if err != nil {
		return err
	}

	base := make([]string, 0, len(os.Environ())+1)
	for _, kv := range os.Environ() {
		if key, _, _ := strings.Cut(kv, "="); isPathKey(key) {
			continue
		}
		base = append(base, kv)
	}
	base = append(base, "PATH="+pathValue)

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	output, _, _, err := runDailyReport(ctx, resolved, base, reportUnknown, "")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("ccusage timed out after %s", timeout)
		}
		return err
	}
	// A zero exit isn't enough: the app-selected ccusage may differ from the
	// shell's and print output the poller can't use. Parse it the same way.
	if _, err := parseCCUsageResponse(output); err != nil {
		return fmt.Errorf("ccusage at %s printed output the app can't parse: %w", resolved, err)
	}
	return nil
}

// resolveCCUsagePathIn mirrors ResolveCCUsagePath, but searches pathValue
// instead of the current process PATH. Names containing a separator are
// used as given, as exec.LookPath does.
func resolveCCUsagePathIn(configured, pathValue string) (string, error) {
	if configured == "" {
		return "", errors.New("ccusage path is empty")
	}
	if strings.ContainsRune(configured, filepath.Separator) || strings.ContainsRune(configured, '/') {
		if isExecutableFile(configured) {
			return configured, nil
		}
		return "", fmt.Errorf("%q is not an executable file", configured)
	}

	dirs := filepath.SplitList(pathValue)
	if runtime.GOOS == "darwin" {
		dirs = append(dirs, homebrewFallbackDirs...)
	}
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		if candidate := filepath.Join(dir, configured); isExecutableFile(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%q not found on PATH %s or in the Homebrew fallback dirs", configured, pathValue)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}
