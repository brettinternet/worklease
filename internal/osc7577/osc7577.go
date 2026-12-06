// Package osc7577 implements the Program Resume Protocol (OSC 7577).
//
// Programs report a command and optional working directory authenticated with
// the terminal-supplied OSC7577_TOKEN so terminals that support the protocol
// can relaunch the program after a restart, crash, or reboot.
package osc7577

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// TokenEnv is the environment variable terminals set to advertise OSC 7577
// support and supply the per-terminal authentication token.
const TokenEnv = "OSC7577_TOKEN"

// Minimum protocol limits that reporting programs should stay within.
const (
	MaxLength = 2048
	MaxArgv   = 64
)

var (
	// ErrInvalidReport indicates an invalid token, pid, timestamp, argv, or cwd.
	ErrInvalidReport = errors.New("osc7577: invalid report")
	// ErrTooLong indicates the formatted sequence exceeds MaxLength bytes.
	ErrTooLong = errors.New("osc7577: report exceeds 2048-byte limit")
)

// Reporter builds authenticated OSC 7577 report and clear sequences for one
// running process and tracks whether a report is currently active.
type Reporter struct {
	mu       sync.Mutex
	token    string
	pid      int
	now      func() time.Time
	goos     string
	reported bool
}

// New returns a Reporter for token, or nil when token is empty.
func New(token string) *Reporter {
	if token == "" {
		return nil
	}
	return &Reporter{
		token: token,
		pid:   os.Getpid(),
		now:   time.Now,
		goos:  runtime.GOOS,
	}
}

// FromEnv captures OSC7577_TOKEN from the process environment and removes it so
// child processes started by the reporting program do not inherit it. The
// returned restore function puts the original environment value back.
func FromEnv() (*Reporter, func()) {
	token, present := os.LookupEnv(TokenEnv)
	if !present || token == "" {
		return nil, func() {}
	}
	_ = os.Unsetenv(TokenEnv)
	return New(token), func() {
		_ = os.Setenv(TokenEnv, token)
	}
}

// StripEnv returns a copy of env without OSC7577_TOKEN.
func StripEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if name == TokenEnv || (runtime.GOOS == "windows" && strings.EqualFold(name, TokenEnv)) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// Enabled reports whether r has a token and can emit sequences.
func (r *Reporter) Enabled() bool {
	return r != nil && r.token != ""
}

// Report returns an OSC 7577 report sequence for argv and optional cwd. If a
// previous report was active and the new command cannot be reported (for
// example, it contains control characters or exceeds protocol limits), Report
// returns a clear sequence so the terminal does not resume the stale command.
func (r *Reporter) Report(argv []string, cwd string) string {
	if !r.Enabled() {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	at := r.now()
	seq, err := formatReportForOS(r.token, r.pid, at, argv, cwd, r.goos)
	if err == nil {
		r.reported = true
		return seq
	}
	if r.reported {
		r.reported = false
		clearSeq, _ := FormatClear(r.token, r.pid, at)
		return clearSeq
	}
	return ""
}

// Clear returns an OSC 7577 clear sequence when a report is currently active,
// or "" when no report was sent or reporting is disabled.
func (r *Reporter) Clear() string {
	if !r.Enabled() {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.reported {
		return ""
	}
	r.reported = false
	seq, _ := FormatClear(r.token, r.pid, r.now())
	return seq
}

// FormatReport builds one authenticated OSC 7577 report sequence.
func FormatReport(token string, pid int, at time.Time, argv []string, cwd string) (string, error) {
	return formatReportForOS(token, pid, at, argv, cwd, runtime.GOOS)
}

func formatReportForOS(token string, pid int, at time.Time, argv []string, cwd, goos string) (string, error) {
	ts := at.Unix()
	if token == "" || pid <= 0 || ts <= 0 {
		return "", ErrInvalidReport
	}
	if len(argv) == 0 || len(argv) > MaxArgv {
		return "", ErrInvalidReport
	}
	if !validText(argv[0]) || (!isBareCommand(argv[0]) && !isAbsPathForOS(argv[0], goos)) {
		return "", ErrInvalidReport
	}
	encoded := make([]string, len(argv))
	for i, arg := range argv {
		if !validText(arg) {
			return "", ErrInvalidReport
		}
		encoded[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	var body strings.Builder
	body.WriteString("pid=")
	body.WriteString(strconv.Itoa(pid))
	body.WriteString(":time=")
	body.WriteString(strconv.FormatInt(ts, 10))
	body.WriteString(":argv=")
	body.WriteString(strings.Join(encoded, ","))
	if cwd != "" {
		if !validText(cwd) || !isAbsPathForOS(cwd, goos) {
			return "", ErrInvalidReport
		}
		body.WriteString(":cwd=")
		body.WriteString(base64.StdEncoding.EncodeToString([]byte(cwd)))
	}
	prefix := body.String()
	seq := "\x1b]7577;" + prefix + ":mac=" + computeMAC(prefix, token) + "\x1b\\"
	if len(seq) > MaxLength {
		return "", ErrTooLong
	}
	return seq, nil
}

// FormatClear builds one authenticated OSC 7577 clear sequence.
func FormatClear(token string, pid int, at time.Time) (string, error) {
	ts := at.Unix()
	if token == "" || pid <= 0 || ts <= 0 {
		return "", ErrInvalidReport
	}
	prefix := "pid=" + strconv.Itoa(pid) + ":time=" + strconv.FormatInt(ts, 10) + ":clear=1"
	return "\x1b]7577;" + prefix + ":mac=" + computeMAC(prefix, token) + "\x1b\\", nil
}

// ResolveCommand chooses a valid OSC 7577 argv[0] from the process's argv[0]:
// a bare command name stays bare so PATH lookup survives upgrades, an absolute
// path is preserved, and a relative or invalid path is resolved to an absolute
// path (falling back to executable, then "worklease").
func ResolveCommand(arg0 string, executable func() (string, error)) string {
	return resolveCommandForOS(arg0, runtime.GOOS, filepath.Abs, executable)
}

func resolveCommandForOS(arg0, goos string, abs func(string) (string, error), executable func() (string, error)) string {
	if arg0 != "" && validText(arg0) {
		if isBareCommand(arg0) || isAbsPathForOS(arg0, goos) {
			return arg0
		}
		if strings.ContainsAny(arg0, `/\:`) && abs != nil {
			if resolved, err := abs(arg0); err == nil && validText(resolved) && isAbsPathForOS(resolved, goos) {
				return resolved
			}
		}
	}
	if executable != nil {
		if exe, err := executable(); err == nil && validText(exe) && isAbsPathForOS(exe, goos) {
			return exe
		}
	}
	return "worklease"
}

func computeMAC(body, token string) string {
	h := sha256.New()
	_, _ = h.Write([]byte(body))
	_, _ = h.Write([]byte{':'})
	_, _ = h.Write([]byte(token))
	return hex.EncodeToString(h.Sum(nil))
}

func validText(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r <= 0x1F || r == 0x7F || (r >= 0x80 && r <= 0x9F) {
			return false
		}
	}
	return true
}

func isBareCommand(s string) bool {
	return s != "" && !strings.HasPrefix(s, "-") && !strings.ContainsAny(s, `/\:`)
}

func isAbsPathForOS(path, goos string) bool {
	if goos == "windows" {
		if len(path) >= 3 && ((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
			return true
		}
		if strings.HasPrefix(path, `\\`) {
			rest := path[2:]
			server, after, ok := strings.Cut(rest, `\`)
			if !ok || server == "" || strings.Contains(server, "/") {
				return false
			}
			share, _, _ := strings.Cut(after, `\`)
			return share != "" && !strings.Contains(share, "/")
		}
		return false
	}
	return strings.HasPrefix(path, "/")
}
