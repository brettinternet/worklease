package handle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/brettinternet/worklease/internal/reason"
)

type GitRunner func(cwd string, args ...string) (string, error)

// ContextRoot resolves a checkout root without inheriting hostile Git environment.
func ContextRoot(cwd string, run GitRunner) (string, error) {
	if strings.TrimSpace(cwd) == "" {
		cwd, _ = os.Getwd()
	}
	root, err := filepath.Abs(cwd)
	if err != nil {
		return "", reason.New(reason.ReasonInvalidPath, "working directory is invalid")
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return "", reason.New(reason.ReasonInvalidPath, "working directory is invalid")
	}
	st, err := os.Stat(root)
	if err != nil || !st.IsDir() {
		return "", reason.New(reason.ReasonInvalidPath, "working directory is invalid")
	}
	if run == nil {
		run = defaultGitRunner
	}
	inside, err := run(root, "rev-parse", "--is-inside-work-tree")
	if err == nil && strings.TrimSpace(inside) == "true" {
		top, e := run(root, "rev-parse", "--show-toplevel")
		if e == nil && strings.TrimSpace(top) != "" {
			resolved, e := filepath.EvalSymlinks(strings.TrimSpace(top))
			if e == nil {
				if s, e := os.Stat(resolved); e == nil && s.IsDir() {
					return filepath.Abs(resolved)
				}
			}
		}
	}
	return root, nil
}

// BindingRoots resolves both the per-worktree context root and the main
// checkout root used for repository-wide profile bindings. Non-Git directories
// use the same root for both purposes.
func BindingRoots(cwd string, run GitRunner) (contextRoot, bindingRoot string, err error) {
	contextRoot, err = ContextRoot(cwd, run)
	if err != nil {
		return "", "", err
	}
	if run == nil {
		run = defaultGitRunner
	}
	inside, gitErr := run(contextRoot, "rev-parse", "--is-inside-work-tree")
	if gitErr != nil || strings.TrimSpace(inside) != "true" {
		return contextRoot, contextRoot, nil
	}
	bindingRoot, err = mainWorktreeRoot(contextRoot, run)
	if err != nil {
		return "", "", reason.New(reason.ReasonInvalidPath, "repository checkout root cannot be resolved")
	}
	return contextRoot, bindingRoot, nil
}

func mainWorktreeRoot(contextRoot string, run GitRunner) (string, error) {
	commonOutput, err := run(contextRoot, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	commonDir, err := resolveGitPath(contextRoot, strings.TrimRight(commonOutput, "\r\n"))
	if err != nil {
		return "", err
	}
	currentGitDirOutput, err := run(contextRoot, "rev-parse", "--git-dir")
	if err != nil {
		return "", err
	}
	currentGitDir, err := resolveGitPath(contextRoot, strings.TrimRight(currentGitDirOutput, "\r\n"))
	if err != nil {
		return "", err
	}
	if currentGitDir == commonDir {
		return contextRoot, nil
	}

	worktrees, err := run(contextRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	for _, candidate := range parseWorktreePaths(worktrees) {
		candidate, err = resolveGitPath(contextRoot, candidate)
		if err != nil {
			continue
		}
		gitDirOutput, gitErr := run(candidate, "rev-parse", "--git-dir")
		if gitErr != nil {
			continue
		}
		gitDir, pathErr := resolveGitPath(candidate, strings.TrimRight(gitDirOutput, "\r\n"))
		if pathErr == nil && gitDir == commonDir {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("main worktree was not found")
}

func parseWorktreePaths(output string) []string {
	var paths []string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		path := strings.TrimPrefix(line, "worktree ")
		if strings.HasPrefix(path, `"`) {
			unquoted, err := strconv.Unquote(path)
			if err != nil {
				continue
			}
			path = unquoted
		}
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func resolveGitPath(cwd, path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("git path is empty")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

func defaultGitRunner(cwd string, args ...string) (string, error) {
	cmd := execCommand("git", args...)
	cmd.Dir = cwd
	env := make([]string, 0, len(os.Environ()))
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "GIT_") {
			env = append(env, v)
		}
	}
	cmd.Env = env
	out, err := cmd.Output()
	return string(out), err
}

// execCommand is variable for tests and keeps ContextRoot easy to exercise.
var execCommand = func(name string, args ...string) *exec.Cmd { return exec.Command(name, args...) }

// LegacyContextualPath returns the pre-authority-scoped contextual handle path.
func LegacyContextualPath(home, root, sessionSelector string) string {
	encoded, _ := json.Marshal([]string{root, sessionSelector})
	sum := sha256.Sum256(encoded)
	return filepath.Join(home, "handles", "ctx-"+hex.EncodeToString(sum[:])+".json")
}

// ContextualPath scopes a checkout and session selector to one authority.
func ContextualPath(home, root, sessionSelector, authorityID string) string {
	encoded, _ := json.Marshal([]string{root, sessionSelector, authorityID})
	sum := sha256.Sum256(encoded)
	return filepath.Join(home, "handles", "ctx-"+hex.EncodeToString(sum[:])+".json")
}

// InContextualDirectory reports whether path is a direct child of the private
// directory reserved for automatically selected contextual handles.
func InContextualDirectory(home, path string) bool {
	directory, err := canonicalPath(filepath.Join(home, "handles"))
	if err != nil {
		return false
	}
	candidate, err := canonicalPath(path)
	return err == nil && filepath.Dir(candidate) == directory
}

// ResolveContextualPath returns the authority-scoped path and migrates a
// matching legacy handle while holding both path locks. A legacy handle for a
// different authority is left untouched. If both matching paths exist, neither
// is changed and the caller receives explicit recovery paths.
func ResolveContextualPath(ctx context.Context, home, root, sessionSelector, authorityID string, migrate bool) (string, error) {
	destination := ContextualPath(home, root, sessionSelector, authorityID)
	legacy := LegacyContextualPath(home, root, sessionSelector)
	present, err := ValidateMetadata(legacy)
	if errors.Is(err, os.ErrNotExist) || err == nil && !present {
		return destination, nil
	}
	if err != nil {
		return "", err
	}
	if !migrate {
		legacyHandle, readErr := Read(legacy)
		if readErr != nil {
			if legacyPresent, metadataErr := ValidateMetadata(legacy); (metadataErr == nil && !legacyPresent) || errors.Is(metadataErr, os.ErrNotExist) {
				return destination, nil
			}
			return "", readErr
		}
		if legacyHandle.AuthorityID != authorityID {
			return destination, nil
		}
		if destinationPresent, metadataErr := ValidateMetadata(destination); metadataErr != nil && !errors.Is(metadataErr, os.ErrNotExist) {
			return "", metadataErr
		} else if destinationPresent {
			return "", contextualConflict(legacy, destination)
		}
		return legacy, nil
	}
	locks, err := AcquireLocks(ctx, legacy+".lock", destination+".lock")
	if err != nil {
		return "", err
	}
	defer func() {
		for _, lock := range locks {
			_ = lock.Close()
		}
	}()
	legacyLock, destinationLock := lockForHandlePath(locks, legacy), lockForHandlePath(locks, destination)
	legacyPresent, legacyMetadataErr := ValidateMetadata(legacy)
	if legacyMetadataErr != nil && !errors.Is(legacyMetadataErr, os.ErrNotExist) {
		return "", legacyMetadataErr
	}
	destinationPresent, destinationMetadataErr := ValidateMetadata(destination)
	if destinationMetadataErr != nil && !errors.Is(destinationMetadataErr, os.ErrNotExist) {
		return "", destinationMetadataErr
	}
	if !legacyPresent {
		return destination, nil
	}
	legacyHandle, err := legacyLock.Read(legacy)
	if err != nil {
		return "", err
	}
	if legacyHandle.AuthorityID != authorityID {
		return destination, nil
	}
	if destinationPresent {
		return "", contextualConflict(legacy, destination)
	}
	if err := MoveNoReplace(legacyLock, legacy, destinationLock, destination); err != nil {
		return "", err
	}
	return destination, nil
}

func contextualConflict(legacy, destination string) error {
	return newHandleError(reason.ReasonHandleInUse, fmt.Sprintf("legacy and authority-scoped handles both exist; recover explicitly with --handle %s or --handle %s", legacy, destination))
}

func lockForHandlePath(locks []*Lock, path string) *Lock {
	for _, lock := range locks {
		if lock.Matches(path) {
			return lock
		}
	}
	return nil
}
