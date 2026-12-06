//go:build unix

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/brettinternet/worklease/internal/osc7577"
	"github.com/brettinternet/worklease/internal/testkit"
	"github.com/creack/pty"
)

type parsedOSC7577 struct {
	PID   int
	Time  int64
	Argv  []string
	CWD   string
	Clear bool
}

func parseOSC7577Sequences(t *testing.T, raw, token string) []parsedOSC7577 {
	t.Helper()
	const open = "\x1b]7577;"
	const close = "\x1b\\"
	var records []parsedOSC7577
	rest := raw
	for {
		start := strings.Index(rest, open)
		if start < 0 {
			break
		}
		rest = rest[start+len(open):]
		end := strings.Index(rest, close)
		if end < 0 {
			t.Fatalf("unterminated OSC 7577 sequence in %q", raw)
		}
		body := rest[:end]
		rest = rest[end+len(close):]
		prefix, macHex, ok := strings.Cut(body, ":mac=")
		if !ok {
			t.Fatalf("missing :mac= in %q", body)
		}
		sum := sha256.Sum256([]byte(prefix + ":" + token))
		if got, want := macHex, hex.EncodeToString(sum[:]); got != want {
			t.Fatalf("MAC mismatch for %q: got %s want %s", prefix, got, want)
		}
		var rec parsedOSC7577
		for _, pair := range strings.Split(prefix, ":") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				t.Fatalf("malformed pair %q in %q", pair, prefix)
			}
			switch k {
			case "pid":
				pid, err := strconv.Atoi(v)
				if err != nil || pid <= 0 {
					t.Fatalf("invalid pid %q", v)
				}
				rec.PID = pid
			case "time":
				ts, err := strconv.ParseInt(v, 10, 64)
				if err != nil || ts <= 0 {
					t.Fatalf("invalid time %q", v)
				}
				rec.Time = ts
			case "argv":
				for _, elem := range strings.Split(v, ",") {
					b, err := base64.StdEncoding.DecodeString(elem)
					if err != nil {
						t.Fatalf("invalid base64 argv %q: %v", elem, err)
					}
					rec.Argv = append(rec.Argv, string(b))
				}
			case "cwd":
				b, err := base64.StdEncoding.DecodeString(v)
				if err != nil {
					t.Fatalf("invalid base64 cwd %q: %v", v, err)
				}
				rec.CWD = string(b)
			case "clear":
				if v != "1" {
					t.Fatalf("invalid clear=%q", v)
				}
				rec.Clear = true
			}
		}
		records = append(records, rec)
	}
	return records
}

// TestOSC7577ProcessHelper re-executes worklease CLI commands inside a real
// subprocess with SignalContext so signal tests (SIGINT, SIGTERM, SIGHUP,
// SIGCONT) run without `go build` or affecting the parent test process.
func TestOSC7577ProcessHelper(t *testing.T) {
	if os.Getenv("WORKLEASE_OSC7577_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("WORKLEASE_OSC7577_ARGS")), &args); err != nil {
		t.Fatalf("decode helper args: %v", err)
	}
	if home := os.Getenv("WORKLEASE_OSC7577_HOME"); home != "" {
		_ = os.Setenv("WORKLEASE_HOME", home)
	}
	ctx, stop := SignalContext(context.Background())
	defer stop()
	if err := Run(ctx, args, "dev", "unknown", "unknown", os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("helper Run(%v): %v", args, err)
		}
	}
}

func startOSC7577PTYHelper(t *testing.T, args []string, home, token string) (*os.File, *exec.Cmd, chan string, chan error) {
	t.Helper()
	encodedArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestOSC7577ProcessHelper$", "--")
	env := osc7577.StripEnv(os.Environ())
	env = append(env,
		"WORKLEASE_OSC7577_HELPER=1",
		"WORKLEASE_OSC7577_ARGS="+string(encodedArgs),
		"WORKLEASE_OSC7577_HOME="+home,
	)
	if token != "" {
		env = append(env, osc7577.TokenEnv+"="+token)
	}
	cmd.Env = env
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 35, Cols: 120})
	if err != nil {
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission) {
			t.Skipf("pty unavailable: %v", err)
		}
		t.Fatalf("start PTY helper: %v", err)
	}
	t.Cleanup(func() {
		_ = ptmx.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})
	chunks := make(chan string, 128)
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, readErr := ptmx.Read(buf)
			if n > 0 {
				chunk := string(buf[:n])
				// Answer lipgloss/termenv OSC 11 + DSR 6n background probes
				// immediately so subprocess startup does not block on termenv's
				// 5s OSCTimeout.
				if strings.Contains(chunk, "\x1b]11;?") {
					_, _ = ptmx.Write([]byte("\x1b]11;rgb:0000/0000/0000\x1b\\\x1b[1;1R"))
				}
				chunks <- chunk
			}
			if readErr != nil {
				close(chunks)
				return
			}
		}
	}()
	go func() { done <- cmd.Wait() }()
	return ptmx, cmd, chunks, done
}

func waitForPTYOutput(t *testing.T, buf *strings.Builder, chunks <-chan string, done <-chan error, want string) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for !strings.Contains(buf.String(), want) {
		select {
		case chunk, ok := <-chunks:
			if !ok {
				t.Fatalf("PTY closed before %q; output=%q", want, buf.String())
			}
			buf.WriteString(chunk)
		case err := <-done:
			// Drain remaining buffered chunks.
			for chunk := range chunks {
				buf.WriteString(chunk)
			}
			if strings.Contains(buf.String(), want) {
				return
			}
			t.Fatalf("helper exited (%v) before %q; output=%q", err, want, buf.String())
		case <-deadline:
			t.Fatalf("timed out waiting for %q; output=%q", want, buf.String())
		}
	}
}

func waitForHelperExit(t *testing.T, buf *strings.Builder, chunks <-chan string, done <-chan error) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	for {
		select {
		case chunk, ok := <-chunks:
			if ok {
				buf.WriteString(chunk)
			}
		case <-done:
			// Drain any trailing bytes written right before exit.
			drainDeadline := time.After(500 * time.Millisecond)
			for {
				select {
				case chunk, ok := <-chunks:
					if !ok {
						return
					}
					buf.WriteString(chunk)
				case <-drainDeadline:
					return
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for helper exit; output=%q", buf.String())
		}
	}
}

// Catches regressions in Claims TUI OSC 7577 reporting: startup report with
// target flags/cwd, SIGCONT re-report, clear=1 on q and ctrl+c, and preserving
// the record (no clear=1) on SIGTERM and SIGHUP.
func TestClaimsTUIOSC7577Lifecycle(t *testing.T) {
	const token = "tui-test-token-0123456789abcdef"

	for _, tc := range []struct {
		name      string
		action    func(t *testing.T, ptmx *os.File, cmd *exec.Cmd)
		wantClear bool
	}{
		{
			name: "user_q_clears",
			action: func(t *testing.T, ptmx *os.File, _ *exec.Cmd) {
				if _, err := ptmx.Write([]byte("q")); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: true,
		},
		{
			name: "user_ctrl_c_clears",
			action: func(t *testing.T, ptmx *os.File, _ *exec.Cmd) {
				if _, err := ptmx.Write([]byte{3}); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: true,
		},
		{
			name: "sigint_clears",
			action: func(t *testing.T, _ *os.File, cmd *exec.Cmd) {
				if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: true,
		},
		{
			name: "sigterm_preserves",
			action: func(t *testing.T, _ *os.File, cmd *exec.Cmd) {
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: false,
		},
		{
			name: "sighup_preserves",
			action: func(t *testing.T, _ *os.File, cmd *exec.Cmd) {
				if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := testkit.Home(t)
			ptmx, cmd, chunks, done := startOSC7577PTYHelper(t, []string{"worklease", "--local"}, home, token)
			var out strings.Builder
			waitForPTYOutput(t, &out, chunks, done, "worklease acquire --path README.md")

			// Verify SIGCONT re-reports while running.
			beforeReports := len(parseOSC7577Sequences(t, out.String(), token))
			if beforeReports == 0 {
				t.Fatalf("expected startup OSC 7577 report; output=%q", out.String())
			}
			if tc.name == "user_q_clears" {
				if err := cmd.Process.Signal(syscall.SIGCONT); err != nil {
					t.Fatal(err)
				}
				deadline := time.After(5 * time.Second)
				for len(parseOSC7577Sequences(t, out.String(), token)) <= beforeReports {
					select {
					case chunk := <-chunks:
						out.WriteString(chunk)
					case <-deadline:
						t.Fatalf("SIGCONT did not emit a fresh OSC 7577 report")
					}
				}
			}

			tc.action(t, ptmx, cmd)
			waitForHelperExit(t, &out, chunks, done)

			records := parseOSC7577Sequences(t, out.String(), token)
			if len(records) == 0 {
				t.Fatalf("no OSC 7577 records emitted")
			}
			first := records[0]
			wantArgv := []string{"worklease", "--home", home, "--local"}
			if !slices.Equal(first.Argv, wantArgv) || !filepath.IsAbs(first.CWD) || first.PID != cmd.Process.Pid {
				t.Fatalf("first report = %+v, want argv=%q pid=%d abs cwd", first, wantArgv, cmd.Process.Pid)
			}
			last := records[len(records)-1]
			if last.Clear != tc.wantClear {
				t.Fatalf("%s: last record clear=%t, want %t (records=%+v)", tc.name, last.Clear, tc.wantClear, records)
			}
		})
	}
}

// Catches OSC 7577 lifecycle errors in terminal worklease watch: reporting on
// wait, clearing on SIGINT or completion, preserving on SIGTERM/SIGHUP, and
// emitting nothing in --json or piped non-terminal mode.
func TestWatchOSC7577Lifecycle(t *testing.T) {
	const token = "watch-test-token-0123456789abcd"

	for _, tc := range []struct {
		name      string
		sig       syscall.Signal
		wantClear bool
	}{
		{"sigint_clears", syscall.SIGINT, true},
		{"sigterm_preserves", syscall.SIGTERM, false},
		{"sighup_preserves", syscall.SIGHUP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := testkit.Home(t)
			var buf, errBuf bytes.Buffer
			if err := Run(context.Background(), []string{"worklease", "acquire", "--local", "--home", home, "--resource", "coordination:watch-osc"}, "dev", "unknown", "unknown", &buf, &errBuf); err != nil {
				t.Fatalf("acquire: %v %s", err, errBuf.String())
			}
			_, cmd, chunks, done := startOSC7577PTYHelper(t, []string{"worklease", "--local", "watch", "--resource", "coordination:watch-osc", "--until", "free", "--timeout", "30s"}, home, token)
			var out strings.Builder
			waitForPTYOutput(t, &out, chunks, done, "\x1b]7577;")
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			waitForHelperExit(t, &out, chunks, done)

			records := parseOSC7577Sequences(t, out.String(), token)
			if len(records) == 0 {
				t.Fatalf("no OSC 7577 records emitted")
			}
			wantArgv := []string{"worklease", "--home", home, "--local", "watch", "--resource", "coordination:watch-osc", "--until", "free", "--timeout", "30s"}
			if !slices.Equal(records[0].Argv, wantArgv) {
				t.Fatalf("watch argv = %q, want %q", records[0].Argv, wantArgv)
			}
			if last := records[len(records)-1]; last.Clear != tc.wantClear {
				t.Fatalf("%s: last clear=%t, want %t (records=%+v)", tc.name, last.Clear, tc.wantClear, records)
			}
		})
	}

	t.Run("json_emits_nothing", func(t *testing.T) {
		home, _ := testkit.Home(t)
		_, _, chunks, done := startOSC7577PTYHelper(t, []string{"worklease", "--local", "watch", "--json", "--resource", "coordination:free-now", "--until", "free", "--timeout", "5s"}, home, token)
		var out strings.Builder
		waitForHelperExit(t, &out, chunks, done)
		if strings.Contains(out.String(), "\x1b]7577;") {
			t.Fatalf("--json watch emitted OSC 7577: %q", out.String())
		}
	})

	t.Run("non_terminal_emits_nothing", func(t *testing.T) {
		_, env := testkit.Home(t)
		for k, v := range env {
			t.Setenv(k, v)
		}
		t.Setenv(osc7577.TokenEnv, token)
		var out, errBuf bytes.Buffer
		if err := Run(context.Background(), []string{"worklease", "--local", "watch", "--resource", "coordination:free-now", "--until", "free", "--timeout", "5s"}, "dev", "unknown", "unknown", &out, &errBuf); err != nil {
			t.Fatalf("non-terminal watch: %v %s", err, errBuf.String())
		}
		if strings.Contains(out.String(), "\x1b]7577;") {
			t.Fatalf("non-terminal watch emitted OSC 7577: %q", out.String())
		}
	})
}

// Catches OSC 7577 lifecycle errors in terminal worklease serve: reporting
// once listening, clearing on SIGINT, preserving on SIGTERM/SIGHUP, and
// emitting nothing when stdout is not a terminal.
func TestServeOSC7577Lifecycle(t *testing.T) {
	const token = "serve-test-token-0123456789abcd"

	initServer := func(t *testing.T) (string, string) {
		t.Helper()
		home, env := testkit.Home(t)
		cfgPath := filepath.Join(env["XDG_CONFIG_HOME"], "worklease", "server.yaml")
		invitePath := filepath.Join(env["XDG_CONFIG_HOME"], "worklease", "bootstrap.invite")
		t.Setenv("XDG_CONFIG_HOME", env["XDG_CONFIG_HOME"])
		t.Setenv("XDG_STATE_HOME", env["XDG_STATE_HOME"])
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listenAddr := ln.Addr().String()
		_ = ln.Close()
		var out, errBuf bytes.Buffer
		args := []string{
			"worklease", "server", "init",
			"--server-config", cfgPath,
			"--bootstrap-invite-file", invitePath,
			"--listen", listenAddr,
			"--transport", "http",
			"--acknowledge-cleartext-credentials",
		}
		if err := Run(context.Background(), args, "dev", "unknown", "unknown", &out, &errBuf); err != nil {
			t.Fatalf("server init: %v stdout=%s stderr=%s", err, out.String(), errBuf.String())
		}
		return home, cfgPath
	}

	for _, tc := range []struct {
		name      string
		sig       syscall.Signal
		wantClear bool
	}{
		{"sigint_clears", syscall.SIGINT, true},
		{"sigterm_preserves", syscall.SIGTERM, false},
		{"sighup_preserves", syscall.SIGHUP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cfgPath := initServer(t)
			_, cmd, chunks, done := startOSC7577PTYHelper(t, []string{"worklease", "serve", "--server-config", cfgPath, "--allow-insecure-http"}, home, token)
			var out strings.Builder
			waitForPTYOutput(t, &out, chunks, done, "\x1b]7577;")
			if err := cmd.Process.Signal(tc.sig); err != nil {
				t.Fatal(err)
			}
			waitForHelperExit(t, &out, chunks, done)

			records := parseOSC7577Sequences(t, out.String(), token)
			if len(records) == 0 {
				t.Fatalf("no OSC 7577 records emitted; output=%q", out.String())
			}
			wantArgv := []string{"worklease", "serve", "--server-config", cfgPath, "--allow-insecure-http"}
			if !slices.Equal(records[0].Argv, wantArgv) || !filepath.IsAbs(records[0].CWD) {
				t.Fatalf("serve report = %+v, want argv=%q", records[0], wantArgv)
			}
			if last := records[len(records)-1]; last.Clear != tc.wantClear {
				t.Fatalf("%s: last clear=%t, want %t (records=%+v)", tc.name, last.Clear, tc.wantClear, records)
			}
		})
	}

	t.Run("non_terminal_emits_nothing", func(t *testing.T) {
		_, cfgPath := initServer(t)
		t.Setenv(osc7577.TokenEnv, token)
		ctx, cancel := context.WithCancel(context.Background())
		var stdout, stderr bytes.Buffer
		stderrReader, stderrWriter := io.Pipe()
		go func() {
			defer stderrReader.Close()
			buf := make([]byte, 4096)
			for {
				n, err := stderrReader.Read(buf)
				if n > 0 {
					stderr.Write(buf[:n])
					if strings.Contains(stderr.String(), "listening") {
						cancel()
					}
				}
				if err != nil {
					return
				}
			}
		}()
		err := Run(ctx, []string{"worklease", "serve", "--server-config", cfgPath, "--allow-insecure-http"}, "dev", "unknown", "unknown", &stdout, stderrWriter)
		_ = stderrWriter.Close()
		if err != nil {
			t.Fatalf("non-terminal serve: %v stderr=%s", err, stderr.String())
		}
		if strings.Contains(stdout.String(), "\x1b]7577;") {
			t.Fatalf("non-terminal serve emitted OSC 7577: %q", stdout.String())
		}
	})
}
