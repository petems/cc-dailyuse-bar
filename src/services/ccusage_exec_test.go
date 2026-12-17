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

func TestCCUsageCommandEnv_PrependsBinaryDirAndDedupes(t *testing.T) {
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

	got := strings.Split(pathFromEnv(t, env), ":")
	want := []string{"/opt/nvm/bin"}
	if runtime.GOOS == "darwin" {
		want = append(want, "/opt/homebrew/bin", "/usr/local/bin", "/usr/bin", "/bin")
	} else {
		want = append(want, "/usr/bin", "/bin", "/opt/homebrew/bin")
	}
	assert.Equal(t, want, got)
}

func TestCCUsageCommandEnv_NoInheritedPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX path layout")
	}
	env := ccusageCommandEnv("/some/dir/ccusage", []string{"HOME=/h"})
	assert.True(t, strings.HasPrefix(pathFromEnv(t, env), "/some/dir"))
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
