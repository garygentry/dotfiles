package module

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/garygentry/dotfiles/internal/config"
)

// ModuleChecksumExtras lists inputs outside the module directory. Use the
// same paths when planning, reporting status and recording a successful run.
func ModuleChecksumExtras(dotfilesDir string, mod *Module, cfg *config.Config) []string {
	files := []string{filepath.Join(dotfilesDir, "lib", "helpers.sh")}
	if mod.Name != "mise" {
		return files
	}
	// Resolve the optional lock just as modules/mise/install.sh does. The
	// config hash only sees the path, which stays the same across re-locks.
	lock, _ := cfg.Modules["mise"]["lockfile"].(string)
	if lock != "" {
		if !filepath.IsAbs(lock) {
			base := cfg.ContentDir
			if base == "" {
				base = dotfilesDir
			}
			lock = filepath.Join(base, lock)
		}
		files = append(files, lock)
	}
	return files
}

// ComputeModuleChecksum calculates a SHA256 hash of the module's definition
// and implementation files. This hash changes whenever the module.yml file,
// install script, verify script, any OS-specific script, or any file the module
// deploys is modified.
//
// Files included in the hash (if they exist):
//   - module.yml
//   - install.sh
//   - verify.sh
//   - os/<os_name>.sh (for all detected OS files)
//   - every source listed under the module's files: entries
//
// This enables detection of module updates that require re-running installation.
//
// The deployed sources matter as much as the scripts. shouldDeployFile already
// redeploys a file whose source has changed, but it never gets the chance if the
// module is skipped as up-to-date first — so a module whose only change was to a
// template or copied config would report success while leaving the old content in
// place. Symlinked sources are live regardless of what this hash says; templates
// and copies are not.
//
// extraFiles are additional files whose content affects the module's behavior
// but which live outside mod.Dir — notably lib/helpers.sh, which every install
// and verify script sources. Callers must pass the same extraFiles for both the
// idempotence check and the state recording, or the checksum would differ every
// run. Changing a shared helper thus re-runs each module once (the same one-time
// cost as any other definition change).
func ComputeModuleChecksum(mod *Module, extraFiles ...string) (string, error) {
	h := sha256.New()

	// Collect all files that define this module's behavior
	filesToHash := []string{
		filepath.Join(mod.Dir, "module.yml"),
		filepath.Join(mod.Dir, "install.sh"),
		filepath.Join(mod.Dir, "verify.sh"),
	}
	filesToHash = append(filesToHash, extraFiles...)

	// Add the sources of every file the module deploys
	for _, f := range mod.Files {
		if f.Source == "" {
			continue
		}
		src := filepath.Join(mod.Dir, f.Source)
		// A directory source would fail the copy below rather than be skipped as
		// missing; no module has one today, but the hash should not be the thing
		// that breaks when one appears.
		if info, err := os.Stat(src); err == nil && info.IsDir() {
			continue
		}
		filesToHash = append(filesToHash, src)
	}

	// Add OS-specific scripts
	osDir := filepath.Join(mod.Dir, "os")
	if osEntries, err := os.ReadDir(osDir); err == nil {
		for _, entry := range osEntries {
			if !entry.IsDir() && filepath.Ext(entry.Name()) == ".sh" {
				filesToHash = append(filesToHash, filepath.Join(osDir, entry.Name()))
			}
		}
	}

	// Sort for deterministic ordering
	sort.Strings(filesToHash)

	// Hash each file's content
	for _, fpath := range filesToHash {
		if err := hashFileInto(h, fpath); err != nil {
			// Skip files that don't exist (optional scripts)
			if !os.IsNotExist(err) {
				return "", fmt.Errorf("hashing %s: %w", fpath, err)
			}
		}
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeConfigHash calculates a SHA256 hash of the user configuration
// settings that affect this module. This includes the User section and
// any module-specific settings from the Modules map.
//
// The hash changes when:
//   - User name, email, or github_user changes
//   - Module-specific config values change (from config.modules.<name>)
//
// This enables re-running modules when their configuration changes,
// even if the module definition itself hasn't changed.
func ComputeConfigHash(mod *Module, cfg *config.Config) string {
	h := sha256.New()

	// Hash user config (affects templates, prompts, etc.)
	userJSON, _ := json.Marshal(cfg.User)
	h.Write(userJSON)

	// Hash module-specific config if it exists
	if modCfg, exists := cfg.Modules[mod.Name]; exists {
		// Sort keys for deterministic hashing
		keys := make([]string, 0, len(modCfg))
		for k := range modCfg {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		// Hash key-value pairs in sorted order
		for _, k := range keys {
			h.Write([]byte(k))
			valueJSON, _ := json.Marshal(modCfg[k])
			h.Write(valueJSON)
		}
	}

	return hex.EncodeToString(h.Sum(nil))
}

// ComputeFileHash calculates the SHA256 hash of a file's content.
// Returns an error if the file cannot be read.
func ComputeFileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil)), nil
}

// hashFileInto reads a file and writes its content to the provided hash.
// Used as a helper for ComputeModuleChecksum.
func hashFileInto(h io.Writer, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Include filename in hash for uniqueness
	h.Write([]byte(filepath.Base(path)))
	h.Write([]byte{0}) // separator

	_, err = io.Copy(h, f)
	return err
}
