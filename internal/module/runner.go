package module

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/garygentry/dotfiles/internal/config"
	"github.com/garygentry/dotfiles/internal/secrets"
	"github.com/garygentry/dotfiles/internal/state"
	"github.com/garygentry/dotfiles/internal/sysinfo"
	"github.com/garygentry/dotfiles/internal/template"
)

// ErrUserCancelled is returned when the user cancels an interactive prompt.
var ErrUserCancelled = errors.New("operation cancelled by user")

// MultiSelectOption represents a single option in a multi-select prompt.
type MultiSelectOption struct {
	Value       string
	Label       string
	Description string
}

// ProgressTracker is an opaque handle for tracking installation progress.
// The actual implementation is in the ui package to avoid import cycles.
type ProgressTracker interface{}

// ProgressSummary contains the final summary of module execution.
type ProgressSummary struct {
	Total     int
	Succeeded int
	Failed    int
	Skipped   int
	Duration  time.Duration
}

// RunnerUI is the subset of ui functionality that the module runner requires.
// Defining it as an interface inside the module package avoids the import
// cycle between the module and ui packages. The concrete *ui.UI type does
// not directly satisfy this interface because its spinner methods use the
// concrete *ui.Spinner type; use UIAdapter to bridge the gap.
type RunnerUI interface {
	Info(msg string)
	Warn(msg string)
	Error(msg string)
	Success(msg string)
	Debug(msg string)

	PromptInput(msg string, defaultVal string) (string, error)
	PromptConfirm(msg string, defaultVal bool) (bool, error)
	PromptChoice(msg string, options []string, defaultVal string) (string, error)

	StartSpinner(msg string) any
	StopSpinnerSuccess(s any, msg string)
	StopSpinnerFail(s any, msg string)
	StopSpinnerSkip(s any, msg string)

	PromptMultiSelect(msg string, options []MultiSelectOption, preSelected []string) ([]string, error)
	PrintCollapsedOutput(scriptName, output string)

	// Progress tracking
	StartProgressBar(total int) ProgressTracker
	UpdateProgress(p ProgressTracker, current int, moduleName string)
	RecordModuleTime(p ProgressTracker, duration time.Duration)
	FinishProgress(p ProgressTracker, summary *ProgressSummary)
}

// RunConfig holds all configuration needed by the module runner.
type RunConfig struct {
	SysInfo            *sysinfo.SystemInfo
	Config             *config.Config
	UI                 RunnerUI
	Secrets            secrets.Provider
	State              *state.Store
	DryRun             bool
	Unattended         bool
	FailFast           bool
	Verbose            bool
	ScriptTimeout      time.Duration   // Default timeout for scripts (0 = use default)
	Force              bool            // Force reinstall even if up-to-date
	SkipFailed         bool            // Skip modules that failed previously
	UpdateOnly         bool            // Only update existing modules, don't install new
	ExplicitModules    map[string]bool // Tracks which modules were explicitly selected (not auto-included)
	PromptDependencies bool            // Force prompts for auto-included dependencies
	Interactive        bool            // --interactive: re-ask prompts that have a saved answer
	Answers            *state.Answers  // saved interactive prompt answers (nil = none, nothing saved)
}

// ExecutionDecision represents the runner's decision about whether to execute a module.
type ExecutionDecision int

const (
	ExecutionSkip         ExecutionDecision = iota // Already up-to-date
	ExecutionInstallFresh                          // No previous state
	ExecutionInstallRetry                          // Failed previously
	ExecutionUpdateModule                          // Module changed
	ExecutionUpdateConfig                          // Config changed
	ExecutionForce                                 // --force flag
)

// RunResult captures the outcome of running a single module.
type RunResult struct {
	Module   *Module
	Success  bool
	Skipped  bool
	Error    error
	Duration time.Duration
	Notes    []string // Post-install notes to show: on first install, or when they changed
	// NotesHidden is set when the module has notes this run did not show,
	// because this machine has already seen them (`dotfiles notes` prints them).
	NotesHidden bool
}

// Run is the main entry point for executing an ordered set of modules.
// It iterates over plan.Modules, running each one and collecting results.
// If cfg.FailFast is true the loop stops after the first failure.
func Run(cfg *RunConfig, plan *ExecutionPlan) []RunResult {
	results := make([]RunResult, 0, len(plan.Modules))

	// Start progress bar if we have modules to install
	var progress ProgressTracker
	if len(plan.Modules) > 0 {
		progress = cfg.UI.StartProgressBar(len(plan.Modules))
	}

	for i, mod := range plan.Modules {
		// Update progress before executing module
		if progress != nil {
			cfg.UI.UpdateProgress(progress, i, mod.Name)
		}

		result := runModule(cfg, mod)
		results = append(results, result)

		// Record module execution time for progress estimation
		if progress != nil {
			cfg.UI.RecordModuleTime(progress, result.Duration)
		}

		if cfg.FailFast && !result.Success && !result.Skipped {
			break
		}
	}

	// Show completion summary if we tracked progress
	if progress != nil && len(results) > 0 {
		var succeeded, failed, skipped int
		var totalDuration time.Duration
		for _, r := range results {
			switch {
			case r.Skipped:
				skipped++
			case r.Success:
				succeeded++
			default:
				failed++
			}
			totalDuration += r.Duration
		}

		summary := &ProgressSummary{
			Total:     len(plan.Modules),
			Succeeded: succeeded,
			Failed:    failed,
			Skipped:   skipped,
			Duration:  totalDuration,
		}
		cfg.UI.FinishProgress(progress, summary)
	}

	return results
}

// shouldRunModule determines whether a module needs to be executed based on
// existing state, checksums, and configuration. This enables idempotent
// installations where modules are only re-run when necessary.
func shouldRunModule(mod *Module, existingState *state.ModuleState, cfg *RunConfig) (ExecutionDecision, string) {
	// No state = fresh install
	if existingState == nil {
		return ExecutionInstallFresh, "no previous installation"
	}

	// Force flag = always run
	if cfg.Force {
		return ExecutionForce, "--force flag set"
	}

	// Failed previously = retry (unless --skip-failed)
	if existingState.Status == "failed" {
		if cfg.SkipFailed {
			return ExecutionSkip, "failed previously, --skip-failed set"
		}
		return ExecutionInstallRetry, "retrying failed installation"
	}

	// Check module checksum (scripts/definition changed?)
	currentChecksum, err := ComputeModuleChecksum(mod, ModuleChecksumExtras(cfg.SysInfo.DotfilesDir, mod, cfg.Config)...)
	if err != nil {
		// If we can't compute checksum, be safe and re-run
		return ExecutionUpdateModule, fmt.Sprintf("checksum error: %v", err)
	}
	if existingState.Checksum != "" && currentChecksum != existingState.Checksum {
		return ExecutionUpdateModule, "module definition/scripts changed"
	}

	// Check config hash (user settings changed?)
	currentConfigHash := ComputeConfigHash(mod, cfg.Config)
	if existingState.ConfigHash != "" && currentConfigHash != existingState.ConfigHash {
		return ExecutionUpdateConfig, "user config values changed"
	}

	// Check version
	if mod.Version != existingState.Version {
		return ExecutionUpdateModule, "module version changed"
	}

	// A deployed symlink that no longer points at its source (e.g. the checkout
	// it was linked from was removed) = re-run so deployFiles relinks it. The
	// checksums above hash content, not location, so they can't see this.
	if dest := staleSymlinkDest(mod, cfg); dest != "" {
		return ExecutionUpdateModule, "symlink points to wrong location: " + dest
	}

	// Everything matches = skip
	return ExecutionSkip, "already installed and up-to-date"
}

// staleSymlinkDest returns the first symlink-type destination of mod that is a
// symlink but not to its source in mod.Dir — including a dangling one — or ""
// if there is none. A destination that is missing or no longer a symlink is
// not reported: that is either a fresh-install concern or the user's choice.
func staleSymlinkDest(mod *Module, cfg *RunConfig) string {
	for _, f := range mod.Files {
		if f.Type != "symlink" {
			continue
		}
		dest := expandPaths(f.Dest, cfg.SysInfo.HomeDir, cfg.SysInfo.XDGConfigHome)
		target, err := os.Readlink(dest)
		if err != nil {
			continue
		}
		expected, err := filepath.Abs(filepath.Join(mod.Dir, f.Source))
		if err != nil {
			continue
		}
		if target != expected {
			return dest
		}
	}
	return ""
}

// runModule orchestrates the full lifecycle for a single module: prompts,
// env vars, scripts, file deployment, verification, and state recording.
//
// Scripts are executed without an active spinner to avoid the spinner
// goroutine colliding with subprocess output that writes directly to
// /dev/tty (e.g. sudo password prompts). A spinner is used only during
// file deployment which is Go-native and produces no terminal side-effects.
func runModule(cfg *RunConfig, mod *Module) RunResult {
	start := time.Now()

	// Check if module needs running (idempotence check)
	existingState, _ := cfg.State.Get(mod.Name)
	decision, reason := shouldRunModule(mod, existingState, cfg)

	// --interactive reviews an up-to-date module's answers too: ask now, before
	// the skip decision, and run the module if any answer changed.
	var promptAnswers map[string]string
	if decision == ExecutionSkip && cfg.Interactive && !cfg.Unattended && len(mod.Prompts) > 0 {
		before, qErr := quietPromptAnswers(cfg, mod)
		answers, err := handlePrompts(cfg, mod)
		if err != nil {
			cfg.UI.Error(fmt.Sprintf("Failed %s: %v", mod.Name, err))
			return RunResult{Module: mod, Error: err, Duration: time.Since(start)}
		}
		promptAnswers = answers
		if qErr != nil || !maps.Equal(before, answers) {
			decision, reason = ExecutionUpdateConfig, "prompt answers changed"
		}
	}

	if decision == ExecutionSkip {
		// Run verify.sh silently to confirm module is actually functional before skipping.
		// Catches cases where the binary was removed after a previous successful install.
		// Output is discarded since this is just an idempotence check — we only need the exit code.
		verifyScript := filepath.Join(mod.Dir, "verify.sh")
		if _, statErr := os.Stat(verifyScript); statErr == nil && !cfg.DryRun {
			helpersPath := filepath.Join(cfg.SysInfo.DotfilesDir, "lib", "helpers.sh")
			var wrapper strings.Builder
			wrapper.WriteString("set -euo pipefail\n")
			wrapper.WriteString(fmt.Sprintf("if [ -f %q ]; then source %q; fi\n", helpersPath, helpersPath))
			wrapper.WriteString(fmt.Sprintf("source %q\n", verifyScript))

			vCtx, vCancel := context.WithTimeout(context.Background(), 30*time.Second)
			cmd := exec.CommandContext(vCtx, "bash", "-c", wrapper.String())
			cmd.Env = os.Environ()
			// Use the answers a run would use without asking (config, saved,
			// default) rather than nil, so a verify.sh that reads DOTFILES_PROMPT_*
			// sees the values it would at install time instead of empty strings —
			// which could make it fail spuriously and force a needless reinstall.
			answers := promptAnswers
			if answers == nil {
				var qErr error
				if answers, qErr = quietPromptAnswers(cfg, mod); qErr != nil {
					answers = defaultPromptAnswers(mod)
				}
			}
			envVars := buildEnvVars(cfg, mod, answers)
			for k, v := range envVars {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			cmd.Stdout = io.Discard
			cmd.Stderr = io.Discard
			if err := cmd.Run(); err != nil {
				decision = ExecutionInstallRetry
				reason = "verify failed: module not functional"
			}
			vCancel()
		}
		if decision == ExecutionSkip {
			cfg.UI.Info(fmt.Sprintf("✓ %s (skipped: %s)", mod.Name, reason))
			return RunResult{Module: mod, Success: true, Skipped: true, Duration: time.Since(start)}
		}
	}

	// Show a static progress line while scripts run (no animated spinner).
	action := "Installing"
	if existingState != nil && existingState.Status == "installed" {
		action = "Updating"
	}
	cfg.UI.Info(fmt.Sprintf("%s %s (%s)...", action, mod.Name, reason))

	// Initialize state for operation recording
	// Preserve InstalledAt timestamp for updates
	installedAt := time.Now()
	if existingState != nil && !existingState.InstalledAt.IsZero() {
		installedAt = existingState.InstalledAt
	}

	modState := &state.ModuleState{
		Name:        mod.Name,
		Version:     mod.Version,
		Status:      "installing",
		InstalledAt: installedAt,
		OS:          cfg.SysInfo.OS,
	}

	// Seed the prior checksums so a failed run doesn't blank them. A successful
	// run recomputes both in recordStateWithChecksums; but the failure path
	// (recordStateWithOps) persists modState as-is, and if these were empty the
	// checksum/config-hash guards in shouldRunModule would be disabled on the
	// next run, losing change detection against the last known-good install.
	if existingState != nil {
		modState.Checksum = existingState.Checksum
		modState.ConfigHash = existingState.ConfigHash
		modState.NotesHash = existingState.NotesHash
	}

	// Step 1: Handle prompts (unless --interactive already asked them above).
	if promptAnswers == nil {
		answers, err := handlePrompts(cfg, mod)
		if err != nil {
			cfg.UI.Error(fmt.Sprintf("Failed %s: %v", mod.Name, err))
			recordState(cfg, mod, "failed", err)
			return RunResult{Module: mod, Error: err, Duration: time.Since(start)}
		}
		promptAnswers = answers
	}

	// Step 1.5: Handle legacy path cleanup.
	if err := handleLegacyPaths(cfg, mod, modState); err != nil {
		cfg.UI.Error(fmt.Sprintf("Failed %s: legacy path cleanup: %v", mod.Name, err))
		return handleInstallFailure(cfg, modState, mod, err, start)
	}

	// Step 2: Build environment variables.
	envVars := buildEnvVars(cfg, mod, promptAnswers)

	// Step 3: Build template context.
	tmplCtx := buildTemplateContext(cfg, mod, envVars)

	// Step 4: Run OS-specific script if it exists.
	osScript := filepath.Join(mod.Dir, "os", cfg.SysInfo.OS+".sh")
	if _, statErr := os.Stat(osScript); statErr == nil {
		modState.RecordOperation(state.Operation{
			Type:   "script_run",
			Action: "executed",
			Path:   osScript,
		})
		if err := runScript(cfg, mod, osScript, envVars); err != nil {
			cfg.UI.Error(fmt.Sprintf("Failed %s: os script error: %v", mod.Name, err))
			return handleInstallFailure(cfg, modState, mod, err, start)
		}
	}

	// Step 5: Run install.sh if it exists.
	installScript := filepath.Join(mod.Dir, "install.sh")
	if _, statErr := os.Stat(installScript); statErr == nil {
		modState.RecordOperation(state.Operation{
			Type:   "script_run",
			Action: "executed",
			Path:   installScript,
		})
		if err := runScript(cfg, mod, installScript, envVars); err != nil {
			cfg.UI.Error(fmt.Sprintf("Failed %s: install script error: %v", mod.Name, err))
			return handleInstallFailure(cfg, modState, mod, err, start)
		}
	}

	// Step 6: Deploy files (use spinner here — Go-native, no subprocess writes).
	spinner := cfg.UI.StartSpinner(fmt.Sprintf("Deploying %s files...", mod.Name))
	deployedCount, skippedCount, err := deployFiles(cfg, mod, tmplCtx, modState, existingState)
	if err != nil {
		cfg.UI.StopSpinnerFail(spinner, fmt.Sprintf("Failed %s: file deployment error: %v", mod.Name, err))
		return handleInstallFailure(cfg, modState, mod, err, start)
	}

	// Build informative message about file operations
	var fileMsg string
	if deployedCount > 0 && skippedCount > 0 {
		fileMsg = fmt.Sprintf("Deployed %d file(s), %d unchanged", deployedCount, skippedCount)
	} else if deployedCount > 0 {
		fileMsg = fmt.Sprintf("Deployed %d file(s)", deployedCount)
	} else if skippedCount > 0 {
		fileMsg = fmt.Sprintf("All %d file(s) unchanged", skippedCount)
	} else {
		fileMsg = "No files to deploy"
	}
	cfg.UI.StopSpinnerSuccess(spinner, fileMsg)

	// Step 7: Run verify.sh if it exists.
	verifyScript := filepath.Join(mod.Dir, "verify.sh")
	if _, statErr := os.Stat(verifyScript); statErr == nil {
		modState.RecordOperation(state.Operation{
			Type:   "script_run",
			Action: "executed",
			Path:   verifyScript,
		})
		if err := runScript(cfg, mod, verifyScript, envVars); err != nil {
			cfg.UI.Error(fmt.Sprintf("Failed %s: verify script error: %v", mod.Name, err))
			return handleInstallFailure(cfg, modState, mod, err, start)
		}
	}

	// Step 8: Record success in state store with operations and checksums.
	// Notes are shown once per machine, and again only when their text changes.
	// State written before notes were tracked has no hash; an installed module
	// then counts as having shown them, so the upgrade doesn't replay every note.
	// (modState carries the previous hash, seeded above, through a failed run.)
	notes, notesHidden := mod.Notes, false
	prevHash, currentHash := modState.NotesHash, NotesHash(mod.Notes)
	legacySeen := prevHash == "" && existingState != nil && existingState.Status == "installed"
	if legacySeen || (prevHash != "" && prevHash == currentHash) {
		notes, notesHidden = nil, len(mod.Notes) > 0
	}
	modState.NotesHash = currentHash
	recordStateWithChecksums(cfg, modState, mod, "installed", nil)

	// Step 9: Print final result.
	action = "Installed"
	if existingState != nil && existingState.Status == "installed" {
		action = "Updated"
	}
	cfg.UI.Success(fmt.Sprintf("%s %s", action, mod.Name))

	return RunResult{
		Module:   mod,
		Success:  true,
		Duration: time.Since(start),
		Notes:    notes,

		NotesHidden: notesHidden,
	}
}

// NotesHash identifies a module's notes text; empty when it has none.
func NotesHash(notes []string) string {
	if len(notes) == 0 {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.Join(notes, "\x00")))
	return hex.EncodeToString(sum[:])
}

// shouldShowPrompt determines whether a prompt should be shown interactively
// based on the module's selection context and the prompt's ShowWhen field.
func shouldShowPrompt(p Prompt, cfg *RunConfig, mod *Module, isExplicit bool) bool {
	// --prompt-dependencies flag overrides everything
	if cfg.PromptDependencies {
		return true
	}

	// Check show_when field (empty means use default behavior)
	switch p.ShowWhen {
	case "explicit_install":
		// Only show for explicitly selected modules
		return isExplicit
	case "interactive":
		// Always show in interactive mode
		return true
	case "always":
		// Always show this prompt
		return true
	case "":
		// Default: only show for explicit modules (same as explicit_install)
		return isExplicit
	default:
		// Unknown value, default to explicit_install behavior
		return isExplicit
	}
}

// handlePrompts resolves module prompts (see resolvePrompts: config, saved
// answer, ask, default), asking through the UI where needed. Answers actually
// asked are saved to cfg.Answers, so a later run, interactive or not, reuses
// them instead of asking again or falling back to the default. Returns a map of
// prompt key -> answer value.
func handlePrompts(cfg *RunConfig, mod *Module) (map[string]string, error) {
	resolved, err := resolvePrompts(cfg, mod, func(p Prompt, def string) (string, error) {
		return askPrompt(cfg, p, def)
	})
	if err != nil {
		return nil, err
	}

	asked := false
	for _, r := range resolved {
		if r.Source == AnswerFromAsked && cfg.Answers != nil {
			cfg.Answers.Set(mod.Name, r.Key, r.Value)
			asked = true
		}
	}
	if asked && !cfg.DryRun {
		if err := cfg.Answers.Save(); err != nil {
			cfg.UI.Warn(fmt.Sprintf("Could not save prompt answers to %s: %v (they apply to this run only)", cfg.Answers.Path(), err))
		}
	}
	return answerValues(resolved), nil
}

// askPrompt asks one prompt through the UI, offering def as the default.
func askPrompt(cfg *RunConfig, p Prompt, def string) (string, error) {
	switch p.Type {
	case "confirm":
		defaultBool := strings.EqualFold(def, "true") || strings.EqualFold(def, "yes") || strings.EqualFold(def, "y")
		confirmed, err := cfg.UI.PromptConfirm(p.Message, defaultBool)
		if err != nil {
			return "", err
		}
		if confirmed {
			return "true", nil
		}
		return "false", nil
	case "choice":
		return cfg.UI.PromptChoice(p.Message, p.Options, def)
	default: // "input" or any other type
		return cfg.UI.PromptInput(p.Message, def)
	}
}

// handleLegacyPaths processes legacy_paths entries, backing up, warning, or
// prompting for each legacy file that exists. This runs before scripts and
// file deployment to prevent conflicts with XDG-compliant configs.
func handleLegacyPaths(cfg *RunConfig, mod *Module, modState *state.ModuleState) error {
	for _, lp := range mod.LegacyPaths {
		path := expandPaths(lp.Path, cfg.SysInfo.HomeDir, cfg.SysInfo.XDGConfigHome)

		// Check if the legacy file exists
		if _, err := os.Stat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return fmt.Errorf("checking legacy path %s: %w", path, err)
		}

		action := lp.Action
		if action == "" {
			action = "backup"
		}

		reason := lp.Reason
		if reason == "" {
			reason = "legacy config file"
		}

		switch action {
		case "warn":
			cfg.UI.Warn(fmt.Sprintf("Legacy file found: %s — %s", path, reason))

		case "prompt":
			if cfg.Unattended {
				// Fall back to backup in unattended mode
				action = "backup"
			} else {
				cfg.UI.Warn(fmt.Sprintf("Legacy file found: %s — %s", path, reason))
				confirmed, err := cfg.UI.PromptConfirm(
					fmt.Sprintf("Back up and remove %s?", lp.Path), true)
				if err != nil {
					return fmt.Errorf("prompt for legacy path %s: %w", path, err)
				}
				if !confirmed {
					cfg.UI.Info(fmt.Sprintf("Skipping legacy file: %s", path))
					continue
				}
				action = "backup"
			}
		}

		if action == "backup" {
			if cfg.DryRun {
				cfg.UI.Info(fmt.Sprintf("[dry-run] Would back up and remove legacy file: %s", path))
				continue
			}

			backupPath, err := createBackup(path, cfg, mod.Name)
			if err != nil {
				return fmt.Errorf("backing up legacy file %s: %w", path, err)
			}

			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("removing legacy file %s: %w", path, err)
			}

			legacyMeta := map[string]string{"reason": reason}
			if backupPath != "" {
				legacyMeta["backup_path"] = backupPath
			}
			modState.RecordOperation(state.Operation{
				Type:     "legacy_cleanup",
				Action:   "backed_up",
				Path:     path,
				Metadata: legacyMeta,
			})

			cfg.UI.Success(fmt.Sprintf("Backed up and removed legacy file: %s", path))
		}
	}
	return nil
}

// defaultPromptAnswers returns each prompt's declared default keyed by prompt
// key, without invoking the UI. Used where prompt answers are needed but the
// user must not be prompted (e.g. the silent verify-on-skip check), matching the
// values an unattended install would use.
func defaultPromptAnswers(mod *Module) map[string]string {
	answers := make(map[string]string, len(mod.Prompts))
	for _, p := range mod.Prompts {
		answers[p.Key] = p.Default
	}
	return answers
}

// buildEnvVars constructs the full DOTFILES_* environment variable map
// passed to scripts and available during module execution.
func buildEnvVars(cfg *RunConfig, mod *Module, promptAnswers map[string]string) map[string]string {
	binPath, _ := os.Executable()

	env := map[string]string{
		"DOTFILES_OS":                    cfg.SysInfo.OS,
		"DOTFILES_ARCH":                  cfg.SysInfo.Arch,
		"DOTFILES_PKG_MGR":               cfg.SysInfo.PkgMgr,
		"DOTFILES_HAS_SUDO":              boolToStr(cfg.SysInfo.HasSudo),
		"DOTFILES_HAS_PASSWORDLESS_SUDO": boolToStr(cfg.SysInfo.HasPasswordlessSudo),
		"DOTFILES_IS_ROOT":               boolToStr(cfg.SysInfo.IsRoot),
		"DOTFILES_HOME":                  cfg.SysInfo.HomeDir,
		"DOTFILES_XDG_CONFIG_HOME":       cfg.SysInfo.XDGConfigHome,
		"DOTFILES_DIR":                   cfg.SysInfo.DotfilesDir,
		"DOTFILES_CONTENT_DIR":           cfg.Config.ContentDir,
		"DOTFILES_BIN":                   binPath,
		"DOTFILES_MODULE_DIR":            mod.Dir,
		"DOTFILES_MODULE_NAME":           mod.Name,
		"DOTFILES_INTERACTIVE":           boolToStr(!cfg.Unattended),
		"DOTFILES_DRY_RUN":               boolToStr(cfg.DryRun),
		"DOTFILES_VERBOSE":               boolToStr(cfg.Verbose),
	}

	// Add prompt answers as DOTFILES_PROMPT_<UPPER_KEY>.
	for key, value := range promptAnswers {
		envKey := "DOTFILES_PROMPT_" + strings.ToUpper(key)
		env[envKey] = value
	}

	// Add user config values as DOTFILES_USER_*.
	if cfg.Config.User.Name != "" {
		env["DOTFILES_USER_NAME"] = cfg.Config.User.Name
	}
	if cfg.Config.User.Email != "" {
		env["DOTFILES_USER_EMAIL"] = cfg.Config.User.Email
	}
	if cfg.Config.User.GithubUser != "" {
		env["DOTFILES_USER_GITHUB_USER"] = cfg.Config.User.GithubUser
	}

	// Expose this module's config settings (config.yml -> modules.<name>.*) to
	// scripts as DOTFILES_SETTING_<UPPER_KEY>. Scripts otherwise only see prompt
	// answers and cannot read their own configured settings (e.g. ssh.key_source).
	// Prompt answers live under the separate DOTFILES_PROMPT_* namespace.
	if settings, ok := cfg.Config.Modules[mod.Name]; ok {
		for k, v := range settings {
			env["DOTFILES_SETTING_"+strings.ToUpper(k)] = settingToStr(v)
		}
	}

	return env
}

// settingToStr renders a module config setting value as a string suitable for
// an environment variable, in a shape shell scripts can read line by line:
//   - scalars render naturally (true, 42, ed25519); nil becomes empty;
//   - a list renders one item per line;
//   - a map renders one "key=value" line per entry, sorted by key.
//
// So `tools: {fzf: "0.65.2", node: "22.19.0"}` reaches a script as
// "fzf=0.65.2\nnode=22.19.0", readable with `while IFS== read -r k v`.
// Values nested inside a list or map are rendered as scalars; deeper nesting
// falls back to Go's default formatting.
func settingToStr(v any) string {
	switch t := v.(type) {
	case []any:
		lines := make([]string, 0, len(t))
		for _, item := range t {
			lines = append(lines, scalarToStr(item))
		}
		return strings.Join(lines, "\n")
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		lines := make([]string, 0, len(keys))
		for _, k := range keys {
			lines = append(lines, k+"="+scalarToStr(t[k]))
		}
		return strings.Join(lines, "\n")
	default:
		return scalarToStr(v)
	}
}

// scalarToStr renders a single value: nil as empty, strings verbatim, anything
// else with Go's default formatting.
func scalarToStr(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	default:
		return fmt.Sprintf("%v", t)
	}
}

// TemplateInputs are the resolved values needed to build a template rendering
// context. Both the in-process runner and the `render-template` subcommand
// assemble these — from the SAME layered config (base config.yml + optional
// content overlay) — so a template renders identically no matter which path
// invokes it. See NewTemplateContext.
type TemplateInputs struct {
	Config        *config.Config
	ModuleName    string
	OS            string
	Arch          string
	Home          string
	DotfilesDir   string
	XDGConfigHome string
	Env           map[string]string
}

// NewTemplateContext builds the template.Context shared by the in-process
// runner and the render-template subcommand. Keeping a single builder means
// the two rendering paths cannot drift: a template using {{ .User.email }} or
// {{ .Module.key_source }} sees the same values whether it is rendered from Go
// or from a module's install.sh via `render_template`.
//
// .Secrets is intentionally an empty (non-nil) map: secrets never travel
// through the template context. Scripts obtain them at runtime via get_secret
// (the get-secret subcommand), which resolves them through the configured
// provider on demand.
func NewTemplateContext(in TemplateInputs) *template.Context {
	// Build module-specific settings map from config.yml modules.<name>.*
	// (including any content-overlay values, since Config is the merged config).
	modSettings := make(map[string]any)
	if in.Config != nil {
		if settings, ok := in.Config.Modules[in.ModuleName]; ok {
			for k, v := range settings {
				modSettings[k] = v
			}
		}
	}

	// Build user map from config.
	userMap := map[string]string{}
	if in.Config != nil {
		userMap["name"] = in.Config.User.Name
		userMap["email"] = in.Config.User.Email
		userMap["github_user"] = in.Config.User.GithubUser
	}

	env := in.Env
	if env == nil {
		env = make(map[string]string)
	}

	return &template.Context{
		User:          userMap,
		OS:            in.OS,
		Arch:          in.Arch,
		Home:          in.Home,
		DotfilesDir:   in.DotfilesDir,
		XDGConfigHome: in.XDGConfigHome,
		Module:        modSettings,
		Secrets:       make(map[string]string),
		Env:           env,
	}
}

// buildTemplateContext creates a template.Context from the current run
// configuration and environment variables for rendering template files.
func buildTemplateContext(cfg *RunConfig, mod *Module, envVars map[string]string) *template.Context {
	return NewTemplateContext(TemplateInputs{
		Config:        cfg.Config,
		ModuleName:    mod.Name,
		OS:            cfg.SysInfo.OS,
		Arch:          cfg.SysInfo.Arch,
		Home:          cfg.SysInfo.HomeDir,
		DotfilesDir:   cfg.SysInfo.DotfilesDir,
		XDGConfigHome: cfg.SysInfo.XDGConfigHome,
		Env:           envVars,
	})
}

// runScript executes a shell script with the set -euo pipefail preamble
// and sources lib/helpers.sh before sourcing the actual script. In dry-run
// mode it logs what would be executed instead. Scripts are executed with a
// timeout (default 5 minutes, configurable per-module via timeout field).
func runScript(cfg *RunConfig, mod *Module, scriptPath string, envVars map[string]string) error {
	if cfg.DryRun {
		cfg.UI.Info(fmt.Sprintf("[dry-run] Would run script: %s", scriptPath))
		return nil
	}

	cfg.UI.Debug(fmt.Sprintf("Running script: %s", scriptPath))

	// Determine timeout: module-specific > config > default (5 minutes)
	timeout := cfg.ScriptTimeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	if mod.Timeout != "" {
		if parsed, err := time.ParseDuration(mod.Timeout); err == nil {
			timeout = parsed
		} else {
			cfg.UI.Warn(fmt.Sprintf("Invalid timeout %q in module %s, using default", mod.Timeout, mod.Name))
		}
	}

	// Create context with timeout
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	helpersPath := filepath.Join(cfg.SysInfo.DotfilesDir, "lib", "helpers.sh")

	// Build a wrapper script that:
	// 1. Enables strict mode
	// 2. Sources the shared helpers library if it exists
	// 3. Sources the actual module script
	var wrapper strings.Builder
	wrapper.WriteString("set -euo pipefail\n")
	wrapper.WriteString(fmt.Sprintf("if [ -f %q ]; then source %q; fi\n", helpersPath, helpersPath))
	wrapper.WriteString(fmt.Sprintf("source %q\n", scriptPath))

	cmd := exec.CommandContext(ctx, "bash", "-c", wrapper.String())

	// Set all environment variables on the command. Start with the current
	// process environment and layer DOTFILES_* vars on top.
	cmd.Env = os.Environ()
	for k, v := range envVars {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	// Detect if script uses sudo (directly or via pkg_install on apt/pacman).
	// Only stream output when sudo requires an interactive password prompt;
	// passwordless sudo can run fine under the spinner without colliding.
	usesSudo := scriptUsesSudo(scriptPath, cfg.SysInfo.PkgMgr, cfg.SysInfo.OS)
	needsInteractiveSudo := usesSudo && cfg.SysInfo.HasSudo && !cfg.SysInfo.HasPasswordlessSudo

	// Decide execution mode:
	// - Verbose mode: always stream output
	// - Script needs interactive sudo password: stream output to avoid
	//   the spinner colliding with the sudo prompt on the same line
	// - Otherwise: buffer output with spinner
	shouldStreamOutput := cfg.Verbose || needsInteractiveSudo

	scriptName := filepath.Base(scriptPath)
	var spinner any

	if !cfg.Unattended && shouldStreamOutput {
		// Interactive streaming mode: connect stdin/stdout/stderr directly
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr

		if err := cmd.Run(); err != nil {
			if ctx.Err() == context.DeadlineExceeded {
				return fmt.Errorf("script %s timed out after %v", scriptName, timeout)
			}
			return fmt.Errorf("script %s failed: %w", scriptName, err)
		}
		return nil
	}

	// Buffered mode with spinner: capture output and show compact progress.
	// Stdin is intentionally left nil (reads get EOF) — scripts requiring
	// interactive input (sudo, chsh) are routed to streaming mode above.
	// Connecting stdin here would let subprocesses alter terminal settings
	// (raw mode, non-blocking) which corrupts Go's subsequent stdin reads.
	spinner = cfg.UI.StartSpinner(fmt.Sprintf("Installing %s...", mod.Name))

	// Create pipes to capture and parse output in real-time
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("failed to create stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("failed to create stderr pipe: %w", err)
	}

	// Start the command
	if err := cmd.Start(); err != nil {
		cfg.UI.StopSpinnerFail(spinner, fmt.Sprintf("Failed to start %s", mod.Name))
		return fmt.Errorf("script %s failed to start: %w", scriptName, err)
	}

	// Capture and parse output in real-time
	var outputBuf strings.Builder
	outputChan := make(chan string, 10)
	done := make(chan bool)

	// Read stdout and stderr concurrently
	var readerWg sync.WaitGroup
	readerWg.Add(2)
	go streamOutput(stdout, outputChan, &readerWg)
	go streamOutput(stderr, outputChan, &readerWg)

	// Parse output and update spinner in background; also accumulate into
	// outputBuf (single writer — no data race).
	go func() {
		for line := range outputChan {
			outputBuf.WriteString(line)
			outputBuf.WriteString("\n")
			if operation := extractOperation(line); operation != "" {
				cfg.UI.Debug(fmt.Sprintf("  %s", operation))
			}
		}
		done <- true
	}()

	// Wait for command to complete
	cmdErr := cmd.Wait()

	// Ensure reader goroutines finish before closing the channel so we
	// never send on a closed channel.
	readerWg.Wait()
	close(outputChan)
	<-done

	capturedOutput := outputBuf.String()

	if cmdErr != nil {
		cfg.UI.StopSpinnerFail(spinner, fmt.Sprintf("Failed %s", mod.Name))

		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("script %s timed out after %v", scriptName, timeout)
		}

		// Auto-expand error output
		if len(capturedOutput) > 0 {
			cfg.UI.PrintCollapsedOutput(scriptName, capturedOutput)
		}

		return fmt.Errorf("script %s failed: %w", scriptName, cmdErr)
	}

	// Success - show compact summary, plus the lines a script means to be seen
	// even when its output is hidden: decisions and warnings.
	cfg.UI.StopSpinnerSuccess(spinner, fmt.Sprintf("Executed %s", scriptName))
	for _, n := range scriptNotes(capturedOutput) {
		if n.warn {
			cfg.UI.Warn("  " + n.text)
		} else {
			cfg.UI.Info("  → " + n.text)
		}
	}

	return nil
}

// scriptNote is a line of buffered script output that is shown on success.
type scriptNote struct {
	text string
	warn bool
}

var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// scriptNotes picks out of a script's output the lines written by log_decision
// ("→ ...") and log_warn ("⚠ ..."), in order, with colour codes removed.
func scriptNotes(output string) []scriptNote {
	var notes []scriptNote
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(ansiEscape.ReplaceAllString(line, ""))
		if text, ok := strings.CutPrefix(line, "→ "); ok {
			notes = append(notes, scriptNote{text: text})
		} else if text, ok := strings.CutPrefix(line, "⚠ "); ok {
			notes = append(notes, scriptNote{text: text, warn: true})
		}
	}
	return notes
}

// streamOutput reads from a reader line by line and sends to a channel.
func streamOutput(reader io.Reader, outputChan chan<- string, wg *sync.WaitGroup) {
	defer wg.Done()
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		outputChan <- scanner.Text()
	}
}

// extractOperation extracts the current operation from script output patterns.
// It recognizes patterns from lib/helpers.sh like log_info, log_success, etc.
func extractOperation(line string) string {
	line = strings.TrimSpace(line)

	// Pattern: • Message (log_info)
	if strings.HasPrefix(line, "•") {
		return strings.TrimSpace(strings.TrimPrefix(line, "•"))
	}

	// Pattern: ✓ Message (log_success)
	if strings.HasPrefix(line, "✓") {
		return strings.TrimSpace(strings.TrimPrefix(line, "✓"))
	}

	// Pattern: Installing ... (pkg_install)
	if strings.HasPrefix(line, "Installing ") {
		return line
	}

	return ""
}

// scriptUsesSudo detects if a script uses sudo, either directly or indirectly
// via pkg_install (which calls sudo for apt/pacman). pkgMgr is used to
// determine whether pkg_install will require sudo. currentOS is used to skip
// sudo references inside OS-guarded conditional blocks that won't execute on
// the current platform (e.g. "if is_ubuntu; then sudo dpkg ... fi" on macOS).
func scriptUsesSudo(scriptPath, pkgMgr, currentOS string) bool {
	content, err := os.ReadFile(scriptPath)
	if err != nil {
		return false // If we can't read it, assume no sudo
	}

	pkgInstallUsesSudo := pkgMgr == "apt" || pkgMgr == "pacman"

	// Track nesting of OS-guarded if/fi blocks. When depth > 0, we are
	// inside a conditional that doesn't match the current OS.
	guardedDepth := 0

	lines := strings.Split(string(content), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Skip comments
		if strings.HasPrefix(trimmed, "#") {
			continue
		}

		// Track OS-guarded if blocks
		if osGuardedConditional(trimmed, currentOS) {
			guardedDepth++
			continue
		}
		// Track nested if blocks inside a guarded section
		if guardedDepth > 0 && (strings.HasPrefix(trimmed, "if ") || strings.HasPrefix(trimmed, "if\t")) {
			guardedDepth++
			continue
		}
		if guardedDepth > 0 && (trimmed == "fi" || strings.HasPrefix(trimmed, "fi;") || strings.HasPrefix(trimmed, "fi ")) {
			guardedDepth--
			continue
		}

		// Skip sudo detection inside non-matching OS blocks
		if guardedDepth > 0 {
			continue
		}

		// Direct sudo call
		if strings.Contains(trimmed, "sudo ") {
			return true
		}
		// Indirect sudo via pkg_install on package managers that require sudo
		if pkgInstallUsesSudo && strings.Contains(trimmed, "pkg_install") {
			return true
		}
	}

	return false
}

// osGuardedConditional returns true if the line starts an if-block guarded by
// an OS check that does NOT match currentOS (i.e. the block will not execute).
func osGuardedConditional(line, currentOS string) bool {
	// Match patterns like: if is_ubuntu; then / if is_macos; then
	guards := map[string]string{
		"is_ubuntu": "linux",
		"is_macos":  "macos",
		"is_arch":   "linux",
	}

	for funcName, matchOS := range guards {
		if strings.Contains(line, funcName) &&
			(strings.HasPrefix(line, "if ") || strings.HasPrefix(line, "if\t")) &&
			strings.Contains(line, "then") {
			// This is an OS-guarded if block — return true only if the
			// guard doesn't match the current OS.
			if matchOS != currentOS {
				return true
			}
		}
	}
	return false
}

// shouldDeployFile determines whether a file needs to be deployed based on
// existing state, source hash, and destination state. This enables file-level
// idempotence where files are only deployed when necessary.
func shouldDeployFile(fileEntry FileEntry, src, dest, sourceHash string,
	existingFile *state.FileState, cfg *RunConfig) (bool, string) {

	if cfg.Force {
		return true, "force flag set"
	}

	if existingFile == nil {
		return true, "not previously deployed"
	}

	// Deployment type changed (e.g. a config previously symlinked out of the
	// repo is now managed as a template/copy) = must redeploy so the old
	// destination can be migrated in place.
	if existingFile.Type != "" && existingFile.Type != fileEntry.Type {
		return true, "deployment type changed"
	}

	// Source content changed = must redeploy
	if sourceHash != existingFile.SourceHash {
		return true, "source file changed"
	}

	// Check if destination exists
	if _, err := os.Lstat(dest); os.IsNotExist(err) {
		return true, "destination file missing"
	}

	// For symlinks: check if pointing to correct location
	if fileEntry.Type == "symlink" {
		target, err := os.Readlink(dest)
		if err != nil {
			return true, "symlink read error"
		}
		expectedTarget, _ := filepath.Abs(src)
		if target != expectedTarget {
			return true, "symlink points to wrong location"
		}
		return false, "symlink already correct"
	}

	// For copy/template: check file content hash
	currentHash, err := ComputeFileHash(dest)
	if err != nil {
		return true, "destination hash error"
	}

	// Destination matches our deployed content = unchanged
	if currentHash == existingFile.DeployedHash {
		return false, "destination unchanged since deployment"
	}

	// Content changed but source didn't = user modified
	// Don't redeploy (protect user changes)
	return false, "user modified (source unchanged)"
}

// deployFiles processes each FileEntry in the module, creating symlinks,
// copying files, or rendering templates as specified.
// Operations are recorded in modState for rollback capability.
// File-level idempotence: files are only deployed when source changed or dest is missing.
// Returns (deployedCount, skippedCount, error).
func deployFiles(cfg *RunConfig, mod *Module, tmplCtx *template.Context, modState *state.ModuleState, existingState *state.ModuleState) (int, int, error) {
	// Build map of previously deployed files for quick lookup
	existingFiles := make(map[string]*state.FileState)
	if existingState != nil {
		for i := range existingState.FileStates {
			fs := &existingState.FileStates[i]
			existingFiles[fs.Dest] = fs
		}
	}

	var deployedCount, skippedCount int

	for _, f := range mod.Files {
		src := filepath.Join(mod.Dir, f.Source)
		dest := expandPaths(f.Dest, cfg.SysInfo.HomeDir, cfg.SysInfo.XDGConfigHome)

		// Compute source hash for change detection
		sourceHash, err := ComputeFileHash(src)
		if err != nil {
			return 0, 0, fmt.Errorf("computing hash for %s: %w", src, err)
		}

		// Check if deployment needed
		existingFile := existingFiles[dest]
		needsDeploy, reason := shouldDeployFile(f, src, dest, sourceHash, existingFile, cfg)

		if !needsDeploy {
			cfg.UI.Debug(fmt.Sprintf("Skipping %s: %s", dest, reason))
			skippedCount++

			// Carry forward existing state with updated check time
			modState.FileStates = append(modState.FileStates, state.FileState{
				Source:       f.Source,
				Dest:         dest,
				Type:         f.Type,
				DeployedAt:   existingFile.DeployedAt,
				SourceHash:   sourceHash,
				DeployedHash: existingFile.DeployedHash,
				UserModified: reason == "user modified (source unchanged)",
				LastChecked:  time.Now(),
			})

			// Record a rollback operation for this still-managed file even though
			// we didn't re-deploy it. modState starts empty every run, so without
			// this a clean no-op re-run would persist zero operations and a later
			// uninstall would report CanRollback()==false and be unable to remove
			// the file. The action mirrors a real deploy so rollback removes it.
			skipAction := "created"
			if f.Type == "symlink" {
				skipAction = "symlinked"
			}
			modState.RecordOperation(state.Operation{
				Type:   "file_deploy",
				Action: skipAction,
				Path:   dest,
				Metadata: map[string]string{
					"source":      src,
					"type":        f.Type,
					"source_hash": sourceHash,
					"redeployed":  "false",
				},
			})
			continue
		}

		if cfg.DryRun {
			cfg.UI.Info(fmt.Sprintf("[dry-run] Would deploy %s -> %s (%s): %s", f.Source, dest, f.Type, reason))
			continue
		}

		// Back up the destination before overwriting a copy/template if it holds
		// content we would otherwise lose. This covers two cases the old
		// UserModified-flag-only check missed:
		//   1. A pre-existing file we've never deployed (existingFile == nil).
		//   2. A file the user edited since our last deploy — detected by the
		//      on-disk hash diverging from our recorded DeployedHash — including
		//      when the source ALSO changed in the same interval (previously a
		//      silent overwrite with no backup).
		// The returned backupPath is recorded on the operation so rollback can
		// restore it. Symlinks hold no user content, so they are not backed up.
		var backupPath string
		if f.Type != "symlink" {
			if fi, statErr := os.Lstat(dest); statErr == nil {
				if fi.Mode()&os.ModeSymlink != 0 {
					// Legacy-model destination: an older release symlinked this
					// config straight out of the repo. Writing a file now would
					// follow the link and clobber/recreate the repo source, so we
					// migrate the link to a real file first. migrateLegacySymlink
					// backs up any content living OUTSIDE a managed root.
					bp, merr := migrateLegacySymlink(dest, cfg, mod.Name)
					if merr != nil {
						return 0, 0, merr
					}
					backupPath = bp
				} else {
					// Regular file we'd overwrite: preserve it if it holds content
					// we never deployed (never-seen file) or that the user edited
					// since our last deploy (on-disk hash != recorded DeployedHash).
					shouldBackup := existingFile == nil
					if !shouldBackup && existingFile != nil {
						if cur, herr := ComputeFileHash(dest); herr == nil && cur != existingFile.DeployedHash {
							shouldBackup = true
						}
					}
					if shouldBackup {
						bp, berr := createBackup(dest, cfg, mod.Name)
						if berr != nil {
							cfg.UI.Warn(fmt.Sprintf("Backup failed for %s: %v", dest, berr))
						} else {
							backupPath = bp
						}
					}
				}
			}
		}

		cfg.UI.Debug(fmt.Sprintf("Deploying %s -> %s (%s): %s", f.Source, dest, f.Type, reason))

		// Ensure the destination directory exists. Only record a dir_create
		// operation when the directory did NOT already exist — otherwise a file
		// deployed straight into a pre-existing directory (e.g. $HOME) would
		// record a bogus "created" op, and uninstall would later propose
		// "Remove directory: $HOME". (The rollback executor only rmdir's empty
		// dirs, so this never deleted anything, but the plan was wrong/alarming.)
		destDir := filepath.Dir(dest)
		// A symlinked directory component on the path to dest makes os.MkdirAll
		// fail with EEXIST. This bites after an engine upgrade leaves a dangling
		// link from the old model (e.g. ~/.config/nvim -> the previous repo's
		// files), so a content module deploying files beneath it can't create the
		// tree. Reconcile such a link first — but only when it carries nothing we'd
		// lose (see reconcileSymlinkedAncestorDir).
		if err := reconcileSymlinkedAncestorDir(destDir, cfg, mod.Name); err != nil {
			return 0, 0, err
		}
		_, destDirStatErr := os.Stat(destDir)
		destDirExisted := destDirStatErr == nil
		if err := os.MkdirAll(destDir, 0o755); err != nil {
			return 0, 0, fmt.Errorf("creating directory %s: %w", destDir, err)
		}
		if !destDirExisted {
			modState.RecordOperation(state.Operation{
				Type:   "dir_create",
				Action: "created",
				Path:   destDir,
			})
		}

		// Check if file exists before deploying (for backup/modification tracking)
		fileExisted := false
		if _, err := os.Lstat(dest); err == nil {
			fileExisted = true
		}

		var deployedHash string

		switch f.Type {
		case "symlink":
			if err := deploySymlink(src, dest); err != nil {
				return 0, 0, fmt.Errorf("symlink %s -> %s: %w", src, dest, err)
			}
			// For symlinks, we use source hash as deployed hash
			deployedHash = sourceHash

			modState.RecordOperation(state.Operation{
				Type:   "file_deploy",
				Action: "symlinked",
				Path:   dest,
				Metadata: map[string]string{
					"source":       src,
					"type":         "symlink",
					"file_existed": fmt.Sprintf("%v", fileExisted),
					"source_hash":  sourceHash,
				},
			})

		case "copy":
			if err := deployCopy(src, dest); err != nil {
				return 0, 0, fmt.Errorf("copy %s -> %s: %w", src, dest, err)
			}
			// For copies, compute the deployed file's hash
			deployedHash, err = ComputeFileHash(dest)
			if err != nil {
				return 0, 0, fmt.Errorf("computing deployed hash for %s: %w", dest, err)
			}

			copyMeta := map[string]string{"source": src, "type": "copy", "source_hash": sourceHash}
			copyAction := "created"
			if backupPath != "" {
				// We preserved pre-existing/user content: rollback restores it.
				copyAction = "modified"
				copyMeta["backup_path"] = backupPath
			}
			modState.RecordOperation(state.Operation{
				Type:     "file_deploy",
				Action:   copyAction,
				Path:     dest,
				Metadata: copyMeta,
			})

		case "template":
			if err := template.RenderToFile(src, dest, tmplCtx); err != nil {
				return 0, 0, fmt.Errorf("template %s -> %s: %w", src, dest, err)
			}
			// For templates, compute the rendered file's hash
			deployedHash, err = ComputeFileHash(dest)
			if err != nil {
				return 0, 0, fmt.Errorf("computing deployed hash for %s: %w", dest, err)
			}

			tmplMeta := map[string]string{"source": src, "type": "template", "source_hash": sourceHash}
			tmplAction := "created"
			if backupPath != "" {
				// We preserved pre-existing/user content: rollback restores it.
				tmplAction = "modified"
				tmplMeta["backup_path"] = backupPath
			}
			modState.RecordOperation(state.Operation{
				Type:     "file_deploy",
				Action:   tmplAction,
				Path:     dest,
				Metadata: tmplMeta,
			})

		default:
			return 0, 0, fmt.Errorf("unknown file type %q for %s", f.Type, f.Source)
		}

		// File was successfully deployed
		deployedCount++

		// Record file state for idempotence tracking
		modState.FileStates = append(modState.FileStates, state.FileState{
			Source:       f.Source,
			Dest:         dest,
			Type:         f.Type,
			DeployedAt:   time.Now(),
			SourceHash:   sourceHash,
			DeployedHash: deployedHash,
			UserModified: false,
			LastChecked:  time.Now(),
		})
	}

	return deployedCount, skippedCount, nil
}

// reconcileSymlinkedAncestorDir clears a symlinked directory component on the
// path to a deploy destination that would otherwise make os.MkdirAll fail with
// EEXIST (e.g. ~/.config/nvim left dangling after an engine upgrade, with files
// deploying beneath it). It walks destDir's ancestry shallow->deep and acts on
// the FIRST symlink it finds — the shallowest, since removing it lets MkdirAll
// rebuild a real tree beneath it, and any deeper symlink would then be gone.
//
// To avoid destroying user content it reconciles ONLY a link that carries
// nothing unique: a dangling link (its target is gone) or one resolving inside a
// managed root. A symlink to a real EXTERNAL directory is user-owned and left
// intact — MkdirAll then follows it and deploys into it, the prior behavior —
// because the file-oriented backup in migrateLegacySymlink cannot preserve a
// directory. Reconciled links therefore never produce a backup, so the returned
// backup path is intentionally unused here.
func reconcileSymlinkedAncestorDir(destDir string, cfg *RunConfig, moduleName string) error {
	// Ancestors of destDir, shallowest first (including destDir itself).
	var chain []string
	for p := filepath.Clean(destDir); ; {
		chain = append([]string{p}, chain...)
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}

	for _, p := range chain {
		fi, err := os.Lstat(p)
		if err != nil {
			return nil // nothing exists from here down; MkdirAll will create it
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			continue // real component; keep walking deeper
		}

		// Shallowest symlink on the path. Reconcile only if it holds nothing we'd
		// lose: dangling (Stat, which follows the link, fails), or resolving into
		// a managed root. Otherwise leave it for MkdirAll to follow.
		reconcile := false
		if _, serr := os.Stat(p); serr != nil {
			reconcile = true // dangling: target gone
		} else if target, rerr := os.Readlink(p); rerr == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(p), target)
			}
			if isInsideManagedRoot(filepath.Clean(target), cfg) {
				reconcile = true
			}
		}
		if reconcile {
			if _, merr := migrateLegacySymlink(p, cfg, moduleName); merr != nil {
				return merr
			}
		}
		return nil // handled the shallowest symlink; MkdirAll builds the rest
	}
	return nil
}

// migrateLegacySymlink replaces a destination that currently exists as a
// symlink so a copy/template deployment can write a real file there. Older
// releases symlinked configs straight out of the repo (e.g. ~/.zshrc ->
// modules/zsh/zshrc); writing through such a link would follow it and
// clobber/recreate the repo source, dirtying the checkout and defeating the new
// model. The reconciliation is deterministic and conservative:
//
//   - A symlink resolving INTO a managed root (the engine dir or the content
//     overlay) was created by us and holds no unique content, so it is removed
//     without a backup.
//   - A symlink resolving anywhere else may point at real user content, so that
//     content is copied into .backups/ before the link is removed.
//   - A dangling symlink is removed (nothing to back up).
//
// It returns the backup path (empty if none) so the caller can record it on the
// deploy operation for rollback. The caller only invokes this for a dest that
// os.Lstat has already confirmed to be a symlink.
func migrateLegacySymlink(dest string, cfg *RunConfig, moduleName string) (string, error) {
	target, rerr := os.Readlink(dest)
	if rerr == nil && !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(dest), target)
	}
	target = filepath.Clean(target)

	var backupPath string
	// Only back up when the link points outside our repos AND resolves to real
	// content. os.Stat follows the link; failure means dangling -> nothing to save.
	if rerr == nil && !isInsideManagedRoot(target, cfg) {
		if _, statErr := os.Stat(dest); statErr == nil {
			if bp, berr := createBackup(dest, cfg, moduleName); berr != nil {
				cfg.UI.Warn(fmt.Sprintf("Backup failed for %s: %v", dest, berr))
			} else {
				backupPath = bp
			}
		}
	}

	if err := os.Remove(dest); err != nil {
		return backupPath, fmt.Errorf("migrating legacy symlink %s: %w", dest, err)
	}
	cfg.UI.Debug(fmt.Sprintf("Migrated legacy symlink %s (was -> %s)", dest, target))
	return backupPath, nil
}

// isInsideManagedRoot reports whether path lies within a repository this engine
// manages: the engine dir ($DOTFILES_DIR) or the content overlay. Such a
// location is engine-owned, so a symlink into it carries no content not already
// tracked in git and is safe to remove without a backup.
func isInsideManagedRoot(path string, cfg *RunConfig) bool {
	roots := []string{cfg.SysInfo.DotfilesDir}
	if cfg.Config != nil && cfg.Config.ContentDir != "" {
		roots = append(roots, cfg.Config.ContentDir)
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			continue
		}
		if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// deploySymlink creates a symbolic link at dest pointing to src. If dest
// already exists it is removed first.
func deploySymlink(src, dest string) error {
	// Resolve to absolute path for the symlink target.
	absSrc, err := filepath.Abs(src)
	if err != nil {
		return err
	}

	// Remove existing file/symlink at dest.
	if _, err := os.Lstat(dest); err == nil {
		if err := os.Remove(dest); err != nil {
			return fmt.Errorf("removing existing %s: %w", dest, err)
		}
	}

	return os.Symlink(absSrc, dest)
}

// deployCopy copies the file at src to dest, preserving permissions.
func deployCopy(src, dest string) error {
	srcFile, err := os.Open(src)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	srcInfo, err := srcFile.Stat()
	if err != nil {
		return err
	}

	destFile, err := os.OpenFile(dest, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, srcInfo.Mode().Perm())
	if err != nil {
		return err
	}
	defer destFile.Close()

	_, err = io.Copy(destFile, srcFile)
	return err
}

// recordState persists the module's installation outcome to the state store.
func recordState(cfg *RunConfig, mod *Module, status string, runErr error) {
	ms := &state.ModuleState{
		Name:        mod.Name,
		Version:     mod.Version,
		Status:      status,
		InstalledAt: time.Now(),
		OS:          cfg.SysInfo.OS,
	}

	if runErr != nil {
		ms.Error = runErr.Error()
	}

	if err := cfg.State.Set(ms); err != nil {
		cfg.UI.Warn(fmt.Sprintf("Failed to save state for %s: %v", mod.Name, err))
	}
}

// recordStateWithOps persists the module state including recorded operations.
func recordStateWithOps(cfg *RunConfig, modState *state.ModuleState, status string, runErr error) {
	modState.Status = status
	modState.UpdatedAt = time.Now()

	if runErr != nil {
		modState.Error = runErr.Error()
	}

	if err := cfg.State.Set(modState); err != nil {
		cfg.UI.Warn(fmt.Sprintf("Failed to save state for %s: %v", modState.Name, err))
	}
}

// recordStateWithChecksums persists the module state including checksums and config hash
// for idempotence tracking. Used after successful installation/update.
func recordStateWithChecksums(cfg *RunConfig, modState *state.ModuleState, mod *Module, status string, runErr error) {
	modState.Status = status
	modState.UpdatedAt = time.Now()

	if runErr != nil {
		modState.Error = runErr.Error()
	}

	// Compute and store checksums for change detection
	if checksum, err := ComputeModuleChecksum(mod, ModuleChecksumExtras(cfg.SysInfo.DotfilesDir, mod, cfg.Config)...); err == nil {
		modState.Checksum = checksum
	} else {
		cfg.UI.Debug(fmt.Sprintf("Failed to compute checksum for %s: %v", mod.Name, err))
	}

	modState.ConfigHash = ComputeConfigHash(mod, cfg.Config)

	if err := cfg.State.Set(modState); err != nil {
		cfg.UI.Warn(fmt.Sprintf("Failed to save state for %s: %v", modState.Name, err))
	}
}

// expandPaths replaces a leading ~ in path with the provided home directory.
// Paths starting with ~/.config/ are redirected to xdgConfigHome, which
// respects the $XDG_CONFIG_HOME environment variable.
func expandPaths(path, homeDir, xdgConfigHome string) string {
	if path == "~" {
		return homeDir
	}
	if strings.HasPrefix(path, "~/.config/") {
		return filepath.Join(xdgConfigHome, path[len("~/.config/"):])
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(homeDir, path[2:])
	}
	return path
}

// promptSkippedByFile reports whether any of a prompt's skip_if_file paths
// already exists on disk, in which case the prompt is moot and its default is
// used. Paths are expanded the same way as file destinations (leading ~ and
// ~/.config). A dangling symlink counts as present (Lstat), since the user has
// clearly already set that path up.
func promptSkippedByFile(p Prompt, sys *sysinfo.SystemInfo) bool {
	for _, raw := range p.SkipIfFile {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		path := expandPaths(raw, sys.HomeDir, sys.XDGConfigHome)
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	return false
}

// boolToStr converts a bool to the string "true" or "false".
func boolToStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// handleInstallFailure handles installation failures by offering rollback options.
// In interactive mode, prompts the user to [S]kip or [U]ndo.
// In unattended mode, records failure and continues.
func handleInstallFailure(cfg *RunConfig, modState *state.ModuleState, mod *Module, installErr error, start time.Time) RunResult {
	// Record failure
	recordStateWithOps(cfg, modState, "failed", installErr)

	// In unattended mode, just return the error
	if cfg.Unattended {
		return RunResult{Module: mod, Error: installErr, Duration: time.Since(start)}
	}

	// Check if rollback is possible
	if !modState.CanRollback() {
		cfg.UI.Warn("No operations to rollback")
		return RunResult{Module: mod, Error: installErr, Duration: time.Since(start)}
	}

	// Show rollback options
	cfg.UI.Info("")
	cfg.UI.Warn(fmt.Sprintf("Installation of %s failed with %d recorded operations", mod.Name, len(modState.Operations)))
	cfg.UI.Info("Options:")
	cfg.UI.Info("  [S]kip - Leave partial installation as-is")
	cfg.UI.Info("  [U]ndo - Rollback changes and clean up")

	// Prompt for action
	choice, promptErr := cfg.UI.PromptChoice("What would you like to do?", []string{"skip", "undo"}, "")
	if promptErr != nil {
		cfg.UI.Warn("Failed to read input, skipping rollback")
		return RunResult{Module: mod, Error: installErr, Duration: time.Since(start)}
	}

	if choice == "undo" {
		cfg.UI.Info("Rolling back changes...")

		// Execute rollback operations
		rollbackCount := 0
		rollbackErrors := 0

		for i := len(modState.Operations) - 1; i >= 0; i-- {
			op := modState.Operations[i]
			if err := executeRollbackOp(cfg, op); err != nil {
				cfg.UI.Warn(fmt.Sprintf("Rollback operation %d failed: %v", i, err))
				rollbackErrors++
			} else {
				rollbackCount++
			}
		}

		// Remove state after rollback
		if err := cfg.State.Remove(mod.Name); err != nil {
			cfg.UI.Warn(fmt.Sprintf("Failed to remove state: %v", err))
		}

		if rollbackErrors > 0 {
			cfg.UI.Warn(fmt.Sprintf("Rolled back %d/%d operations (%d errors)",
				rollbackCount, len(modState.Operations), rollbackErrors))
		} else {
			cfg.UI.Success(fmt.Sprintf("Successfully rolled back %d operations", rollbackCount))
		}
	} else {
		cfg.UI.Info("Skipping rollback, partial installation preserved")
	}

	return RunResult{Module: mod, Error: installErr, Duration: time.Since(start)}
}

// executeRollbackOp executes a single rollback operation.
func executeRollbackOp(cfg *RunConfig, op state.Operation) error {
	cfg.UI.Debug(fmt.Sprintf("Rolling back: %s %s %s", op.Type, op.Action, op.Path))

	switch op.Type {
	case "file_deploy":
		return rollbackFileOp(op)
	case "dir_create":
		return rollbackDirOp(op)
	case "legacy_cleanup":
		return rollbackLegacyCleanup(cfg, op)
	case "script_run":
		// Scripts cannot be automatically rolled back
		cfg.UI.Debug(fmt.Sprintf("Script rollback not supported: %s", op.Path))
		return nil
	case "package_install":
		// Packages are not automatically removed
		cfg.UI.Debug(fmt.Sprintf("Package rollback not supported: %s", op.Path))
		return nil
	default:
		return fmt.Errorf("unknown operation type: %s", op.Type)
	}
}

// rollbackFileOp rolls back a file deployment operation.
func rollbackFileOp(op state.Operation) error {
	switch op.Action {
	case "created", "symlinked":
		// Remove the file/symlink
		if err := os.Remove(op.Path); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("removing %s: %w", op.Path, err)
		}
		return nil

	case "modified":
		// Restore from backup if available
		if backup := op.Metadata["backup_path"]; backup != "" {
			data, err := os.ReadFile(backup)
			if err != nil {
				return fmt.Errorf("reading backup %s: %w", backup, err)
			}
			if err := os.WriteFile(op.Path, data, 0o644); err != nil {
				return fmt.Errorf("restoring %s: %w", op.Path, err)
			}
			os.Remove(backup)
		}
		return nil

	default:
		return fmt.Errorf("unknown file action: %s", op.Action)
	}
}

// rollbackDirOp rolls back a directory creation operation.
func rollbackDirOp(op state.Operation) error {
	// Only remove if empty
	entries, err := os.ReadDir(op.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil // Already gone
		}
		return fmt.Errorf("reading directory %s: %w", op.Path, err)
	}

	if len(entries) == 0 {
		if err := os.Remove(op.Path); err != nil {
			return fmt.Errorf("removing directory %s: %w", op.Path, err)
		}
	}

	return nil
}

// rollbackLegacyCleanup restores a backed-up legacy file. It searches the
// backup directory for the most recent backup matching the original path.
func rollbackLegacyCleanup(cfg *RunConfig, op state.Operation) error {
	cfg.UI.Debug(fmt.Sprintf("Restoring legacy file: %s", op.Path))

	// Find the backup in .backups/ — scan timestamped dirs in reverse order
	backupRoot := filepath.Join(cfg.SysInfo.DotfilesDir, ".backups")
	entries, err := os.ReadDir(backupRoot)
	if err != nil {
		if os.IsNotExist(err) {
			cfg.UI.Warn(fmt.Sprintf("No backups directory found, cannot restore: %s", op.Path))
			return nil
		}
		return fmt.Errorf("reading backup directory: %w", err)
	}

	relPath, err := filepath.Rel(cfg.SysInfo.HomeDir, op.Path)
	if err != nil {
		relPath = filepath.Base(op.Path)
	}

	// Search in reverse (most recent first)
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		if !entry.IsDir() {
			continue
		}
		backupPath := filepath.Join(backupRoot, entry.Name(), relPath)
		if _, statErr := os.Stat(backupPath); statErr == nil {
			// Found the backup — restore it
			if err := copyFile(backupPath, op.Path); err != nil {
				return fmt.Errorf("restoring %s from backup: %w", op.Path, err)
			}
			cfg.UI.Success(fmt.Sprintf("Restored legacy file: %s", op.Path))
			return nil
		}
	}

	cfg.UI.Warn(fmt.Sprintf("No backup found for legacy file: %s", op.Path))
	return nil
}
