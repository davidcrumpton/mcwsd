package detect

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/davidcrumpton/mcwsd/internal"
)

// dockerHubLibrary is the canonical registry prefix for official Docker Hub
// images. Docker implicitly resolves bare names like "golang" to this prefix,
// but Podman only does so for names present in its short-name alias list
// (e.g. "ubuntu") and otherwise fails with "did not resolve to an alias and no
// unqualified-search registries are defined". Emitting fully-qualified
// references keeps the same base image resolvable by both runtimes.
const dockerHubLibrary = "docker.io/library/"

// Detector implements EnvironmentDetector with priority-based detection.
type Detector struct{}

// NewDetector creates a new environment detector.
func NewDetector() *Detector {
	return &Detector{}
}

// HasRepoFiles reports whether dir holds anything besides a .git directory,
// i.e. whether there is a working copy to inspect. A clone of a repository
// whose remote has no commits yet contains only .git and therefore has no repo
// files: there is nothing to detect, even though the directory is a valid
// working clone.
//
// A directory that cannot be read is reported as having files, so an
// unreadable path is never mistaken for an empty repository.
func HasRepoFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		if entry.Name() == ".git" {
			continue
		}
		return true
	}
	return false
}

// Detect scans repoPath and returns an EnvironmentProfile based on priority order.
func (d *Detector) Detect(repoPath string) (*internal.EnvironmentProfile, error) {
	if !HasRepoFiles(repoPath) {
		return d.detectBlank(repoPath)
	}

	// In priority order. A detector returns (nil, nil) when its marker file is
	// absent, and any other error when the marker is present but unusable —
	// in which case the next detector gets a chance. The one exception is an
	// unsafe-value error (see errUnsafeRepoValue): that is propagated instead
	// of falling through, because it means the repository carries a value we
	// must never use, and quietly guessing a different environment would hide
	// it.
	detectors := []func(string) (*internal.EnvironmentProfile, error){
		d.detectDevcontainer,    // 1: .devcontainer/devcontainer.json
		d.detectGo,              // 2: go.mod
		d.detectRust,            // 3: Cargo.toml + optional rust-toolchain.toml
		d.detectPython,          // 4: pyproject.toml
		d.detectPipRequirements, // 5: requirements.txt (no pyproject.toml)
		d.detectNode,            // 6: package.json
		d.detectUnknown,         // 7: none matched
	}
	for _, detect := range detectors {
		profile, err := detect(repoPath)
		if errors.Is(err, errUnsafeRepoValue) {
			return nil, err
		}
		if err == nil && profile != nil {
			return profile, nil
		}
	}
	return nil, nil
}

// errUnsafeRepoValue marks a detection failure caused by a value read out of
// the repository that must not be used: it would be interpolated into a shell
// command or an image reference, and both are repo-controlled inputs.
var errUnsafeRepoValue = errors.New("repository contains an unusable value")

// versionTokenRe is the shape a version-like token must have before it may be
// interpolated into a shell command line or a container image tag. It accepts
// what rustup channels and Python versions actually look like ("stable",
// "1.79.0", "nightly-2024-05-01", "3.11-slim") and nothing that a shell, a
// URL, or an image reference would treat as more than a word.
var versionTokenRe = regexp.MustCompile(`^[0-9A-Za-z._-]{1,32}$`)

// validateVersionToken checks a repo-derived version string, returning an
// error that wraps errUnsafeRepoValue so Detect can propagate it.
func validateVersionToken(what, value string) error {
	if versionTokenRe.MatchString(value) {
		return nil
	}
	// The value is quoted back only after it has failed the character check,
	// so it cannot carry a newline or a terminal escape into a log line.
	return fmt.Errorf("%w: %s %q is not a plain version string", errUnsafeRepoValue, what, sanitizeForError(value))
}

// sanitizeForError renders an arbitrary repo-derived string safely for an
// error message: control characters become '?', and the result is truncated.
func sanitizeForError(s string) string {
	const max = 40
	out := make([]rune, 0, max)
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			r = '?'
		}
		out = append(out, r)
		if len(out) == max {
			return string(out) + "..."
		}
	}
	return string(out)
}

// DevcontainerConfig represents devcontainer.json structure.
type DevcontainerConfig struct {
	Image string `json:"image"`
	Build struct {
		Dockerfile string `json:"dockerfile"`
		Context    string `json:"context"`
	} `json:"build"`
	PostCreateCommand string `json:"postCreateCommand"`
}

func (d *Detector) detectDevcontainer(repoPath string) (*internal.EnvironmentProfile, error) {
	dcPath := filepath.Join(repoPath, ".devcontainer", "devcontainer.json")
	data, err := os.ReadFile(dcPath)
	if err != nil {
		return nil, err // file doesn't exist or unreadable
	}

	var config DevcontainerConfig
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("invalid devcontainer.json: %w", err)
	}

	profile := &internal.EnvironmentProfile{
		Language:          "devcontainer",
		Version:           "latest",
		PackageManager:    "none",
		InstallCommand:    "",
		BaseImage:         config.Image,
		PostCreateCommand: config.PostCreateCommand,
	}

	// If image is specified, use it directly
	if config.Image != "" {
		return profile, nil
	}

	// If build.dockerfile is specified, we'd need to build - for now skip and fall through
	if config.Build.Dockerfile != "" {
		// Has Dockerfile build - fall through to other detectors but keep postCreateCommand
		// For simplicity, return error to trigger fallback
		return nil, nil
	}

	// devcontainer exists but only configures editor extensions - fall through
	// Return nil to indicate we should continue to next detector
	return nil, nil
}

func (d *Detector) detectGo(repoPath string) (*internal.EnvironmentProfile, error) {
	// Extract Go version from "go X.Y" directive
	version := "1.21" // default

	goModPath := filepath.Join(repoPath, "go.mod")
	data, err := os.ReadFile(goModPath)
	if err == nil {
		re := regexp.MustCompile(`(?m)^go\s+(\d+\.\d+)`)
		if matches := re.FindStringSubmatch(string(data)); len(matches) > 1 {
			version = matches[1]
		}
	} else if !hasGoFiles(repoPath) {
		// No go.mod and no .go source files anywhere: not a Go repository.
		return nil, err
	}

	return &internal.EnvironmentProfile{
		Language:       "go",
		Version:        version,
		PackageManager: "go mod",
		InstallCommand: "go mod download",
		BaseImage:      fmt.Sprintf("%sgolang:%s", dockerHubLibrary, version),
	}, nil
}

// hasGoFiles reports whether repoPath contains any .go source file, so a Go
// repository without a go.mod (single-file programs, pre-module layouts) is
// still recognized. .git and vendor subtrees are skipped.
func hasGoFiles(repoPath string) bool {
	found := false
	_ = filepath.WalkDir(repoPath, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			name := entry.Name()
			if name == ".git" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(entry.Name(), ".go") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func (d *Detector) detectRust(repoPath string) (*internal.EnvironmentProfile, error) {
	cargoPath := filepath.Join(repoPath, "Cargo.toml")
	if _, err := os.Stat(cargoPath); err != nil {
		return nil, err
	}

	version := "stable"
	toolchainPath := filepath.Join(repoPath, "rust-toolchain.toml")
	if data, err := os.ReadFile(toolchainPath); err == nil {
		// Parse rust-toolchain.toml for channel. The value is interpolated into
		// the install command that provisioning runs through `sh -c` with the
		// network attached, so it is validated first: the regexp stops at the
		// closing quote, which still leaves ";", "|", "$( )" and backticks
		// available to a hostile toolchain file.
		re := regexp.MustCompile(`channel\s*=\s*"([^"]+)"`)
		if matches := re.FindStringSubmatch(string(data)); len(matches) > 1 {
			version = matches[1]
			if err := validateVersionToken("rust-toolchain.toml channel", version); err != nil {
				return nil, err
			}
		}
	}

	return &internal.EnvironmentProfile{
		Language:       "rust",
		Version:        version,
		PackageManager: "cargo",
		InstallCommand: fmt.Sprintf("rustup install %s && rustup default %s && cargo build", version, version),
		BaseImage:      dockerHubLibrary + "rust:latest",
	}, nil
}

func (d *Detector) detectPython(repoPath string) (*internal.EnvironmentProfile, error) {
	pyprojectPath := filepath.Join(repoPath, "pyproject.toml")
	if _, err := os.Stat(pyprojectPath); err != nil {
		return nil, err
	}

	// Check for poetry.lock
	poetryLockPath := filepath.Join(repoPath, "poetry.lock")
	_, hasPoetryLock := os.Stat(poetryLockPath)

	// Check for .python-version
	pythonVersion, err := pythonVersionFromFile(repoPath)
	if err != nil {
		return nil, err
	}

	if hasPoetryLock == nil {
		// Use Poetry
		return &internal.EnvironmentProfile{
			Language:       "python",
			Version:        pythonVersion,
			PackageManager: "poetry",
			InstallCommand: "poetry install",
			BaseImage:      fmt.Sprintf("%spython:%s", dockerHubLibrary, pythonVersion),
		}, nil
	}

	// No poetry.lock - use pip install -e .
	return &internal.EnvironmentProfile{
		Language:       "python",
		Version:        pythonVersion,
		PackageManager: "pip",
		InstallCommand: "python -m venv .venv && .venv/bin/pip install -e .",
		BaseImage:      fmt.Sprintf("%spython:%s", dockerHubLibrary, pythonVersion),
	}, nil
}

func (d *Detector) detectPipRequirements(repoPath string) (*internal.EnvironmentProfile, error) {
	reqPath := filepath.Join(repoPath, "requirements.txt")
	if _, err := os.Stat(reqPath); err != nil {
		return nil, err
	}

	// Also check that pyproject.toml doesn't exist (caller's responsibility per spec)
	pyprojectPath := filepath.Join(repoPath, "pyproject.toml")
	if _, err := os.Stat(pyprojectPath); err == nil {
		return nil, fmt.Errorf("pyproject.toml exists, should use detectPython instead")
	}

	pythonVersion, err := pythonVersionFromFile(repoPath)
	if err != nil {
		return nil, err
	}

	return &internal.EnvironmentProfile{
		Language:       "python",
		Version:        pythonVersion,
		PackageManager: "pip",
		InstallCommand: "python -m venv .venv && .venv/bin/pip install -r requirements.txt",
		BaseImage:      fmt.Sprintf("%spython:%s", dockerHubLibrary, pythonVersion),
	}, nil
}

// pythonVersionFromFile reads the repo's .python-version, falling back to the
// default when the file is absent or empty. The value becomes a container
// image tag (docker.io/library/python:<version>), so it is validated: a repo
// must not be able to name an arbitrary image reference through it.
func pythonVersionFromFile(repoPath string) (string, error) {
	const fallback = "3.11"
	verData, err := os.ReadFile(filepath.Join(repoPath, ".python-version"))
	if err != nil {
		return fallback, nil
	}
	version := strings.TrimSpace(string(verData))
	if version == "" {
		return fallback, nil
	}
	if err := validateVersionToken(".python-version", version); err != nil {
		return "", err
	}
	return version, nil
}

func (d *Detector) detectNode(repoPath string) (*internal.EnvironmentProfile, error) {
	pkgJSONPath := filepath.Join(repoPath, "package.json")
	data, err := os.ReadFile(pkgJSONPath)
	if err != nil {
		return nil, err
	}

	var pkg struct {
		PackageManager string `json:"packageManager"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, fmt.Errorf("invalid package.json: %w", err)
	}

	// Determine package manager
	packageManager := "npm"
	installCommand := "npm ci"

	// Check packageManager field first (Corepack-style)
	if pkg.PackageManager != "" {
		// e.g., "pnpm@8.6.0" or "yarn@3.2.0"
		parts := strings.Split(pkg.PackageManager, "@")
		if len(parts) >= 1 {
			packageManager = parts[0]
		}
		switch packageManager {
		case "pnpm":
			installCommand = "pnpm install"
		case "yarn":
			installCommand = "yarn install"
		case "npm":
			installCommand = "npm ci"
		}
	} else {
		// Check for lock files
		if _, err := os.Stat(filepath.Join(repoPath, "pnpm-lock.yaml")); err == nil {
			packageManager = "pnpm"
			installCommand = "pnpm install"
		} else if _, err := os.Stat(filepath.Join(repoPath, "yarn.lock")); err == nil {
			packageManager = "yarn"
			installCommand = "yarn install"
		} else if _, err := os.Stat(filepath.Join(repoPath, "package-lock.json")); err == nil {
			packageManager = "npm"
			installCommand = "npm ci"
		}
	}

	return &internal.EnvironmentProfile{
		Language:       "node",
		Version:        "latest",
		PackageManager: packageManager,
		InstallCommand: installCommand,
		BaseImage:      dockerHubLibrary + "node:latest",
	}, nil
}

// genericToolchainImage is the fallback base image for repositories whose
// language and package manager could not be detected. It is deliberately
// broad (git, curl, build tools and common development libraries) so an agent
// can inspect the repo and install whatever the project actually needs at
// runtime instead of the daemon guessing up front. It is only meaningful to
// container runtimes; the backend blanks it once the runtime is known to be a
// jail/zone/vm/process runtime (which ignore BaseImage).
const genericToolchainImage = dockerHubLibrary + "buildpack-deps:stable"

func (d *Detector) detectUnknown(repoPath string) (*internal.EnvironmentProfile, error) {
	// Language stays "unknown" and InstallCommand stays empty on purpose:
	// there is nothing to auto-install. The agent is expected to inspect the
	// repo and set the environment up itself (see the mcwsd tool contract).
	//
	// PackageManager "none" means only that no *project* package manager was
	// recognized. It does NOT mean the runtime has no package manager; the
	// backend fills in SystemPackageManager/SystemInstallCommand once the
	// runtime OS is known. Say so explicitly, because agents otherwise read
	// "none" as "I cannot install anything".
	return &internal.EnvironmentProfile{
		Language:       "unknown",
		Version:        "latest",
		PackageManager: "none",
		InstallCommand: "",
		BaseImage:      genericToolchainImage,
		Notes: "No project language or package manager was detected from the repo files. " +
			"This is not an error. package_manager \"none\" refers to the project's own dependencies only; " +
			"the runtime OS still has a system package manager (see system_package_manager/system_install_command). " +
			"Inspect the repo (README, Makefile, build files, source) to determine how to build it, and install any " +
			"missing system tools with the system install command.",
	}, nil
}

func (d *Detector) detectBlank(repoPath string) (*internal.EnvironmentProfile, error) {
	// An empty *repository* is blank for detection purposes — there are no
	// files to inspect — but it is not the same as a workspace created without
	// a repository: origin is configured, so whatever the agent creates here
	// can be committed and pushed. Say so, or the agent will look for a way to
	// clone the repository it is already in.
	if _, err := os.Stat(filepath.Join(repoPath, ".git")); err == nil {
		return &internal.EnvironmentProfile{
			Language:       "blank",
			Version:        "latest",
			PackageManager: "none",
			BaseImage:      genericToolchainImage,
			Notes: "This repository is empty: it has no commits or files yet. " +
				"The workspace is already a clone of it, so there is nothing to fetch — " +
				"create the project files here, then commit and push them.",
		}, nil
	}
	return &internal.EnvironmentProfile{
		Language:       "blank",
		Version:        "latest",
		PackageManager: "none",
		BaseImage:      genericToolchainImage,
		Notes: "This is a blank workspace with no repository files. " +
			"Create or write the project files first, then inspect them before installing dependencies.",
	}, nil
}

// ApplyOverrides patches a detected EnvironmentProfile with caller-supplied
// values. It is the explicit escape hatch for repositories whose environment
// cannot be (or should not be) auto-detected: the caller pins whatever it
// already knows. Only non-empty values are applied; unknown keys are ignored.
//
// Supported keys mirror the EnvironmentProfile JSON tags:
//
//	language, version, package_manager, install_command, base_image,
//	post_create_command, system_package_manager, system_install_command,
//	notes
//
// If profile is nil a new one is allocated, so an override can fully define
// the environment without any detection at all.
func ApplyOverrides(profile *internal.EnvironmentProfile, overrides map[string]string) *internal.EnvironmentProfile {
	if len(overrides) == 0 {
		return profile
	}
	if profile == nil {
		profile = &internal.EnvironmentProfile{}
	}
	for key, value := range overrides {
		if value == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(key)) {
		case "language":
			profile.Language = value
		case "version":
			profile.Version = value
		case "package_manager":
			profile.PackageManager = value
		case "install_command":
			profile.InstallCommand = value
		case "base_image":
			profile.BaseImage = value
		case "post_create_command":
			profile.PostCreateCommand = value
		case "system_package_manager":
			profile.SystemPackageManager = value
		case "system_install_command":
			profile.SystemInstallCommand = value
		case "notes":
			profile.Notes = value
		}
	}
	return profile
}
