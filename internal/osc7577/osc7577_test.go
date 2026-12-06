package osc7577

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// Catches wire-format, base64, key ordering, or SHA-256 MAC drift against the
// official Program Resume Protocol (OSC 7577) specification examples.
func TestSpecVectors(t *testing.T) {
	t.Parallel()
	const token = "dummy-token-replace-me"
	at := time.Unix(1795543200, 0)

	got, err := formatReportForOS(token, 74877, at, []string{"nvim", "-S", "/home/user/.local/state/nvim/sessions/8f2c1d.vim"}, "", "linux")
	want := "\x1b]7577;pid=74877:time=1795543200:argv=bnZpbQ==,LVM=,L2hvbWUvdXNlci8ubG9jYWwvc3RhdGUvbnZpbS9zZXNzaW9ucy84ZjJjMWQudmlt:mac=9dbb99bfb856749a87563839d7ce9062818d78cf25909db93f309e0cd3b1909b\x1b\\"
	if err != nil || got != want {
		t.Fatalf("nvim report:\ngot:  %q (%v)\nwant: %q", got, err, want)
	}

	got, err = FormatClear(token, 74877, at)
	want = "\x1b]7577;pid=74877:time=1795543200:clear=1:mac=c30603369f98fef581a4098be889175b0c74f0641e49f8b25f4326cb38f97c93\x1b\\"
	if err != nil || got != want {
		t.Fatalf("clear:\ngot:  %q (%v)\nwant: %q", got, err, want)
	}

	got, err = formatReportForOS(token, 74877, at, []string{"lazygit"}, "/home/user/src/project", "linux")
	want = "\x1b]7577;pid=74877:time=1795543200:argv=bGF6eWdpdA==:cwd=L2hvbWUvdXNlci9zcmMvcHJvamVjdA==:mac=35cb909805c380336efd3689a125acc774a9dec8422a1d21492ebec06ca758e1\x1b\\"
	if err != nil || got != want {
		t.Fatalf("lazygit report:\ngot:  %q (%v)\nwant: %q", got, err, want)
	}

	got, err = formatReportForOS(token, 90412, at, []string{"resume-wrap", "ssh", "devbox"}, "", "linux")
	want = "\x1b]7577;pid=90412:time=1795543200:argv=cmVzdW1lLXdyYXA=,c3No,ZGV2Ym94:mac=e76149d0ba54a83570ffab0583867dacdfa23928ba9d18604f0badea88b62b65\x1b\\"
	if err != nil || got != want {
		t.Fatalf("wrapper report:\ngot:  %q (%v)\nwant: %q", got, err, want)
	}
}

// Catches emitting reports that terminals must reject or ignore: relative
// paths, leading-dash command names, control characters, invalid UTF-8,
// Windows path forms, token leaks, and minimum protocol size limits.
func TestValidationAndLimits(t *testing.T) {
	t.Parallel()
	const token = "secret-token-never-emitted"
	at := time.Unix(1795543200, 0)

	// Empty non-first argument is valid; empty first argument is invalid.
	if seq, err := formatReportForOS(token, 42, at, []string{"worklease", ""}, "/work", "linux"); err != nil {
		t.Fatalf("empty non-first arg rejected: %v", err)
	} else if strings.Contains(seq, token) {
		t.Fatalf("token leaked in sequence: %q", seq)
	}

	invalid := []struct {
		name string
		goos string
		argv []string
		cwd  string
	}{
		{"empty argv", "linux", nil, ""},
		{"empty argv0", "linux", []string{""}, ""},
		{"dash argv0", "linux", []string{"-worklease"}, ""},
		{"relative argv0 unix", "linux", []string{"./bin/worklease"}, ""},
		{"relative cwd unix", "linux", []string{"worklease"}, "project"},
		{"newline in arg", "linux", []string{"worklease", "a\nb"}, "/work"},
		{"del in arg", "linux", []string{"worklease", "a\x7fb"}, "/work"},
		{"c1 control in cwd", "linux", []string{"worklease"}, "/work/\u0085dir"},
		{"invalid utf8", "linux", []string{"worklease", string([]byte{0xff})}, "/work"},
		{"windows root-relative backslash", "windows", []string{"worklease"}, `\code`},
		{"windows root-relative slash", "windows", []string{"worklease"}, `/code`},
		{"windows drive-relative", "windows", []string{"worklease"}, `C:code`},
		{"windows file-url path", "windows", []string{"worklease"}, `/C:/Users/me/code`},
		{"windows incomplete unc", "windows", []string{"worklease"}, `\\server`},
		{"windows bare colon", "windows", []string{`C:worklease`}, ""},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := formatReportForOS(token, 42, at, tc.argv, tc.cwd, tc.goos); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	for _, validWin := range []struct {
		argv []string
		cwd  string
	}{
		{[]string{"worklease.exe"}, `C:\Users\me\code`},
		{[]string{`C:\bin\worklease.exe`}, `C:/Users/me/code`},
		{[]string{`\\server\share\worklease.exe`}, `\\server\share\code`},
	} {
		if _, err := formatReportForOS(token, 42, at, validWin.argv, validWin.cwd, "windows"); err != nil {
			t.Fatalf("valid Windows report %+v failed: %v", validWin, err)
		}
	}

	tooMany := make([]string, MaxArgv+1)
	for i := range tooMany {
		tooMany[i] = "a"
	}
	tooMany[0] = "worklease"
	if _, err := formatReportForOS(token, 42, at, tooMany, "", "linux"); !errors.Is(err, ErrInvalidReport) {
		t.Fatalf("65 args: got %v, want ErrInvalidReport", err)
	}

	if _, err := formatReportForOS(token, 42, at, []string{"worklease", strings.Repeat("x", 1600)}, "", "linux"); !errors.Is(err, ErrTooLong) {
		t.Fatalf("oversized report: got %v, want ErrTooLong", err)
	}
}

// Catches a stale record staying active after a command becomes unreportable
// or Clear emitting spurious clear=1 sequences when nothing was reported.
func TestReporterLifecycle(t *testing.T) {
	t.Parallel()
	const token = "dummy-token-replace-me"
	r := &Reporter{
		token: token,
		pid:   74877,
		now:   func() time.Time { return time.Unix(1795543200, 0) },
		goos:  "linux",
	}
	if got := r.Clear(); got != "" {
		t.Fatalf("clear before report = %q, want empty", got)
	}
	if got := r.Report([]string{"worklease"}, "/repo"); !strings.Contains(got, ":argv=") {
		t.Fatalf("report = %q", got)
	}
	// Transition to an unreportable command must clear the active record once.
	if got := r.Report([]string{"worklease", "bad\narg"}, "/repo"); !strings.Contains(got, ":clear=1:") {
		t.Fatalf("unreportable transition = %q, want clear=1", got)
	}
	if got := r.Report([]string{"worklease", "bad\narg"}, "/repo"); got != "" {
		t.Fatalf("second unreportable report = %q, want empty", got)
	}
	if got := r.Report([]string{"worklease"}, "/repo"); !strings.Contains(got, ":argv=") {
		t.Fatalf("re-report = %q", got)
	}
	if got := r.Clear(); !strings.Contains(got, ":clear=1:") {
		t.Fatalf("clear = %q, want clear=1", got)
	}
	if got := r.Clear(); got != "" {
		t.Fatalf("second clear = %q, want empty", got)
	}
}

// Catches OSC7577_TOKEN leaking to child processes after FromEnv or StripEnv.
func TestFromEnvAndStripEnv(t *testing.T) {
	t.Setenv(TokenEnv, "dummy-token-replace-me")
	r, restore := FromEnv()
	if !r.Enabled() {
		t.Fatal("expected enabled reporter")
	}
	if _, present := os.LookupEnv(TokenEnv); present {
		t.Fatal("OSC7577_TOKEN remained in process environment after FromEnv")
	}
	restore()
	if got := os.Getenv(TokenEnv); got != "dummy-token-replace-me" {
		t.Fatalf("restore put back %q", got)
	}

	stripped := StripEnv([]string{"PATH=/usr/bin", TokenEnv + "=secret", "HOME=/home/u"})
	if !slices.Equal(stripped, []string{"PATH=/usr/bin", "HOME=/home/u"}) {
		t.Fatalf("StripEnv = %v", stripped)
	}
}

func TestResolveCommand(t *testing.T) {
	t.Parallel()
	abs := func(p string) (string, error) { return "/work/" + strings.TrimPrefix(p, "./"), nil }
	exe := func() (string, error) { return "/opt/bin/worklease", nil }

	for _, tc := range []struct {
		arg0, goos, want string
	}{
		{"worklease", "linux", "worklease"},
		{"worklease.exe", "windows", "worklease.exe"},
		{"/usr/local/bin/worklease", "linux", "/usr/local/bin/worklease"},
		{"./bin/worklease", "linux", "/work/bin/worklease"},
		{"-worklease", "linux", "/opt/bin/worklease"},
		{"", "linux", "/opt/bin/worklease"},
	} {
		if got := resolveCommandForOS(tc.arg0, tc.goos, abs, exe); got != tc.want {
			t.Fatalf("resolve(%q, %q) = %q, want %q", tc.arg0, tc.goos, got, tc.want)
		}
	}
	if got := resolveCommandForOS("", "linux", abs, nil); got != "worklease" {
		t.Fatalf("fallback = %q, want worklease", got)
	}
}
