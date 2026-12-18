package services

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

// runCCUsage executes `ccusage daily --json` at resolvedPath with an
// environment derived from baseEnv (see ccusageCommandEnv).
func runCCUsage(ctx context.Context, resolvedPath string, baseEnv []string) ([]byte, error) {
	// Running a non-literal command is this app's purpose: resolvedPath is the
	// user's own ccusage_path from their config file (resolved by
	// ResolveCCUsagePath), so anyone who can change it can already run code as
	// that user. The arguments are fixed and no shell is involved, so nothing
	// can be injected. Reviewed audit finding; see PR #48.
	// nosemgrep: go.lang.security.audit.dangerous-exec-command
	cmd := exec.CommandContext(ctx, resolvedPath, "daily", "--json")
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
	output, err := runCCUsage(ctx, resolved, base)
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
