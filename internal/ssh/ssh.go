package ssh

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sync/errgroup"
)

// CmdLogger is the minimal logging interface the SSH layer uses. We don't
// import internal/logx here to avoid a circular dep — the runner adapts its
// logx.Logger into something that satisfies this interface.
type CmdLogger interface {
	Info(msg string)
}

// Client wraps a single ssh.Client and gives us Run/Put/Sudo helpers.
type Client struct {
	host string
	user string
	cli  *ssh.Client
	// log, if set, receives one Info() call per command sent to this host.
	// Commands are redacted (subscription tokens, passwords) before logging.
	log CmdLogger
}

// SetLogger attaches a per-step logger to this client. Subsequent Run / Put
// calls will log the command verbatim (after redaction). Pass nil to disable.
func (c *Client) SetLogger(l CmdLogger) { c.log = l }

// Result of a remote command.
type Result struct {
	Host    string
	Stdout  string
	Stderr  string
	ExitErr error
}

// Dial opens an SSH connection using a private key file.
func Dial(host string, port int, user, keyPath string) (*Client, error) {
	keyBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, fmt.Errorf("read key %s: %w", keyPath, err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	cfg := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		// Production: pin a known_hosts callback. For initial bring-up we accept any.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}
	addr := fmt.Sprintf("%s:%d", host, port)
	cli, err := ssh.Dial("tcp", addr, cfg)
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", addr, err)
	}
	return &Client{host: host, user: user, cli: cli}, nil
}

func (c *Client) Close() error { return c.cli.Close() }

// Run executes a single command and captures stdout/stderr.
func (c *Client) Run(ctx context.Context, cmd string) Result {
	c.logCmd(cmd)
	r := Result{Host: c.host}
	sess, err := c.cli.NewSession()
	if err != nil {
		r.ExitErr = err
		return r
	}
	defer sess.Close()

	var so, se bytes.Buffer
	sess.Stdout = &so
	sess.Stderr = &se

	done := make(chan error, 1)
	go func() { done <- sess.Run(cmd) }()
	select {
	case err = <-done:
		r.ExitErr = err
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		r.ExitErr = ctx.Err()
	}
	r.Stdout = so.String()
	r.Stderr = se.String()
	return r
}

// MustRun is Run that returns an error when ExitErr != nil, with stderr included.
func (c *Client) MustRun(ctx context.Context, cmd string) (string, error) {
	r := c.Run(ctx, cmd)
	if r.ExitErr != nil {
		return r.Stdout, fmt.Errorf("[%s] %q: %v\nstderr: %s", c.host, cmd, r.ExitErr, r.Stderr)
	}
	return r.Stdout, nil
}

// RunStream runs cmd and calls onLine for each line of combined stdout+stderr
// as it is produced, so long-running remote commands (e.g. deploy-observability,
// which ssh's to every host and can take minutes) show live progress instead of
// going silent until they exit. Stdin is left unset, so the remote command sees
// EOF on stdin and can never block waiting for input. Returns the command's
// exit error, if any.
func (c *Client) RunStream(ctx context.Context, cmd string, onLine func(string)) error {
	c.logCmd(cmd)
	sess, err := c.cli.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()

	pr, pw := io.Pipe()
	sess.Stdout = pw
	sess.Stderr = pw

	scanDone := make(chan struct{})
	go func() {
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			onLine(sc.Text())
		}
		close(scanDone)
	}()

	runErr := make(chan error, 1)
	go func() { runErr <- sess.Run(cmd) }()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGKILL)
		_ = pw.Close()
		<-scanDone
		return ctx.Err()
	case e := <-runErr:
		_ = pw.Close()
		<-scanDone
		return e
	}
}

// Put uploads content to a remote path via the `install -m MODE /dev/stdin PATH` pattern.
// We avoid SFTP to keep the dependency surface small; for large files use scp on coordinator.
func (c *Client) Put(ctx context.Context, content []byte, remotePath string, mode string) error {
	c.logCmd(fmt.Sprintf("# upload %d bytes -> %s (mode %s)", len(content), remotePath, mode))
	sess, err := c.cli.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	cmd := fmt.Sprintf("install -m %s /dev/stdin %s", mode, remotePath)
	if err := sess.Start(cmd); err != nil {
		return err
	}
	if _, err := io.Copy(stdin, bytes.NewReader(content)); err != nil {
		_ = stdin.Close()
		return err
	}
	_ = stdin.Close()
	return sess.Wait()
}

// logCmd emits the command to the attached logger (if any) with the host
// prefix and basic secret redaction. We log the *redacted* form, never the raw
// command — so anything that looks like a token or password stays out of logs.
func (c *Client) logCmd(cmd string) {
	if c.log == nil {
		return
	}
	c.log.Info(fmt.Sprintf("[%s$] %s", c.host, redact(cmd)))
}

// redactPatterns matches common credential tokens we should mask before logging.
// Add patterns here as new credential-bearing flags appear in the deployer.
var redactPatterns = []*regexp.Regexp{
	// EDB_SUBSCRIPTION_TOKEN=<value>  →  EDB_SUBSCRIPTION_TOKEN=***
	regexp.MustCompile(`(EDB_SUBSCRIPTION_TOKEN)=("?)[^"\s'&]+("?)`),
	// downloads.enterprisedb.com/<token>/...  →  downloads.enterprisedb.com/***/...
	regexp.MustCompile(`(downloads\.enterprisedb\.com/)[^/"\s']+(/)`),
	// Generic password=... in env / arg form.
	regexp.MustCompile(`(?i)(password|passwd|secret|token)=("?)[^"\s'&]+("?)`),
	// PostgreSQL connection URIs that embed a password.
	regexp.MustCompile(`(postgres(?:ql)?://[^:/\s]+:)[^@/\s]+(@)`),
}

func redact(s string) string {
	for _, re := range redactPatterns {
		s = re.ReplaceAllString(s, "${1}***${2}")
	}
	return s
}

// Pool holds one Client per host for the duration of a deploy.
//
// dialFn is the function used to (re-)establish a connection. It's set by
// the runner once at startup and lets Drop+Reconnect work without each
// caller having to thread the SSH params through.
type Pool struct {
	mu     sync.Mutex
	conns  map[string]*Client
	dialFn func(host string) (*Client, error)
}

func NewPool() *Pool { return &Pool{conns: map[string]*Client{}} }

// SetDialFn registers the connector used by Reconnect. Callers that build
// the pool by hand (older code paths) can leave it nil — Reconnect will
// then return an error if invoked.
func (p *Pool) SetDialFn(fn func(host string) (*Client, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dialFn = fn
}

func (p *Pool) Add(host string, c *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.conns[host] = c
}

func (p *Pool) Get(host string) *Client {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conns[host]
}

// Drop closes and removes the cached client for a host. Called before a
// host reboots — the cached connection will become invalid as soon as the
// host goes down.
func (p *Pool) Drop(host string) {
	p.mu.Lock()
	c := p.conns[host]
	delete(p.conns, host)
	p.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

// HostReachable opens a quick TCP connection to the host's SSH port and
// returns true if it succeeds within ~3 seconds. Used by reboot loops to
// poll for "host went down" or "host came back". Doesn't authenticate —
// just probes that something is listening.
func (p *Pool) HostReachable(ctx context.Context, host string) bool {
	d := net.Dialer{Timeout: 3 * time.Second}
	addr := host
	if _, _, err := net.SplitHostPort(host); err != nil {
		// host didn't have a port — assume 22.
		addr = host + ":22"
	}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Reconnect re-establishes the SSH client for a host using the dialFn set
// at pool init. The new client replaces any prior client for that host.
func (p *Pool) Reconnect(ctx context.Context, host string) error {
	p.mu.Lock()
	dial := p.dialFn
	p.mu.Unlock()
	if dial == nil {
		return fmt.Errorf("pool has no dialFn registered; cannot reconnect to %s", host)
	}
	// Try a few times — sshd may take a few seconds to accept connections
	// even after the port is open.
	var lastErr error
	for i := 0; i < 10; i++ {
		c, err := dial(host)
		if err == nil {
			p.Add(host, c)
			return nil
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return fmt.Errorf("reconnect %s: %w", host, lastErr)
}

func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		_ = c.Close()
	}
}

// SetLogger attaches the same per-step logger to every client in the pool.
// Pass nil to detach (e.g. between steps so logs don't bleed across stages).
func (p *Pool) SetLogger(l CmdLogger) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.SetLogger(l)
	}
}

// FanOut runs fn against every host in parallel, bounded by concurrency.
// First non-nil error cancels the rest.
func (p *Pool) FanOut(ctx context.Context, concurrency int, fn func(ctx context.Context, host string, c *Client) error) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(concurrency)
	p.mu.Lock()
	hosts := make([]string, 0, len(p.conns))
	for h := range p.conns {
		hosts = append(hosts, h)
	}
	p.mu.Unlock()

	for _, h := range hosts {
		h := h
		c := p.Get(h)
		g.Go(func() error { return fn(gctx, h, c) })
	}
	return g.Wait()
}


