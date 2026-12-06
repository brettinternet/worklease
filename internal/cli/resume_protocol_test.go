package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/osc7577"
	"github.com/brettinternet/worklease/internal/runs"
	"github.com/brettinternet/worklease/internal/testkit"
)

// Catches target-flag regressions on bare interactive Claims TUI launch,
// ensuring OSC 7577 resume commands with --home/--config/--profile/--local
// re-enter the TUI while --json, --version, subcommands, and pipes do not.
func TestBareInteractiveAllowsAuthorityTargetFlags(t *testing.T) {
	t.Parallel()
	master, slave, err := openPTY(t)
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"bare", []string{"worklease"}, true},
		{"local", []string{"worklease", "--local"}, true},
		{"home", []string{"worklease", "--home", "/tmp/wl"}, true},
		{"short home", []string{"worklease", "-H", "/tmp/wl"}, true},
		{"home equals", []string{"worklease", "--home=/tmp/wl"}, true},
		{"profile and config", []string{"worklease", "--config", "/tmp/c.yaml", "--profile", "team"}, true},
		{"incomplete home", []string{"worklease", "--home"}, false},
		{"json with home", []string{"worklease", "--home", "/tmp/wl", "--json"}, false},
		{"version", []string{"worklease", "--version"}, false},
		{"subcommand with home", []string{"worklease", "--home", "/tmp/wl", "list"}, false},
	} {
		if got := bareInteractive(tc.args, slave, slave); got != tc.want {
			t.Errorf("%s: bareInteractive(%v)=%t, want %t", tc.name, tc.args, got, tc.want)
		}
	}
}

// Catches flag/env provenance loss or malformed leading-dash flag values when
// building OSC 7577 relaunch argv for Claims TUI, watch, and serve.
func TestResumeSpecBuilders(t *testing.T) {
	t.Parallel()

	localEnv := &authorityContext{
		Config: config.Config{
			Home:       "/state/worklease",
			ConfigPath: "/cfg/worklease.yaml",
			Sources:    map[string]string{"home": "env", "config_path": "default"},
		},
		ProfileName:     "local",
		SelectionSource: "forced-local",
	}
	argv, cwd := claimsResumeSpec([]string{"worklease"}, localEnv)
	want := []string{"worklease", "--home", "/state/worklease", "--local"}
	if !slices.Equal(argv, want) || !filepath.IsAbs(cwd) {
		t.Fatalf("claimsResumeSpec = (%q, %q), want (%q, abs)", argv, cwd, want)
	}

	remoteDash := &authorityContext{
		Config: config.Config{
			Home:       "/state/worklease",
			ConfigPath: "/cfg/worklease.yaml",
			Sources:    map[string]string{"home": "default", "config_path": "flag"},
		},
		ProfileName:     "-team",
		SelectionSource: "env",
		Remote:          true,
	}
	argv, _ = claimsResumeSpec([]string{"worklease"}, remoteDash)
	want = []string{"worklease", "--config", "/cfg/worklease.yaml", "--profile=-team"}
	if !slices.Equal(argv, want) {
		t.Fatalf("remote claimsResumeSpec = %q, want %q", argv, want)
	}

	watchArgv, _ := watchResumeSpec([]string{"worklease"}, nil, localEnv, []string{"coordination:a", "-dash"}, "cur-1", "free", 2*time.Minute)
	wantWatch := []string{"worklease", "--home", "/state/worklease", "--local", "watch", "--resource", "coordination:a", "--resource=-dash", "--cursor", "cur-1", "--until", "free"}
	if !slices.Equal(watchArgv, wantWatch) {
		t.Fatalf("watchResumeSpec = %q, want %q", watchArgv, wantWatch)
	}

	serveArgv, _ := serveResumeSpec([]string{"worklease"}, nil, "/etc/worklease/server.yaml")
	wantServe := []string{"worklease", "serve", "--server-config", "/etc/worklease/server.yaml"}
	if !slices.Equal(serveArgv, wantServe) {
		t.Fatalf("serveResumeSpec = %q, want %q", serveArgv, wantServe)
	}
}

// Catches OSC7577_TOKEN leaking to supervised run workers or guarded exec
// children, which must never forge terminal resume records for their parent.
func TestChildProcessesStripOSC7577Token(t *testing.T) {
	home, env := testkit.Home(t)
	for k, v := range env {
		t.Setenv(k, v)
	}
	t.Setenv(osc7577.TokenEnv, "super-secret-resume-token-123456")

	workerEnv := runs.WorkerEnv(os.Environ())
	for _, entry := range workerEnv {
		if strings.HasPrefix(entry, osc7577.TokenEnv+"=") {
			t.Fatalf("runs.WorkerEnv leaked %s", osc7577.TokenEnv)
		}
	}

	// Verify guarded exec strips OSC7577_TOKEN from the child process.
	var out, stderr bytes.Buffer
	if err := Run(context.Background(), []string{"worklease", "acquire", "--local", "--home", home, "--resource", "coordination:strip-token"}, "dev", "unknown", "unknown", &out, &stderr); err != nil {
		t.Fatalf("acquire: %v %s", err, stderr.String())
	}
	out.Reset()
	stderr.Reset()
	if err := Run(context.Background(), []string{"worklease", "exec", "--local", "--home", home, "--", "sh", "-c", `test -z "${OSC7577_TOKEN:-}"`}, "dev", "unknown", "unknown", &out, &stderr); err != nil {
		t.Fatalf("guarded exec leaked OSC7577_TOKEN to child: %v stdout=%s stderr=%s", err, out.String(), stderr.String())
	}
}
