package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/brettinternet/worklease/internal/config"
	"github.com/brettinternet/worklease/internal/handle"
	"github.com/brettinternet/worklease/internal/lease"
	"github.com/brettinternet/worklease/internal/output"
	"github.com/brettinternet/worklease/internal/privfs"
	"github.com/brettinternet/worklease/internal/procgroup"
	"github.com/brettinternet/worklease/internal/reason"
	"github.com/brettinternet/worklease/internal/runs"
	urfave "github.com/urfave/cli/v3"
)

// Worker environment set by a supervised run.
const (
	envRunID     = "WORKLEASE_RUN_ID"
	envRunResult = "WORKLEASE_RUN_RESULT"
)

const (
	// runStopGrace is how long a worker has to exit after SIGTERM.
	runStopGrace = 10 * time.Second
	// runCleanupTimeout bounds claim verification and release after the worker.
	runCleanupTimeout = 30 * time.Second
	// runStopPoll is how often the supervisor checks for a runs stop request.
	runStopPoll = time.Second
	// maxRunArgvBytes keeps the argv well inside the run record's size limit.
	maxRunArgvBytes = 64 * 1024
)

func runStore() runs.Store { return runs.Store{Dir: runs.Dir(os.Getenv)} }

// runAction supervises one worker: it acquires the claim, starts the worker,
// renews the claim while the worker lives, records the outcome, and releases.
func runAction(s *boundary) func(context.Context, *urfave.Command) error {
	return func(ctx context.Context, cmd *urfave.Command) error {
		argv := cmd.Args().Slice()
		if len(argv) == 0 {
			return s.handle(cmd, reason.Invalid("run requires a command after --"))
		}
		if size := len(strings.Join(argv, "")); size > maxRunArgvBytes {
			return s.handle(cmd, reason.Invalid(fmt.Sprintf("run command exceeds %d bytes", maxRunArgvBytes)))
		}
		resources := cmd.StringSlice("resource")
		if len(resources) > 32 {
			return s.handle(cmd, reason.Invalid("run accepts at most 32 resources"))
		}
		if len(resources) == 0 && cmd.String("expect-authority") != "" {
			return s.handle(cmd, reason.Invalid("--expect-authority requires --resource"))
		}
		for name, value := range map[string]string{"run name": cmd.String("name"), "run ref": cmd.String("ref")} {
			if err := validatePublicCLI(name, value, 256, false); err != nil {
				return s.handle(cmd, err)
			}
		}
		if wait := cmd.Duration("wait"); wait < 0 || wait > time.Hour {
			return s.handle(cmd, reason.Invalid("wait must be between 0 and 1h"))
		} else if wait > 0 && len(resources) == 0 {
			return s.handle(cmd, reason.Invalid("--wait requires --resource"))
		}
		if max := cmd.Duration("max-duration"); max < 0 {
			return s.handle(cmd, reason.Invalid("max-duration must not be negative"))
		}
		dir, err := os.Getwd()
		if err != nil {
			return s.handle(cmd, reason.New(reason.ReasonInvalidPath, "working directory is invalid"))
		}
		ready, assigned := runs.ReadyWriter(os.Getenv)
		if cmd.Bool("detach") && ready == nil {
			return s.handle(cmd, detachRun(s, cmd, dir))
		}
		id := assigned
		if id == "" {
			id = runs.NewID(time.Now(), randomHex(4))
		}
		sv := &runSupervisor{s: s, cmd: cmd, store: runStore(), ready: ready, foreground: ready == nil}
		return sv.run(ctx, id, dir, argv, resources)
	}
}

// detachRun re-executes this invocation as a detached supervisor and returns
// once it reports the worker running or the run failed.
func detachRun(s *boundary, cmd *urfave.Command, dir string) error {
	executable, err := os.Executable()
	if err != nil {
		return reason.New(reason.ReasonInternal, "worklease executable cannot be resolved")
	}
	s.mu.Lock()
	args := append([]string(nil), s.invocation[1:]...)
	s.mu.Unlock()
	id := runs.NewID(time.Now(), randomHex(4))
	record, _, err := runs.StartDetached(executable, args, dir, os.Environ(), id)
	if err != nil {
		return reason.New(reason.ReasonInternal, err.Error()).With("runId", id)
	}
	if record.State == runs.StateFailed {
		code := record.Reason
		if !reason.Registered(code) {
			code = reason.ReasonInternal
		}
		return reason.New(code, record.Error).With("runId", id)
	}
	return writeRunResult(s, cmd, "run", record)
}

type runSupervisor struct {
	s          *boundary
	cmd        *urfave.Command
	store      runs.Store
	ready      *os.File
	foreground bool

	mu     sync.Mutex
	record runs.Record

	// Claim lifecycle, used only when the run holds resources.
	selection   config.ProfileSelection
	authorityID string
	handlePath  string
	ttl         time.Duration
	renewed     time.Time
}

func (sv *runSupervisor) openAuthority(ctx context.Context, write bool) (*authorityContext, error) {
	backend, err := authorityForSelection(ctx, sv.cmd, write, sv.selection)
	if err != nil {
		return nil, err
	}
	if sv.authorityID != "" && backend.AuthorityID() != sv.authorityID {
		backend.Close()
		return nil, reason.New(reason.ReasonAuthorityMismatch, "authority identity changed")
	}
	return backend, nil
}

func (sv *runSupervisor) update(change func(*runs.Record)) error {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	change(&sv.record)
	sv.record.UpdatedAt = time.Now().UTC()
	return sv.store.Save(sv.record)
}

func (sv *runSupervisor) snapshot() runs.Record {
	sv.mu.Lock()
	defer sv.mu.Unlock()
	return sv.record
}

// report sends the launcher its one readiness line.
func (sv *runSupervisor) report() {
	if sv.ready == nil {
		return
	}
	data, _ := json.Marshal(sv.snapshot())
	_, _ = sv.ready.Write(data)
	_ = sv.ready.Close()
	sv.ready = nil
}

// fail records a run that ended before or instead of starting its worker.
func (sv *runSupervisor) fail(err error) error {
	_ = sv.update(func(r *runs.Record) {
		now := time.Now().UTC()
		r.State, r.Error, r.EndedAt = runs.StateFailed, output.RedactString(err.Error()), &now
		if classified := reason.As(err); classified != nil {
			r.Reason = classified.Reason
		}
	})
	sv.report()
	return sv.s.handle(sv.cmd, err)
}

func (sv *runSupervisor) run(ctx context.Context, id, dir string, argv, resources []string) error {
	// Any termination signal, including a terminal hangup, cancels the run so
	// every path after acquisition stops the worker and ends the claim.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		select {
		case <-signals:
			cancel()
		case <-ctx.Done():
		}
	}()
	name := sv.cmd.String("name")
	if name == "" {
		name = filepath.Base(argv[0])
	}
	interval := 15 * time.Second
	now := time.Now().UTC()
	sv.record = runs.Record{SchemaVersion: runs.SchemaVersion, ID: id, Name: name, Ref: sv.cmd.String("ref"), Argv: argv, Dir: dir, SupervisorPID: os.Getpid(), State: runs.StateStarting, StartedAt: now, UpdatedAt: now, IntervalSeconds: int(interval / time.Second)}
	if err := sv.store.Create(sv.record); err != nil {
		return sv.fail(reason.New(reason.ReasonStorageFailure, "run record cannot be created: "+err.Error()))
	}
	logPath, _ := sv.store.LogPath(id)
	resultPath, _ := sv.store.ResultPath(id)
	logFile, err := privfs.OpenNoFollow(logPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return sv.fail(reason.New(reason.ReasonStorageFailure, "run log cannot be created"))
	}
	defer logFile.Close()
	env := runs.WorkerEnv(os.Environ())
	env = withoutEnv(env, envRunID, envRunResult, "WORKLEASE_SESSION_ID", "WORKLEASE_HANDLE")
	env = append(env, envRunID+"="+id, envRunResult+"="+resultPath)
	if len(resources) > 0 {
		claimEnv, err := sv.acquire(ctx, id, dir, resources)
		if err != nil {
			sv.endClaim(ctx, "run "+id+" could not start")
			return sv.fail(err)
		}
		if ctx.Err() != nil || sv.store.StopRequested(id) {
			sv.endClaim(ctx, "run "+id+" stopped before its worker started")
			return sv.fail(reason.New(reason.ReasonCancelled, "run stopped before its worker started"))
		}
		env = append(withoutEnv(env, "WORKLEASE_HOME", "WORKLEASE_PROFILE"), claimEnv...)
	}
	if interval > sv.ttl/3 && sv.ttl > 0 {
		interval = sv.ttl / 3
		_ = sv.update(func(r *runs.Record) { r.IntervalSeconds = max(1, int(interval/time.Second)) })
	}
	log := &runLog{file: logFile, now: time.Now}
	var stream io.Writer = log
	if sv.foreground {
		stream = io.MultiWriter(log, sv.s.errWriter)
	}
	child := exec.Command(argv[0], argv[1:]...)
	child.Dir, child.Env, child.Stdout, child.Stderr = dir, env, stream, stream
	procgroup.Prepare(child)
	if err := child.Start(); err != nil {
		startErr := reason.New(reason.ReasonInvalidArgument, "worker cannot start: "+err.Error())
		sv.endClaim(ctx, "run "+id+" worker failed to start")
		return sv.fail(startErr)
	}
	group, err := procgroup.Attach(child)
	if err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		sv.endClaim(ctx, "run "+id+" worker failed to start")
		return sv.fail(reason.New(reason.ReasonStorageFailure, "worker process group cannot be created: "+err.Error()))
	}
	defer group.Close()
	exited := make(chan error, 1)
	go func() { exited <- child.Wait() }()
	if err := sv.update(func(r *runs.Record) { r.State, r.ChildPID = runs.StateRunning, child.Process.Pid }); err != nil {
		_ = stopChild(group, exited)
		sv.endClaim(ctx, "run "+id+" could not record its worker")
		return sv.fail(reason.New(reason.ReasonStorageFailure, "run record cannot be updated: "+err.Error()))
	}
	sv.report()

	outcome, waitErr := sv.supervise(ctx, group, exited, interval, log)
	return sv.finish(ctx, outcome, waitErr, resultPath, log)
}

// acquire claims the resources for this run's own session and returns the
// worker environment that selects that claim.
func (sv *runSupervisor) acquire(ctx context.Context, id, dir string, resources []string) ([]string, error) {
	keys, err := resolveDirectResources(resources, true)
	if err != nil {
		return nil, err
	}
	resolved := make([]string, 0, len(keys))
	for _, key := range keys {
		resolved = append(resolved, key.Resource)
	}
	selection, err := profileSelection(sv.cmd)
	if err != nil {
		return nil, err
	}
	backend, err := authorityForSelection(ctx, sv.cmd, true, selection)
	if err != nil {
		return nil, err
	}
	defer backend.Close()
	authorityID, home, cfg := backend.AuthorityID(), backend.Config.Home, backend.Config
	if expected := sv.cmd.String("expect-authority"); expected != "" && expected != authorityID {
		return nil, reason.New(reason.ReasonAuthorityMismatch, "selected authority differs from the expected authority")
	}
	sv.ttl, err = parseTTLFlag(sv.cmd, cfg.TTL)
	if err != nil {
		return nil, err
	}
	sv.selection = selection
	sv.authorityID = authorityID
	session := "run-" + id
	root, err := handle.ContextRoot(dir, nil)
	if err != nil {
		root = filepath.Clean(dir)
	}
	// Name the handle explicitly so an inherited WORKLEASE_HANDLE cannot
	// redirect the run's claim away from the path the worker receives.
	sv.handlePath = handle.ContextualPath(home, root, session, authorityID)
	opts := acquireOptions{
		Resources:           resolved,
		SessionID:           session,
		WorkKey:             "run " + id,
		HandlePath:          sv.handlePath,
		TTL:                 sv.ttl,
		CoordinationOnly:    true,
		LocalReplaceAllowed: keys[0].LocalReplaceAllowed,
	}
	if backend.Remote {
		if maxDuration := sv.cmd.Duration("max-duration"); maxDuration > 0 {
			if maxDuration > 24*time.Hour {
				return nil, reason.Invalid("max-duration exceeds remote authority maximum hold of 24h")
			}
			opts.MaxHold = max(maxDuration, time.Second)
			opts.MaxHoldSet = true
		}
	}
	started := time.Now()
	grant, err := acquireHandleClaim(ctx, backend, opts)
	if wait := sv.cmd.Duration("wait"); wait > 0 && reason.As(err) != nil && reason.As(err).Reason == reason.ReasonAlreadyClaimed {
		grant, err = sv.waitFor(ctx, backend, opts, wait-time.Since(started))
	}
	if err != nil {
		return nil, err
	}
	if grant.ClaimID == "" || grant.AuthorityID != authorityID {
		return nil, reason.New(reason.ReasonUnknownOutcome, "acquire receipt could not be decoded; inspect the run's handle before retrying").With("commitState", "unknown")
	}
	claim := runs.Claim{
		AuthorityID: grant.AuthorityID,
		ClaimID:     grant.ClaimID,
		SessionID:   grant.SessionID,
		Resources:   grant.Resources,
		ExpiresAt:   grant.ExpiresAt,
		State:       runs.ClaimHeld,
	}
	sv.renewed = time.Now()
	if err := sv.update(func(r *runs.Record) { r.Claim = &claim }); err != nil {
		return nil, err
	}
	return []string{"WORKLEASE_SESSION_ID=" + session, "WORKLEASE_HANDLE=" + sv.handlePath, "WORKLEASE_HOME=" + home, "WORKLEASE_PROFILE=" + backend.ProfileName}, nil
}

// waitFor retries a contended acquire for up to wait. The run shows as
// waiting, a detached launcher returns, and runs stop cancels the wait.
func (sv *runSupervisor) waitFor(ctx context.Context, backend *authorityContext, opts acquireOptions, wait time.Duration) (lease.Grant, error) {
	if err := sv.update(func(r *runs.Record) { r.State = runs.StateWaiting }); err != nil {
		return lease.Grant{}, reason.New(reason.ReasonStorageFailure, "run record cannot be updated: "+err.Error())
	}
	sv.report()
	ctx, cancel := context.WithCancel(ctx)
	var watcher sync.WaitGroup
	watcher.Add(1)
	go func() {
		defer watcher.Done()
		poll := time.NewTicker(runStopPoll)
		defer poll.Stop()
		touch := time.NewTicker(time.Duration(sv.snapshot().IntervalSeconds) * time.Second)
		defer touch.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
				if sv.store.StopRequested(sv.snapshot().ID) {
					cancel()
					return
				}
			case <-touch.C:
				_ = sv.update(func(*runs.Record) {}) // keeps the run from reading as abandoned
			}
		}
	}()
	defer watcher.Wait()
	defer cancel()
	opts.Wait = max(wait, time.Millisecond)
	grant, err := acquireHandleClaim(ctx, backend, opts)
	if err != nil && ctx.Err() != nil && reason.DefinitiveNoCommit(err) {
		err = reason.New(reason.ReasonCancelled, "run stopped while waiting for its resources")
	}
	return grant, err
}

// supervise waits for the worker while renewing the claim. It returns the
// supervisor-imposed outcome (stopped, timeout, or lost), or "" when the
// worker exited on its own.
func (sv *runSupervisor) supervise(ctx context.Context, group *procgroup.Group, exited <-chan error, interval time.Duration, log *runLog) (string, error) {
	var deadline <-chan time.Time
	if max := sv.cmd.Duration("max-duration"); max > 0 {
		timer := time.NewTimer(max)
		defer timer.Stop()
		deadline = timer.C
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	poll := time.NewTicker(runStopPoll)
	defer poll.Stop()
	id := sv.snapshot().ID
	for {
		select {
		case err := <-exited:
			killGroup(group) // background members must not outlive the claim
			return "", err
		case <-ctx.Done():
			return runs.OutcomeStopped, stopChild(group, exited)
		case <-poll.C:
			if sv.store.StopRequested(id) {
				return runs.OutcomeStopped, stopChild(group, exited)
			}
		case <-deadline:
			return runs.OutcomeTimeout, stopChild(group, exited)
		case <-ticker.C:
			if lost := sv.renew(ctx); lost != "" {
				err := stopChild(group, exited)
				_ = sv.update(func(r *runs.Record) { r.Claim.State, r.Claim.Detail = runs.ClaimLost, lost })
				return runs.StateLost, err
			}
			_ = sv.update(func(r *runs.Record) { r.LastOutputAt, r.LogTruncated = log.last(), log.truncated() })
		}
	}
}

// renew heartbeats the claim when a third of its TTL has passed. It returns a
// reason when ownership is lost; transient failures are retried until expiry.
func (sv *runSupervisor) renew(ctx context.Context) string {
	record := sv.snapshot()
	if record.Claim == nil || record.Claim.State != runs.ClaimHeld || time.Since(sv.renewed) < sv.ttl/3 {
		return ""
	}
	if sv.releasedByWorker() {
		return ""
	}
	backend, err := sv.openAuthority(ctx, true)
	var receipt lease.Receipt
	if err == nil {
		defer backend.Close()
		receipt, err = heartbeatClaim(ctx, backend, sv.handlePath, sv.ttl)
	}
	if err != nil {
		classified := reason.As(err)
		if reason.OwnershipRenewalFailure(err) && (classified == nil || classified.Reason != reason.ReasonStaleRevision) {
			return classified.Reason + ": " + classified.Message
		}
		if !time.Now().Before(record.Claim.ExpiresAt) {
			return "claim expired while renewal failed: " + err.Error()
		}
		return ""
	}
	sv.renewed = time.Now()
	if expiresAt := receiptExpiresAt(receipt); !expiresAt.IsZero() {
		_ = sv.update(func(r *runs.Record) { r.Claim.ExpiresAt = expiresAt })
	}
	return ""
}

func receiptExpiresAt(r lease.Receipt) time.Time {
	switch v := r.Result["expiresAt"].(type) {
	case time.Time:
		return v
	case string:
		t, _ := time.Parse(time.RFC3339Nano, v)
		return t
	default:
		return time.Time{}
	}
}

// stopChild terminates the worker's process group and waits for it.
func stopChild(group *procgroup.Group, exited <-chan error) error {
	_ = group.Terminate()
	select {
	case err := <-exited:
		killGroup(group)
		return err
	case <-time.After(runStopGrace):
		_ = group.Kill()
		return <-exited
	}
}

// killGroup ends any process left in the worker's group after the worker
// itself exited: terminate, then kill once runStopGrace passes.
func killGroup(group *procgroup.Group) {
	if group.Terminate() != nil {
		return // the group is already empty
	}
	for deadline := time.Now().Add(runStopGrace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if group.Empty() {
			return
		}
	}
	_ = group.Kill()
}

// finish records the worker's exit and releases the claim unless it must be
// kept for recovery or was lost.
func (sv *runSupervisor) finish(ctx context.Context, imposed string, waitErr error, resultPath string, log *runLog) error {
	code, signalName := exitStatus(waitErr)
	result, resultErr := runs.ReadResult(resultPath)
	outcome := imposed
	switch {
	case imposed == runs.StateLost:
		outcome = runs.OutcomeFailed
	case imposed != "":
	case result != nil:
		outcome = result.Outcome
	case code == 0:
		outcome = runs.OutcomeDone
	default:
		outcome = runs.OutcomeFailed
	}
	state := runs.StateExited
	if imposed == runs.StateLost {
		state = runs.StateLost
	}
	release := fmt.Sprintf("run %s %s (exit %d)", sv.snapshot().ID, outcome, code)
	if signalName != "" {
		release = fmt.Sprintf("run %s %s (%s)", sv.snapshot().ID, outcome, signalName)
	}
	if state != runs.StateLost {
		sv.endClaim(ctx, release)
	}
	saveErr := sv.update(func(r *runs.Record) {
		now := time.Now().UTC()
		r.State, r.EndedAt, r.ExitCode, r.Signal, r.Outcome, r.Result = state, &now, &code, signalName, outcome, result
		r.LastOutputAt, r.LogTruncated = log.last(), log.truncated()
		if resultErr != nil {
			r.Error = resultErr.Error()
		}
	})
	record := sv.snapshot()
	if saveErr != nil {
		return sv.s.handle(sv.cmd, reason.New(reason.ReasonStorageFailure, "run "+record.ID+" ended but its record cannot be saved: "+saveErr.Error()))
	}
	if err := writeRunResult(sv.s, sv.cmd, "run", record); err != nil {
		return err
	}
	switch {
	case state == runs.StateLost:
		return &handledError{cause: reason.New(reason.ReasonOwnershipLost, "run "+record.ID+" lost its claim; the worker was stopped")}
	case code != 0:
		return &handledError{cause: urfave.Exit("", code)}
	}
	return nil
}

// releasedByWorker reports, and records, a claim the worker ended itself.
// Only the supervisor and its worker hold the run's handle, and a committed
// release removes it, so an absent handle means the worker released.
func (sv *runSupervisor) releasedByWorker() bool {
	if _, err := os.Lstat(sv.handlePath); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	_ = sv.update(func(r *runs.Record) { r.Claim.State, r.Claim.Detail = runs.ClaimReleased, "released by the worker" })
	return true
}

// endClaim releases the run's claim, or keeps it when the claim has
// unresolved guarded operations.
func (sv *runSupervisor) endClaim(ctx context.Context, releaseReason string) {
	record := sv.snapshot()
	if record.Claim == nil || record.Claim.State != runs.ClaimHeld || sv.releasedByWorker() {
		return
	}
	// A cancelled supervisor context must not strand the claim, and a hung
	// authority must not hang the supervisor.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runCleanupTimeout)
	defer cancel()
	backend, err := sv.openAuthority(ctx, true)
	if err != nil {
		_ = sv.update(func(r *runs.Record) { r.Claim.State, r.Claim.Detail = runs.ClaimKept, "verify failed: "+err.Error() })
		return
	}
	defer backend.Close()
	keep := ""
	if v, err := verifyClaim(ctx, backend, sv.handlePath, nil); err != nil {
		keep = "verify failed: " + err.Error()
	} else if len(v.UnknownOperations) > 0 {
		keep = fmt.Sprintf("%d unresolved guarded operation(s); inspect with worklease op inspect", len(v.UnknownOperations))
	}
	if keep != "" {
		_ = sv.update(func(r *runs.Record) { r.Claim.State, r.Claim.Detail = runs.ClaimKept, keep })
		return
	}
	if _, err := releaseClaim(ctx, backend, sv.handlePath, releaseReason); err != nil {
		_ = sv.update(func(r *runs.Record) {
			r.Claim.State, r.Claim.Detail = runs.ClaimKept, "release failed; the claim expires at its TTL: "+err.Error()
		})
		return
	}
	_ = sv.update(func(r *runs.Record) { r.Claim.State, r.Claim.Detail = runs.ClaimReleased, releaseReason })
}

func exitStatus(err error) (int, string) {
	if err == nil {
		return 0, ""
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal()), status.Signal().String()
		}
		return exit.ExitCode(), ""
	}
	return 1, ""
}

// runLog appends worker output to the run log up to runs.MaxLogBytes and
// remembers when the worker last wrote.
type runLog struct {
	mu      sync.Mutex
	file    *os.File
	now     func() time.Time
	written int64
	lastAt  time.Time
	cut     bool
}

func (l *runLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastAt = l.now().UTC()
	room := runs.MaxLogBytes - l.written
	if room <= 0 {
		l.cut = true
		return len(p), nil
	}
	chunk := p
	if int64(len(chunk)) > room {
		chunk, l.cut = chunk[:room], true
	}
	n, err := l.file.Write(chunk)
	l.written += int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil
}

func (l *runLog) last() *time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.lastAt.IsZero() {
		return nil
	}
	value := l.lastAt
	return &value
}

func (l *runLog) truncated() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cut
}

// refuseAcquireInsideRun stops a supervised worker from acquiring through the
// handle its run still holds; the run already owns the claim for it.
func refuseAcquireInsideRun(cmd *urfave.Command) error {
	runID, inherited := os.Getenv(envRunID), strings.TrimSpace(os.Getenv("WORKLEASE_HANDLE"))
	if runID == "" || inherited == "" || strings.TrimSpace(cmd.String("handle")) != "" {
		return nil
	}
	if _, err := os.Lstat(inherited); err != nil {
		return nil // the worker released the run's claim; a new acquire is its own
	}
	return reason.New(reason.ReasonHandleInUse, "this process runs under worklease run "+runID+", which already holds the claim and releases it when the process exits; use verify and checkpoint, not acquire").With("runId", runID)
}

func withoutEnv(env []string, names ...string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		drop := false
		for _, candidate := range names {
			drop = drop || name == candidate
		}
		if !drop {
			out = append(out, entry)
		}
	}
	return out
}
