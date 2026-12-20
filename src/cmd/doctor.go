package cmd

import (
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/spf13/cobra"

	"cc-dailyuse-bar/src/models"
	"cc-dailyuse-bar/src/services"
)

var doctorCmd = &cobra.Command{
	Use:     "doctor",
	Aliases: []string{"status"},
	Short:   "Check the health of the application and dependencies",
	RunE: func(cmd *cobra.Command, args []string) error {
		fmt.Fprintln(cmd.OutOrStdout(), "Running health checks...")
		hasWarnings := false

		svc := services.NewConfigService()
		if cfgFile != "" {
			svc.SetConfigPath(cfgFile)
		}

		// 1. Config Check
		config, err := svc.Load()
		if err != nil {
			return fmt.Errorf("config: failed to load configuration from %q; fix the file or run 'cc-dailyuse-bar config init --force' to reset to defaults: %w",
				svc.GetConfigPath(), err)
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Config: Valid (loaded from %s)\n", svc.GetConfigPath())

		// 2. Binary Check — uses the same resolver the running tray uses
		// (PATH lookup, with macOS Homebrew fallback for bare names) so
		// `doctor` matches runtime behaviour. Without this, the tray could
		// fail when launched from /Applications under launchd's stripped
		// PATH while doctor (run from a shell) reports everything fine.
		path, fallback, err := services.ResolveCCUsagePath(config.CCUsagePath)
		if err != nil {
			return fmt.Errorf("binary: 'ccusage' not found at %q; install ccusage or set 'ccusage_path' to an absolute path in config: %w", config.CCUsagePath, err)
		}

		// On non-Windows, verify the file is executable via permission bits.
		// On Windows, executability is determined by file extension and PATHEXT,
		// so LookPath success is sufficient.
		if runtime.GOOS != "windows" {
			info, statErr := os.Stat(path)
			if statErr != nil {
				return fmt.Errorf("binary: '%s' is not accessible: %w", path, statErr)
			}
			if info.Mode()&0111 == 0 {
				return fmt.Errorf("binary: '%s' is not executable", path)
			}
		}
		fmt.Fprintf(cmd.OutOrStdout(), "Binary: Found at '%s'\n", path)
		if fallback {
			fmt.Fprintf(cmd.OutOrStdout(),
				"Binary: WARNING — resolved via Homebrew fallback because %q is not on PATH.\n"+
					"        macOS .app bundles launched from /Applications run with a minimal PATH\n"+
					"        (no /opt/homebrew/bin), so set 'ccusage_path: %s' in config to be safe.\n",
				config.CCUsagePath, path)
			hasWarnings = true
		}

		// 3. LaunchServices Check (macOS only) — doctor runs from a shell with
		// the user's full PATH, but an .app launched from /Applications gets
		// PATH=/usr/bin:/bin:/usr/sbin:/sbin. Re-run ccusage under that PATH
		// so problems like `env: node: No such file or directory` show here.
		if runtime.GOOS == "darwin" {
			timeout := time.Duration(config.CmdTimeout) * time.Second
			if probeErr := services.ProbeCCUsage(config.CCUsagePath, services.LaunchServicesPath, timeout); probeErr != nil {
				fmt.Fprintf(cmd.OutOrStdout(),
					"App launch: WARNING — ccusage fails under the minimal PATH macOS gives .app bundles (%s):\n"+
						"        %v\n"+
						"        The menu bar app will show 'CC Error' when launched from /Applications.\n"+
						"        Set 'ccusage_path' to an absolute path (currently %q; shell resolves it to %s),\n"+
						"        make sure 'node' is in the same directory as ccusage or in /opt/homebrew/bin or /usr/local/bin,\n"+
						"        or set the launchd user PATH: sudo launchctl config user path \"<dir-with-node>:%s\"\n",
					services.LaunchServicesPath, probeErr, config.CCUsagePath, path, services.LaunchServicesPath)
				hasWarnings = true
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "App launch: OK (ccusage runs under the minimal .app PATH)")
			}
		}

		// 4. Connectivity Check (One-shot poll)
		fmt.Fprintf(cmd.OutOrStdout(), "Connectivity: Testing API connection (timeout: %ds)...\n", config.CmdTimeout)
		usageService := services.NewUsageService(config)

		state, err := usageService.UpdateUsage()
		if err != nil {
			return fmt.Errorf("connectivity: failed to fetch usage data: %w", err)
		}

		if state.Status == models.Unknown && !state.IsAvailable {
			fmt.Fprintln(cmd.OutOrStdout(), "Connectivity: Data unavailable (API returned no data)")
			hasWarnings = true
		} else if state.DailyCost == 0 && state.DailyCount == 0 {
			fmt.Fprintln(cmd.OutOrStdout(), "Connectivity: Success! (no usage recorded today yet)")
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Connectivity: Success! (Cost: $%.2f, Count: %d)\n", state.DailyCost, state.DailyCount)
		}

		// 5. Report command — ccusage v19+ needs `ccusage claude daily` for a
		// Claude Code-only total; older versions only have `ccusage daily`.
		if usageService.ClaudeOnlyReport() {
			fmt.Fprintf(cmd.OutOrStdout(), "Report: %s (Claude Code only)\n", usageService.ReportCommand())
		} else {
			fmt.Fprintf(cmd.OutOrStdout(),
				"Report: %s (this ccusage has no 'claude' subcommand; on ccusage v18 and earlier\n"+
					"        'daily' covers Claude Code only)\n", usageService.ReportCommand())
		}

		if hasWarnings {
			fmt.Fprintln(cmd.OutOrStdout(), "\nSome checks had warnings.")
		} else {
			fmt.Fprintln(cmd.OutOrStdout(), "\nAll checks passed!")
		}
		return nil
	},
}

func init() {
	RootCmd.AddCommand(doctorCmd)
}
