package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/worklease/internal/osc7577"
	urfave "github.com/urfave/cli/v3"
	"golang.org/x/term"
)

type resumeSession struct {
	mu       sync.Mutex
	out      io.Writer
	reporter *osc7577.Reporter
	argv     []string
	cwd      string
	restore  func()
}

func newResumeSession(out io.Writer, argv []string, cwd string) *resumeSession {
	if !isTerminalWriter(out) {
		return nil
	}
	reporter, restore := osc7577.FromEnv()
	if !reporter.Enabled() {
		restore()
		return nil
	}
	return &resumeSession{
		out:      out,
		reporter: reporter,
		argv:     argv,
		cwd:      cwd,
		restore:  restore,
	}
}

func (r *resumeSession) Report() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq := r.reporter.Report(r.argv, r.cwd); seq != "" {
		_, _ = io.WriteString(r.out, seq)
	}
}

func (r *resumeSession) Clear() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if seq := r.reporter.Clear(); seq != "" {
		_, _ = io.WriteString(r.out, seq)
	}
}

func (r *resumeSession) Close() {
	if r == nil {
		return
	}
	r.restore()
}

func isTerminalWriter(w io.Writer) bool {
	file, ok := w.(*os.File)
	return ok && file != nil && term.IsTerminal(int(file.Fd()))
}

func resolveResumeCommand(args []string) string {
	arg0 := "worklease"
	if len(args) > 0 && args[0] != "" {
		arg0 = args[0]
	}
	return osc7577.ResolveCommand(arg0, os.Executable)
}

func absWorkingDir() string {
	wd, err := os.Getwd()
	if err != nil || wd == "" {
		return ""
	}
	abs, err := filepath.Abs(wd)
	if err != nil {
		return ""
	}
	return abs
}

func appendFlag(argv []string, flag, value string) []string {
	if strings.HasPrefix(value, "-") {
		return append(argv, flag+"="+value)
	}
	return append(argv, flag, value)
}

func appendAuthorityTargetFlags(argv []string, backend *authorityContext) []string {
	if backend == nil {
		return argv
	}
	if src := backend.Config.Sources["config_path"]; (src == "flag" || src == "env") && backend.Config.ConfigPath != "" {
		argv = appendFlag(argv, "--config", backend.Config.ConfigPath)
	}
	if src := backend.Config.Sources["home"]; (src == "flag" || src == "env") && backend.Config.Home != "" {
		argv = appendFlag(argv, "--home", backend.Config.Home)
	}
	if backend.SelectionSource == "forced-local" {
		argv = append(argv, "--local")
	} else if (backend.SelectionSource == "flag" || backend.SelectionSource == "env") && backend.ProfileName != "" {
		argv = appendFlag(argv, "--profile", backend.ProfileName)
	}
	return argv
}

func claimsResumeSpec(args []string, backend *authorityContext) ([]string, string) {
	argv := appendAuthorityTargetFlags([]string{resolveResumeCommand(args)}, backend)
	return argv, absWorkingDir()
}

func watchResumeSpec(args []string, cmd *urfave.Command, backend *authorityContext, resources []string, cursor, until string, timeout time.Duration) ([]string, string) {
	argv := appendAuthorityTargetFlags([]string{resolveResumeCommand(args)}, backend)
	argv = append(argv, "watch")
	for _, r := range resources {
		argv = appendFlag(argv, "--resource", r)
	}
	if cursor != "" {
		argv = appendFlag(argv, "--cursor", cursor)
	}
	if until != "" {
		argv = appendFlag(argv, "--until", until)
	}
	if cmd != nil && cmd.IsSet("timeout") {
		argv = appendFlag(argv, "--timeout", timeout.String())
	}
	return argv, absWorkingDir()
}

func serveResumeSpec(args []string, cmd *urfave.Command, configPath string) ([]string, string) {
	argv := []string{resolveResumeCommand(args), "serve"}
	if configPath != "" {
		argv = appendFlag(argv, "--server-config", configPath)
	}
	if cmd != nil {
		if cmd.Bool("allow-insecure-http") {
			argv = append(argv, "--allow-insecure-http")
		}
		if cmd.IsSet("log-format") {
			if format := strings.TrimSpace(cmd.String("log-format")); format != "" {
				argv = appendFlag(argv, "--log-format", format)
			}
		}
		if cmd.IsSet("metrics-listen") {
			if listen := strings.TrimSpace(cmd.String("metrics-listen")); listen != "" {
				argv = appendFlag(argv, "--metrics-listen", listen)
			}
		}
	}
	return argv, absWorkingDir()
}
