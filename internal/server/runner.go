package server

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/collector"
	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/datadirs"
	"github.com/EnterpriseDB/whpg-deploy/internal/extensions"
	"github.com/EnterpriseDB/whpg-deploy/internal/initdb"
	"github.com/EnterpriseDB/whpg-deploy/internal/install"
	"github.com/EnterpriseDB/whpg-deploy/internal/loki"
	"github.com/EnterpriseDB/whpg-deploy/internal/osprep"
	"github.com/EnterpriseDB/whpg-deploy/internal/perftest"
	"github.com/EnterpriseDB/whpg-deploy/internal/preflight"
	"github.com/EnterpriseDB/whpg-deploy/internal/prometheus"
	"github.com/EnterpriseDB/whpg-deploy/internal/resgroup"
	"github.com/EnterpriseDB/whpg-deploy/internal/smoketest"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
	"github.com/EnterpriseDB/whpg-deploy/internal/sshkeys"
	"github.com/EnterpriseDB/whpg-deploy/internal/verify"
	"github.com/EnterpriseDB/whpg-deploy/internal/wem"
)

// StepID is the canonical name used in the API and UI.
type StepID string

const (
	StepPreflight  StepID = "preflight"
	StepOSPrep     StepID = "osprep"
	StepInstall    StepID = "install"
	StepSSHKeys    StepID = "ssh-keys"
	StepDataDirs   StepID = "datadirs"
	StepVerify     StepID = "verify"
	StepInitDB     StepID = "initdb"
	StepResGroup   StepID = "resgroup"
	StepExtensions StepID = "extensions"
	StepSmoke      StepID = "smoketest"
	StepPerfTest   StepID = "perftest"
	StepPrometheus StepID = "prometheus"
	StepLoki       StepID = "loki"
	StepCollector  StepID = "collector"
	StepWEM        StepID = "wem"
)

// AllSteps in execution order. Extensions run AFTER initdb (cluster must exist
// for CREATE EXTENSION) but BEFORE smoketest (so health checks see them).
// resgroup runs between initdb and extensions: it activates the cgroup-v2
// resource manager, which any extension wanting per-resource-group quotas
// will benefit from. Perftest runs after smoketest. Collector + WEM run LAST:
// collector first (Prometheus + Loki need to be receiving data before WEM
// can render any dashboards), WEM second.
var AllSteps = []StepID{
	StepPreflight, StepOSPrep, StepInstall, StepSSHKeys,
	StepDataDirs, StepVerify, StepInitDB, StepResGroup, StepExtensions, StepSmoke,
	StepPerfTest, StepPrometheus, StepLoki, StepCollector, StepWEM,
}

// Status of a step.
type Status string

const (
	StatusPending Status = "pending"
	StatusRunning Status = "running"
	StatusOK      Status = "ok"
	StatusFailed  Status = "failed"
)

// LogLine is one line emitted to subscribers.
type LogLine struct {
	Step      StepID    `json:"step"`
	Timestamp time.Time `json:"ts"`
	Level     string    `json:"level"` // info | warn | error
	Message   string    `json:"msg"`
}

// StepState is the public snapshot for a step.
type StepState struct {
	ID       StepID    `json:"id"`
	Status   Status    `json:"status"`
	Started  time.Time `json:"started,omitempty"`
	Finished time.Time `json:"finished,omitempty"`
	Error    string    `json:"error,omitempty"`
}

// Runner owns the pipeline state and log fan-out.
type Runner struct {
	mu        sync.Mutex
	cfg       *config.Cluster
	cfgPath   string
	pool      *ssh.Pool
	states    map[StepID]*StepState
	buffers   map[StepID][]LogLine // ring of recent lines per step
	subs      map[chan LogLine]struct{}
	cancelFn  context.CancelFunc
	currentID StepID
	// fileLog, if non-nil, receives a formatted copy of every emit() call.
	// Used to keep a permanent on-disk audit trail of every command issued
	// by every step, since the in-memory ring buffer is lost on restart.
	fileLog *os.File
}

func NewRunner(cfgPath string) *Runner {
	r := &Runner{
		cfgPath: cfgPath,
		states:  map[StepID]*StepState{},
		buffers: map[StepID][]LogLine{},
		subs:    map[chan LogLine]struct{}{},
	}
	for _, s := range AllSteps {
		r.states[s] = &StepState{ID: s, Status: StatusPending}
	}
	return r
}

// SetFileLog attaches an open file to receive a copy of every emit() call.
// The runner takes ownership and closes it on Shutdown. Pass nil to detach.
// Every line is formatted as "TIMESTAMP LEVEL [step] message\n".
func (r *Runner) SetFileLog(f *os.File) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fileLog != nil && r.fileLog != f {
		_ = r.fileLog.Close()
	}
	r.fileLog = f
}

// ConfigPath returns the cluster.yaml path the runner was initialized with.
// Useful for the wizard endpoints which need to write to the same file.
func (r *Runner) ConfigPath() string {
	return r.cfgPath
}

// Subscribe returns a channel that receives every new log line.
// Caller must call the returned cancel to free resources.
func (r *Runner) Subscribe() (<-chan LogLine, func()) {
	ch := make(chan LogLine, 256)
	r.mu.Lock()
	r.subs[ch] = struct{}{}
	r.mu.Unlock()
	return ch, func() {
		r.mu.Lock()
		delete(r.subs, ch)
		r.mu.Unlock()
		close(ch)
	}
}

// Snapshot returns the current state of every step plus the recent log buffer.
func (r *Runner) Snapshot() ([]StepState, map[StepID][]LogLine) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]StepState, 0, len(AllSteps))
	for _, id := range AllSteps {
		out = append(out, *r.states[id])
	}
	bufs := make(map[StepID][]LogLine, len(r.buffers))
	for k, v := range r.buffers {
		copy := append([]LogLine(nil), v...)
		bufs[k] = copy
	}
	return out, bufs
}

// emit pushes a line to all subscribers and the per-step ring buffer.
// Buffer cap keeps memory bounded so a long-running install doesn't OOM.
const maxBuffered = 2000

func (r *Runner) emit(step StepID, level, msg string) {
	line := LogLine{Step: step, Timestamp: time.Now(), Level: level, Message: msg}
	r.mu.Lock()
	buf := r.buffers[step]
	buf = append(buf, line)
	if len(buf) > maxBuffered {
		buf = buf[len(buf)-maxBuffered:]
	}
	r.buffers[step] = buf
	subs := make([]chan LogLine, 0, len(r.subs))
	for c := range r.subs {
		subs = append(subs, c)
	}
	// Write to the audit file while still holding the lock so concurrent emits
	// don't interleave bytes within a single line. The cost is one syscall per
	// emit, which is fine — emits are bounded by SSH round-trip time anyway.
	if r.fileLog != nil {
		fmt.Fprintf(r.fileLog, "%s %-5s [%s] %s\n",
			line.Timestamp.Format("2006-01-02T15:04:05.000Z07:00"),
			strings.ToUpper(level), step, msg)
	}
	r.mu.Unlock()
	for _, c := range subs {
		select {
		case c <- line:
		default:
			// Drop if a subscriber is slow rather than blocking the pipeline.
		}
	}
}

func (r *Runner) setStatus(step StepID, fn func(*StepState)) {
	r.mu.Lock()
	fn(r.states[step])
	r.mu.Unlock()
}

// loadIfNeeded parses the YAML and opens SSH connections. Idempotent.
func (r *Runner) loadIfNeeded() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cfg != nil && r.pool != nil {
		return nil
	}
	c, err := config.Load(r.cfgPath)
	if err != nil {
		return err
	}
	pool := ssh.NewPool()
	pool.SetDialFn(func(host string) (*ssh.Client, error) {
		return ssh.Dial(host, c.SSH.Port, c.SSH.User, c.SSH.PrivateKeyPath)
	})
	for _, h := range c.AllHosts() {
		cli, err := ssh.Dial(h.Address, c.SSH.Port, c.SSH.User, c.SSH.PrivateKeyPath)
		if err != nil {
			pool.Close()
			return fmt.Errorf("dial %s: %w", h.Address, err)
		}
		pool.Add(h.Address, cli)
	}
	r.cfg = c
	r.pool = pool
	return nil
}

// loadConfigOnly parses the YAML and returns it without opening SSH.
// Used by read-only API handlers (like /api/cluster) that just need to
// surface the config in the UI — opening SSH there would 500 the page
// every time a host is temporarily unreachable.
func (r *Runner) loadConfigOnly() (*config.Cluster, error) {
	r.mu.Lock()
	if r.cfg != nil {
		c := r.cfg
		r.mu.Unlock()
		return c, nil
	}
	r.mu.Unlock()
	return config.Load(r.cfgPath)
}

// Cancel stops a running pipeline.
func (r *Runner) Cancel() {
	r.mu.Lock()
	cancel := r.cancelFn
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Run executes one or more steps in the order given.
// Special inputs:
//   - "all": runs the full pipeline.
//   - "from:<stepID>": runs <stepID> and every subsequent step in AllSteps.
//   - any valid StepID: runs just that step.
//
// Returns immediately if another run is in progress.
func (r *Runner) Run(step StepID) error {
	if err := r.loadIfNeeded(); err != nil {
		return err
	}

	// Resolve the input into the actual list of steps to run.
	todo, err := r.resolveTodo(step)
	if err != nil {
		return err
	}

	r.mu.Lock()
	if r.cancelFn != nil {
		r.mu.Unlock()
		return fmt.Errorf("a deploy step is already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancelFn = cancel
	r.mu.Unlock()

	go func() {
		defer func() {
			r.mu.Lock()
			r.cancelFn = nil
			r.mu.Unlock()
		}()
		for _, id := range todo {
			if err := r.runOne(ctx, id); err != nil {
				r.emit(id, "error", err.Error())
				return
			}
		}
	}()
	return nil
}

// resolveTodo translates a user-facing step argument into the concrete list
// of steps to run. Returns an error for unknown step IDs so the HTTP layer
// can surface a 400 to the client.
func (r *Runner) resolveTodo(step StepID) ([]StepID, error) {
	if step == "all" {
		return append([]StepID(nil), AllSteps...), nil
	}
	// "from:<id>" — resume the pipeline from the given step.
	if strings.HasPrefix(string(step), "from:") {
		anchor := StepID(strings.TrimPrefix(string(step), "from:"))
		idx := -1
		for i, s := range AllSteps {
			if s == anchor {
				idx = i
				break
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("unknown step %q in 'from:' selector", anchor)
		}
		return append([]StepID(nil), AllSteps[idx:]...), nil
	}
	// Single step — verify it's a known ID.
	for _, s := range AllSteps {
		if s == step {
			return []StepID{step}, nil
		}
	}
	return nil, fmt.Errorf("unknown step %q", step)
}

// Logger adapter so the Runner satisfies logx.Logger for the step packages.
func (r *Runner) loggerFor(id StepID) *stepLogger {
	return &stepLogger{r: r, id: id}
}

type stepLogger struct {
	r  *Runner
	id StepID
}

func (l *stepLogger) Info(msg string)  { l.r.emit(l.id, "info", msg) }
func (l *stepLogger) Warn(msg string)  { l.r.emit(l.id, "warn", msg) }
func (l *stepLogger) Error(msg string) { l.r.emit(l.id, "error", msg) }

func (r *Runner) runOne(ctx context.Context, id StepID) error {
	r.mu.Lock()
	r.currentID = id
	r.buffers[id] = nil // clear previous run
	r.mu.Unlock()

	r.setStatus(id, func(s *StepState) {
		s.Status = StatusRunning
		s.Started = time.Now()
		s.Finished = time.Time{}
		s.Error = ""
	})
	r.emit(id, "info", fmt.Sprintf("==> %s starting", id))

	logger := r.loggerFor(id)
	// Attach the step's logger to every SSH client so every command issued by
	// this step gets logged with [host$] prefix and credential redaction.
	// Detached at the end of the step to avoid bleeding lines into other steps.
	r.pool.SetLogger(logger)
	defer r.pool.SetLogger(nil)

	var err error
	switch id {
	case StepPreflight:
		dirs := append([]string{r.cfg.DataDirs.CoordinatorDir}, r.cfg.DataDirs.SegmentDirs...)
		err = preflight.Run(ctx, r.pool, dirs, r.cfg.InitDB.AllowRootEBSTest, logger)
	case StepOSPrep:
		err = osprep.Run(ctx, r.pool, r.cfg, logger)
	case StepInstall:
		err = install.Run(ctx, r.pool, r.cfg, logger)
	case StepSSHKeys:
		err = sshkeys.Setup(ctx, r.pool, r.cfg, logger)
	case StepDataDirs:
		err = datadirs.Run(ctx, r.pool, r.cfg, logger)
	case StepVerify:
		err = verify.Run(ctx, r.pool, r.cfg, logger)
	case StepInitDB:
		err = initdb.Run(ctx, r.pool, r.cfg, logger)
	case StepResGroup:
		err = resgroup.Run(ctx, r.pool, r.cfg, logger)
	case StepExtensions:
		err = extensions.Run(ctx, r.pool, r.cfg, logger)
	case StepSmoke:
		err = smoketest.Run(ctx, r.pool, r.cfg, logger)
	case StepPerfTest:
		err = perftest.Run(ctx, r.pool, r.cfg, logger)
	case StepPrometheus:
		err = prometheus.Run(ctx, r.pool, r.cfg, logger)
	case StepLoki:
		err = loki.Run(ctx, r.pool, r.cfg, logger)
	case StepCollector:
		err = collector.Run(ctx, r.pool, r.cfg, logger)
	case StepWEM:
		err = wem.Run(ctx, r.pool, r.cfg, logger)
	default:
		err = fmt.Errorf("unknown step %s", id)
	}

	r.setStatus(id, func(s *StepState) {
		s.Finished = time.Now()
		if err != nil {
			s.Status = StatusFailed
			s.Error = err.Error()
		} else {
			s.Status = StatusOK
		}
	})
	if err != nil {
		r.emit(id, "error", fmt.Sprintf("FAIL: %v", err))
		return err
	}
	r.mu.Lock()
	started := r.states[id].Started
	r.mu.Unlock()
	r.emit(id, "info", fmt.Sprintf("==> %s OK (%s)", id, time.Since(started).Round(time.Millisecond)))
	return nil
}

// Reset clears all step state. Useful before a fresh full run.
func (r *Runner) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.states {
		s.Status = StatusPending
		s.Started = time.Time{}
		s.Finished = time.Time{}
		s.Error = ""
	}
	r.buffers = map[StepID][]LogLine{}
}
