package tray

import (
	"errors"
	"fmt"
	"time"

	"github.com/getlantern/systray"

	"cc-dailyuse-bar/src/lib"
	"cc-dailyuse-bar/src/models"
	"cc-dailyuse-bar/src/services"
)

// Runner handles the system tray UI and logic
type Runner struct {
	config       *models.Config
	usageService *services.UsageService
	menuItems    []*systray.MenuItem
	logger       *lib.Logger
	stopFallback chan struct{} // signals the fallback polling goroutine to stop
}

// NewRunner creates a new instance of Runner
func NewRunner(config *models.Config, usageService *services.UsageService) *Runner {
	return &Runner{
		config:       config,
		usageService: usageService,
		menuItems:    make([]*systray.MenuItem, 0),
		logger:       lib.NewLogger("tray-runner"),
	}
}

// Run starts the system tray application
// This blocks until the application exits
func (tr *Runner) Run() {
	systray.Run(tr.onReady, tr.onExit)
}

func (tr *Runner) emojiForStatus(status models.AlertStatus) string {
	switch status {
	case models.Green:
		return "🟢"
	case models.Yellow:
		return "🟡"
	case models.Red:
		return "🔴"
	case models.Unknown:
		return "⚪️"
	default:
		return "⚪️"
	}
}

func (tr *Runner) onReady() {
	systray.SetTitle("CC Loading...")
	systray.SetTooltip("Claude Code Daily Usage Monitor")

	// Create placeholder menu items (will be dynamically updated)
	for i := 0; i < 10; i++ {
		tr.menuItems = append(tr.menuItems, systray.AddMenuItem("Loading...", "Loading..."))
	}

	systray.AddSeparator()
	mSettings := systray.AddMenuItem("Settings", "Open settings")
	systray.AddSeparator()
	mQuit := systray.AddMenuItem("Quit", "Quit the application")

	// Initial update
	tr.updateStatus()

	// Use the service's polling mechanism
	err := tr.usageService.StartPolling(tr.config.UpdateInterval, func(state *models.UsageState, err error) {
		tr.updateUIFromState(state, err)
	})
	if err != nil {
		tr.logger.Warn("Failed to start polling, falling back to manual updates", map[string]interface{}{
			"error": err.Error(),
		})
		tr.stopFallback = make(chan struct{})
		go func() {
			ticker := time.NewTicker(time.Duration(tr.config.UpdateInterval) * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					tr.updateStatus()
				case <-tr.stopFallback:
					return
				}
			}
		}()
	}

	// Handle menu clicks in a separate goroutine
	go func() {
		for {
			select {
			case <-mSettings.ClickedCh:
				tr.showSettings()
			case <-mQuit.ClickedCh:
				systray.Quit()
				return
			}
		}
	}()
}

// updateUIFromState renders a polled state. err is the error from the same
// update (nil on success); when ccusage itself failed, its stderr is shown
// so the cause stays visible on every poll, not only the first update.
func (tr *Runner) updateUIFromState(state *models.UsageState, err error) {
	title, items := tr.displayForState(state, err)
	systray.SetTitle(title)
	tr.updateMenuItems(items)
}

// displayForState returns the tray title and menu lines for state, where err
// is the error from the same update (nil on success). Kept free of systray
// calls so it can be unit tested.
func (tr *Runner) displayForState(state *models.UsageState, err error) (string, []string) {
	if state == nil {
		return "CC Error", []string{"❌ No data available"}
	}

	if !state.IsAvailable {
		return "CC ⚪️ Unknown", []string{unavailableMenuText(err)}
	}

	// Recompute status from thresholds before reading it — otherwise a stale
	// Unknown carried over from a prior tick would short-circuit the display.
	state.UpdateStatus(tr.config.YellowThreshold, tr.config.RedThreshold)
	emoji := tr.emojiForStatus(state.Status)

	return fmt.Sprintf("CC %s $%.2f", emoji, state.DailyCost), []string{
		fmt.Sprintf("💰 Daily Cost: $%.2f", state.DailyCost),
		fmt.Sprintf("🎯 API Calls: %d", state.DailyCount),
		fmt.Sprintf("📅 Last Update: %s", state.LastUpdate.Format("2006-01-02 15:04:05")),
	}
}

func (tr *Runner) updateStatus() {
	// Force a fresh update from ccusage
	title, items := tr.displayForUpdate(tr.usageService.UpdateUsage())
	systray.SetTitle(title)
	tr.updateMenuItems(items)
}

// displayForUpdate maps the result of a forced UpdateUsage call to the tray
// title and menu lines, logging when the update failed.
func (tr *Runner) displayForUpdate(usage *models.UsageState, err error) (string, []string) {
	if err != nil {
		tr.logger.Error("Error getting usage data", map[string]interface{}{
			"error": err.Error(),
		})
		return "CC Error", []string{failureMenuText(err)}
	}
	return tr.displayForState(usage, nil)
}

// maxMenuErrorLength keeps the error menu item readable in the macOS menu bar.
const maxMenuErrorLength = 80

// failureMenuText builds the menu line for a failed update. When ccusage ran
// but exited non-zero, it shows the child's stderr (for example
// "env: node: No such file or directory") so the cause is visible without
// digging through logs.
func failureMenuText(err error) string {
	if text, ok := commandFailureText(err); ok {
		return text
	}
	return "❌ Failed to fetch data"
}

// unavailableMenuText is the menu line for an unavailable polled state:
// ccusage's stderr when the command failed, otherwise a generic message.
func unavailableMenuText(err error) string {
	if text, ok := commandFailureText(err); ok {
		return text
	}
	return "⚠️ Usage data unavailable"
}

func commandFailureText(err error) (string, bool) {
	var cmdErr *services.CommandError
	if !errors.As(err, &cmdErr) {
		return "", false
	}
	detail := []rune(cmdErr.Detail())
	if len(detail) > maxMenuErrorLength {
		detail = append(detail[:maxMenuErrorLength-1], '…')
	}
	return "❌ ccusage failed: " + string(detail), true
}

func (tr *Runner) updateMenuItems(info []string) {
	for i, item := range tr.menuItems {
		if i < len(info) {
			if info[i] == "" {
				item.Hide()
			} else {
				item.Show()
				item.SetTitle(info[i])
			}
		} else {
			item.Hide()
		}
	}
}

func (tr *Runner) showSettings() {
	// Show settings in the tray title temporarily
	settingsTitle := fmt.Sprintf("Settings: %ds, $%.1f/$%.1f",
		tr.config.UpdateInterval, tr.config.YellowThreshold, tr.config.RedThreshold)
	systray.SetTitle(settingsTitle)

	// Log full settings
	tr.logger.Info("Current Settings", map[string]interface{}{
		"ccusage_path":     tr.config.CCUsagePath,
		"update_interval":  tr.config.UpdateInterval,
		"yellow_threshold": tr.config.YellowThreshold,
		"red_threshold":    tr.config.RedThreshold,
		"debug_level":      tr.config.DebugLevel,
	})

	// Reset title after 3 seconds
	go func() {
		time.Sleep(3 * time.Second)
		// Get current usage to restore proper title
		usage, err := tr.usageService.GetDailyUsage()
		if err == nil && usage != nil && usage.IsAvailable {
			// Recalculate status before reading it to avoid stale emoji
			usage.UpdateStatus(tr.config.YellowThreshold, tr.config.RedThreshold)
			emoji := tr.emojiForStatus(usage.Status)
			systray.SetTitle(fmt.Sprintf("CC %s $%.2f", emoji, usage.DailyCost))
		} else {
			systray.SetTitle("CC Loading...")
		}
	}()
}

func (tr *Runner) onExit() {
	// Stop the fallback polling goroutine if it's running
	if tr.stopFallback != nil {
		close(tr.stopFallback)
	}

	// Ensure background goroutines stop cleanly
	if tr.usageService != nil {
		tr.usageService.StopPolling()
		tr.usageService.StopDailyResetMonitor()
	}
}
