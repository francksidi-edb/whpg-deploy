// Package env handles loading whpg-deploy configuration from .env files
// and from the process environment.
//
// Loading order (first found wins):
//
//  1. The path passed to LoadFromPath(), if non-empty
//  2. ./.env (current working directory)
//  3. $XDG_CONFIG_HOME/whpg-deploy/env (or $HOME/.config/whpg-deploy/env)
//
// Variables already present in the process environment ALWAYS win over the
// .env file. So `EDB_SUBSCRIPTION_TOKEN=foo ./whpg-deploy ...` overrides any
// value in .env. This matches the behavior of common Go env loaders and lets
// CI/CD systems inject secrets without touching the file.
//
// Recognized variables:
//
//	EDB_SUBSCRIPTION_TOKEN  Required. Authenticates to EDB private dnf repos.
//	PXF_S3_SECRET_KEY       Required if pxf_servers reference this env var.
//	                        Configurable per server via secret_key_env.
//
//	WHPG_LOG_DIR            Directory for audit logs. Default /var/log/whpg-deploy.
//	WHPG_AUDIT_LOG          Full path for the audit log. Default <LOG_DIR>/whpg-deploy-<timestamp>.log
//	WHPG_TRACE_LOG          Full path for the trace log (verbose SSH commands). Default empty (no separate trace log).
//
//	WHPG_UI_ADDR            UI bind address. Default 127.0.0.1:7878.
//	WHPG_UI_AUTH_TOKEN      If set, UI requires this token in Authorization header.
//
// .env file format is the standard one: lines of KEY=VALUE, optional quotes
// around the value, # for comments, blank lines ignored. We don't support
// shell-style export, command substitution, or interpolation — those need a
// shell anyway and would surprise users.
package env

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config is the materialized view of all whpg-deploy env vars after .env
// + process env have been merged. Steps and commands consume this struct
// rather than calling os.Getenv directly, so the source-of-truth and the
// defaults are in one place.
type Config struct {
	EDBToken      string // EDB_SUBSCRIPTION_TOKEN
	PXFSecretKey  string // PXF_S3_SECRET_KEY (or whatever secret_key_env points to per-server)
	LogDir        string // WHPG_LOG_DIR — default /var/log/whpg-deploy
	AuditLogPath  string // WHPG_AUDIT_LOG — derived from LogDir if empty
	TraceLogPath  string // WHPG_TRACE_LOG — empty means no separate trace log
	UIAddr        string // WHPG_UI_ADDR — default 127.0.0.1:7878
	UIAuthToken   string // WHPG_UI_AUTH_TOKEN — empty means no UI auth (NOT recommended for prod)
	EnvFileLoaded string // path of the .env file that was loaded; empty if none
}

// Load runs the resolution order described in the package doc and returns
// a Config. It mutates os.Environ() so subprocesses (and other callers of
// os.Getenv) see the merged values too. errExplicitMissing is returned only
// if the caller passed an explicit path that doesn't exist — we deliberately
// don't error out when no .env is found, since CI/prod often inject env vars
// directly without an .env file at all.
func Load(explicitPath string) (*Config, error) {
	loaded := ""
	if explicitPath != "" {
		// User asked for this specific file — error if missing.
		if err := loadFile(explicitPath); err != nil {
			return nil, fmt.Errorf("load --env %s: %w", explicitPath, err)
		}
		loaded = explicitPath
	} else {
		// Try working directory then user config dir. Best-effort.
		for _, p := range candidatePaths() {
			if _, err := os.Stat(p); err == nil {
				if err := loadFile(p); err != nil {
					return nil, fmt.Errorf("load %s: %w", p, err)
				}
				loaded = p
				break
			}
		}
	}

	cfg := &Config{
		EDBToken:      os.Getenv("EDB_SUBSCRIPTION_TOKEN"),
		PXFSecretKey:  os.Getenv("PXF_S3_SECRET_KEY"),
		LogDir:        firstNonEmpty(os.Getenv("WHPG_LOG_DIR"), "/var/log/whpg-deploy"),
		AuditLogPath:  os.Getenv("WHPG_AUDIT_LOG"),
		TraceLogPath:  os.Getenv("WHPG_TRACE_LOG"),
		UIAddr:        firstNonEmpty(os.Getenv("WHPG_UI_ADDR"), "127.0.0.1:7878"),
		UIAuthToken:   os.Getenv("WHPG_UI_AUTH_TOKEN"),
		EnvFileLoaded: loaded,
	}

	// Derive default audit log path from LogDir if not explicitly set.
	if cfg.AuditLogPath == "" {
		stamp := time.Now().Format("20060102-150405")
		cfg.AuditLogPath = filepath.Join(cfg.LogDir, fmt.Sprintf("whpg-deploy-%s.log", stamp))
	}
	return cfg, nil
}

func candidatePaths() []string {
	out := []string{".env"}
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		out = append(out, filepath.Join(x, "whpg-deploy", "env"))
	}
	if h, _ := os.UserHomeDir(); h != "" {
		out = append(out, filepath.Join(h, ".config", "whpg-deploy", "env"))
	}
	return out
}

// loadFile reads a .env file and calls os.Setenv for any key NOT already
// in the environment. Existing env vars take precedence (so CI/CD can
// override anything in .env).
func loadFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return parseInto(f, func(k, v string) {
		// Process env wins.
		if _, present := os.LookupEnv(k); !present {
			_ = os.Setenv(k, v)
		}
	})
}

// parseInto reads .env-style lines from r and calls set(key, value) for each.
// We support the common subset: KEY=VALUE, optional surrounding double or
// single quotes (which are stripped), # comments at start of line or after a
// space-separator. We do NOT support variable interpolation ($FOO),
// command substitution, or multi-line values — these would need a shell to
// be implemented correctly and aren't worth the surprise factor.
func parseInto(r io.Reader, set func(k, v string)) error {
	sc := bufio.NewScanner(r)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		raw := sc.Text()
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Tolerate `export KEY=VALUE` for muscle-memory.
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return fmt.Errorf("line %d: expected KEY=VALUE, got %q", lineNo, raw)
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		// Strip a single set of surrounding quotes if balanced.
		if len(val) >= 2 {
			f, l := val[0], val[len(val)-1]
			if (f == '"' && l == '"') || (f == '\'' && l == '\'') {
				val = val[1 : len(val)-1]
			}
		}
		set(key, val)
	}
	return sc.Err()
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
