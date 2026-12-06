package testkit

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Home creates an owner-private state directory and returns an isolated
// environment map. It never changes the process environment.
func Home(t testing.TB) (string, map[string]string) {
	t.Helper()
	root := t.TempDir()
	paths := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"WORKLEASE_HOME":  filepath.Join(root, "worklease"),
	}
	for key, path := range paths {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("create isolated %s: %v", key, err)
		}
		if err := chmod(path, 0o700); err != nil {
			t.Fatalf("make isolated %s private: %v", key, err)
		}
	}
	// Windows resolves the user home from USERPROFILE.
	paths["USERPROFILE"] = paths["HOME"]
	return paths["WORKLEASE_HOME"], paths
}

// IsolateProcessEnvironment replaces ambient user and Worklease configuration
// with owner-private temporary roots. It returns a cleanup function restoring
// the caller's environment after the test binary finishes.
func IsolateProcessEnvironment() (func(), error) {
	temp := os.TempDir()
	if windows {
		// Expand 8.3 short names such as RUNNER~1 so test paths match the
		// resolved paths Worklease reports.
		long, err := filepath.EvalSymlinks(temp)
		if err != nil {
			return nil, fmt.Errorf("resolve temporary directory: %w", err)
		}
		temp = long
	}
	root, err := os.MkdirTemp(temp, "worklease-test-")
	if err != nil {
		return nil, fmt.Errorf("create test environment: %w", err)
	}
	if err := chmod(root, 0o700); err != nil {
		_ = os.RemoveAll(root)
		return nil, fmt.Errorf("make test environment private: %w", err)
	}
	paths := map[string]string{
		"HOME":            filepath.Join(root, "home"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
	}
	for key, path := range paths {
		if err := os.Mkdir(path, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("create isolated %s: %w", key, err)
		}
	}
	// Windows resolves the user home from USERPROFILE.
	paths["USERPROFILE"] = paths["HOME"]
	if windows {
		paths["TMP"], paths["TEMP"] = temp, temp
	}

	before := append([]string(nil), os.Environ()...)
	preserve := helperEnvironmentForInvocation(before, os.Args)
	for _, entry := range before {
		key, _, ok := strings.Cut(entry, "=")
		// Contact lookup must not reach the developer's live agents, and tests
		// must not emit OSC 7577 reports into the developer's terminal.
		if ok && (strings.HasPrefix(key, "WORKLEASE_") || strings.HasPrefix(key, "GIT_") || key == "CLAUDE_CONFIG_DIR" || key == "HERDR_SOCKET_PATH" || key == "OSC7577_TOKEN") {
			_ = os.Unsetenv(key)
		}
	}
	for key, value := range paths {
		if err := os.Setenv(key, value); err != nil {
			restoreEnvironment(before)
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("set isolated %s: %w", key, err)
		}
	}
	for key, value := range preserve {
		if err := os.Setenv(key, value); err != nil {
			restoreEnvironment(before)
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("preserve test helper %s: %w", key, err)
		}
	}
	return func() {
		restoreEnvironment(before)
		_ = os.RemoveAll(root)
	}, nil
}

var testHelperInvocations = map[string][]string{
	"TestDriverProcessHelper":                     {"WORKLEASE_DRIVER_HELPER"},
	"TestGuardHelperProcess":                      {"WORKLEASE_GO_HELPER"},
	"TestHandleCLIProcessHelper":                  {"WORKLEASE_HANDLE_TEST_HELPER"},
	"TestHostedLockSurvivesPausedHolder":          {"WORKLEASE_HOSTED_HOLDER", "WORKLEASE_HOSTED_HOME"},
	"TestOSC7577ProcessHelper":                    {"WORKLEASE_OSC7577_HELPER", "WORKLEASE_OSC7577_ARGS", "WORKLEASE_OSC7577_HOME", "OSC7577_TOKEN"},
	"TestProcessHelper":                           {"WORKLEASE_TEST_HELPER"},
	"TestStoreEventProcessHelper":                 {"WORKLEASE_STORE_EVENT_HOME", "WORKLEASE_STORE_EVENT_RESULT"},
	"TestWatchSubprocessEventWakesFilteredWaiter": {"WORKLEASE_WATCH_HELPER", "WORKLEASE_WATCH_HOME", "WORKLEASE_WATCH_CURSOR"},
}

func helperEnvironmentForInvocation(environment, arguments []string) map[string]string {
	allowed := map[string]bool{}
	for testName, keys := range testHelperInvocations {
		for _, argument := range arguments {
			if strings.HasPrefix(argument, "-test.run=") && strings.Contains(argument, testName) {
				for _, key := range keys {
					allowed[key] = true
				}
			}
		}
	}
	preserved := map[string]string{}
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok && allowed[key] {
			preserved[key] = value
		}
	}
	return preserved
}

func restoreEnvironment(entries []string) {
	current := os.Environ()
	for _, entry := range current {
		key, _, ok := strings.Cut(entry, "=")
		if ok {
			_ = os.Unsetenv(key)
		}
	}
	for _, entry := range entries {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			_ = os.Setenv(key, value)
		}
	}
}

// Environment returns a deterministic child environment. WORKLEASE_* and
// GIT_* entries from base are removed before overrides are applied.
func Environment(base []string, overrides map[string]string) []string {
	values := make(map[string]string)
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || strings.HasPrefix(key, "WORKLEASE_") || strings.HasPrefix(key, "GIT_") {
			continue
		}
		values[key] = value
	}
	for key, value := range overrides {
		values[key] = value
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := make([]string, 0, len(keys))
	for _, key := range keys {
		result = append(result, key+"="+values[key])
	}
	return result
}
