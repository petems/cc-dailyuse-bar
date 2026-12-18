package services

import (
	"errors"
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

func pathFromEnv(t *testing.T, env []string) string {
	t.Helper()
	var found []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			found = append(found, strings.TrimPrefix(kv, "PATH="))
		}
	}
	require.Len(t, found, 1, "expected exactly one PATH entry in env")
	return found[0]
}

func TestCCUsageCommandEnv_AppendsFallbacksAndDedupes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = []string{"/opt/homebrew/bin", "/usr/local/bin"}
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	base := []string{"HOME=/home/x", "PATH=/usr/bin:/bin:/opt/homebrew/bin", "FOO=bar"}
	env := ccusageCommandEnv("/opt/nvm/bin/ccusage", base)

	assert.Contains(t, env, "HOME=/home/x")
	assert.Contains(t, env, "FOO=bar")

	// Inherited entries keep their order and precedence; fallbacks go last.
	got := strings.Split(pathFromEnv(t, env), ":")
	want := []string{"/usr/bin", "/bin", "/opt/homebrew/bin", "/opt/nvm/bin"}
	if runtime.GOOS == "darwin" {
		want = append(want, "/usr/local/bin")
	}
	assert.Equal(t, want, got)
}

func TestCCUsageCommandEnv_NoInheritedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	// Exact match: nothing from the host PATH may leak in when base has none.
	env := ccusageCommandEnv("/some/dir/ccusage", []string{"HOME=/h"})
	assert.Equal(t, "/some/dir", pathFromEnv(t, env))
}

// writeShebangCCUsage creates a fake ccusage script whose shebang uses
// `#!/usr/bin/env <interp>`, mimicking npm's `#!/usr/bin/env node`. The
// interpreter is a shell script placed in interpDir that prints valid JSON.
func writeShebangCCUsage(t *testing.T, binDir, interpDir string) string {
	t.Helper()
	const interp = "ccfakenode"
	interpScript := "#!/bin/sh\necho '{\"daily\":[],\"totals\":{\"totalTokens\":0,\"totalCost\":0}}'\n"
	require.NoError(t, os.WriteFile(filepath.Join(interpDir, interp), []byte(interpScript), 0o755)) //nolint:gosec // test fixture must be executable
	ccusage := filepath.Join(binDir, "ccusage")
	require.NoError(t, os.WriteFile(ccusage, []byte("#!/usr/bin/env "+interp+"\n"), 0o755)) //nolint:gosec // test fixture must be executable
	return ccusage
}

func TestProbeCCUsage_ShebangInterpreterBesideBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	dir := t.TempDir()
	ccusage := writeShebangCCUsage(t, dir, dir)

	// Under the LaunchServices PATH the interpreter is only reachable because
	// the binary's own directory is prepended to the child's PATH.
	assert.NoError(t, ProbeCCUsage(ccusage, LaunchServicesPath, 10*time.Second))
}

func TestProbeCCUsage_InterpreterMissingSurfacesStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	binDir, interpDir := t.TempDir(), t.TempDir()
	ccusage := writeShebangCCUsage(t, binDir, interpDir)

	err := ProbeCCUsage(ccusage, LaunchServicesPath, 10*time.Second)
	require.Error(t, err)

	var cmdErr *CommandError
	require.True(t, errors.As(err, &cmdErr), "expected CommandError, got %T", err)
	assert.Contains(t, cmdErr.Detail(), "ccfakenode")
	assert.Contains(t, err.Error(), "ccfakenode")
}

func TestUsageService_ExecuteCCUsage_StrippedInheritedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	dir := t.TempDir()
	ccusage := writeShebangCCUsage(t, dir, dir)
	t.Setenv("PATH", LaunchServicesPath)

	us := newTestUsageService()
	us.ccusagePath = ccusage
	out, err := us.executeCCUsage()
	require.NoError(t, err)
	assert.Contains(t, string(out), `"daily"`)
}

func TestCommandError_Detail(t *testing.T) {
	base := errors.New("exit status 127")
	assert.Equal(t, "env: node: No such file or directory",
		(&CommandError{Err: base, Stderr: "env: node: No such file or directory\nmore"}).Detail())
	assert.Equal(t, "exit status 127", (&CommandError{Err: base}).Detail())
	assert.Equal(t, "exit status 127", (&CommandError{Err: base}).Error())
	assert.ErrorIs(t, &CommandError{Err: base}, base)
}

func TestCCUsageCommandEnv_RelativeBinaryDirMadeAbsolute(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	cwd, err := os.Getwd()
	require.NoError(t, err)
	env := ccusageCommandEnv(filepath.Join("bin", "ccusage"), []string{"PATH=/usr/bin"})
	assert.Equal(t, "/usr/bin:"+filepath.Join(cwd, "bin"), pathFromEnv(t, env))
}

// doctor must resolve a bare ccusage name the way the app would under the
// .app PATH, not reuse the shell's resolution. Otherwise an nvm-only install
// reports "App launch: OK" while the app can't find ccusage at all.
func TestProbeCCUsage_BareNameOnlyOnShellPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	dir := t.TempDir()
	writeShebangCCUsage(t, dir, dir)
	t.Setenv("PATH", dir+":"+LaunchServicesPath) // shell PATH can find it

	err := ProbeCCUsage("ccusage", LaunchServicesPath, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not found on PATH")
}

func TestProbeCCUsage_BareNameViaHomebrewFallback(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Homebrew fallback only applies on macOS")
	}
	dir := t.TempDir()
	writeShebangCCUsage(t, dir, dir)
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = []string{dir}
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	assert.NoError(t, ProbeCCUsage("ccusage", LaunchServicesPath, 10*time.Second))
}

func TestResolveCCUsagePathIn(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	dir := t.TempDir()
	bin := writeShebangCCUsage(t, dir, dir)

	got, err := resolveCCUsagePathIn("ccusage", "/nonexistent:"+dir)
	require.NoError(t, err)
	assert.Equal(t, bin, got)

	got, err = resolveCCUsagePathIn(bin, LaunchServicesPath) // absolute path kept as-is
	require.NoError(t, err)
	assert.Equal(t, bin, got)

	_, err = resolveCCUsagePathIn(filepath.Join(dir, "missing"), LaunchServicesPath)
	assert.Error(t, err)

	_, err = resolveCCUsagePathIn("", LaunchServicesPath)
	assert.Error(t, err)
}

// The polling callback must receive the update's error so the tray can show
// ccusage's stderr on every tick, not just the initial update.
func TestStartPolling_CallbackReceivesCommandError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	script := filepath.Join(t.TempDir(), "ccusage")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\necho 'env: node: No such file or directory' >&2\nexit 127\n"), 0o755)) //nolint:gosec // test fixture must be executable

	service := newTestUsageService()
	service.ccusagePath = script

	got := make(chan error, 1)
	require.NoError(t, service.StartPolling(1, func(_ *models.UsageState, err error) {
		select {
		case got <- err:
		default:
		}
	}))
	t.Cleanup(service.StopPolling)

	select {
	case err := <-got:
		var cmdErr *CommandError
		require.True(t, errors.As(err, &cmdErr), "expected CommandError, got %v", err)
		assert.Equal(t, "env: node: No such file or directory", cmdErr.Detail())
	case <-time.After(10 * time.Second):
		t.Fatal("polling callback not called")
	}
}

// A node on the inherited PATH (e.g. from nvm) must win over a node sitting
// next to ccusage or in a Homebrew fallback dir.
func TestRunCCUsage_InheritedInterpreterWins(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	binDir, userDir := t.TempDir(), t.TempDir()
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = []string{binDir}
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	ccusage := filepath.Join(binDir, "ccusage")
	require.NoError(t, os.WriteFile(ccusage, []byte("#!/usr/bin/env ccfakenode\n"), 0o755))                            //nolint:gosec // test fixture must be executable
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "ccfakenode"), []byte("#!/bin/sh\necho fallback\n"), 0o755)) //nolint:gosec // test fixture must be executable
	require.NoError(t, os.WriteFile(filepath.Join(userDir, "ccfakenode"), []byte("#!/bin/sh\necho user\n"), 0o755))    //nolint:gosec // test fixture must be executable

	out, err := runCCUsage(t.Context(), ccusage, []string{"PATH=" + userDir + ":" + LaunchServicesPath}, reportLegacyDaily.args())
	require.NoError(t, err)
	assert.Equal(t, "user", strings.TrimSpace(string(out)))
}

// A zero exit with output the poller can't parse must fail the probe, or
// doctor would report "App launch: OK" while the tray shows Unknown.
func TestProbeCCUsage_MalformedOutputFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX-only")
	}
	ccusage := filepath.Join(t.TempDir(), "ccusage")
	require.NoError(t, os.WriteFile(ccusage, []byte("#!/bin/sh\necho 'not json'\n"), 0o755)) //nolint:gosec // test fixture must be executable

	err := ProbeCCUsage(ccusage, LaunchServicesPath, 10*time.Second)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "can't parse")
}

// An empty PATH component means "current directory" on POSIX. It must be
// kept, so augmenting PATH never removes a lookup location the user had.
func TestCCUsageCommandEnv_PreservesEmptyInheritedComponent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	env := ccusageCommandEnv("/opt/x/ccusage", []string{"PATH=:/usr/bin:/bin"})
	assert.Equal(t, ":/usr/bin:/bin:/opt/x", pathFromEnv(t, env))

	// An empty or absent PATH must not gain a current-directory entry.
	env = ccusageCommandEnv("/opt/x/ccusage", []string{"PATH="})
	assert.Equal(t, "/opt/x", pathFromEnv(t, env))
	env = ccusageCommandEnv("/opt/x/ccusage", nil)
	assert.Equal(t, "/opt/x", pathFromEnv(t, env))
}

// End to end: an interpreter found only via the empty (cwd) component keeps
// working once PATH is augmented.
func TestRunCCUsage_EmptyComponentFindsInterpreterInCwd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shebang scripts are POSIX-only")
	}
	orig := homebrewFallbackDirs
	homebrewFallbackDirs = nil
	t.Cleanup(func() { homebrewFallbackDirs = orig })

	binDir, cwd := t.TempDir(), t.TempDir()
	ccusage := filepath.Join(binDir, "ccusage")
	require.NoError(t, os.WriteFile(ccusage, []byte("#!/usr/bin/env ccfakenode\n"), 0o755))                         //nolint:gosec // test fixture must be executable
	require.NoError(t, os.WriteFile(filepath.Join(cwd, "ccfakenode"), []byte("#!/bin/sh\necho from-cwd\n"), 0o755)) //nolint:gosec // test fixture must be executable
	t.Chdir(cwd)

	out, err := runCCUsage(t.Context(), ccusage, []string{"PATH=:" + LaunchServicesPath}, reportLegacyDaily.args())
	require.NoError(t, err)
	assert.Equal(t, "from-cwd", strings.TrimSpace(string(out)))
}
