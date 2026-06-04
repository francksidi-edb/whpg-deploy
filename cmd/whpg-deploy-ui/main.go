package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/env"
	"github.com/EnterpriseDB/whpg-deploy/internal/server"
)

func main() {
	cfgPath := flag.String("config", "cluster.yaml", "path to cluster YAML")
	addr := flag.String("addr", "", "HTTP listen address (overrides WHPG_UI_ADDR; falls back to 127.0.0.1:7878)")
	logDir := flag.String("log-dir", "",
		"directory for the on-disk audit log (overrides WHPG_LOG_DIR; an empty string + no env disables file logging)")
	envPath := flag.String("env", "", "path to .env file (default: ./.env, then ~/.config/whpg-deploy/env)")
	flag.Parse()

	// Load .env first so WHPG_* vars are available for resolution below.
	ec, err := env.Load(*envPath)
	if err != nil {
		log.Fatalf("env load: %v", err)
	}
	if ec.EnvFileLoaded != "" {
		log.Printf("env file:  %s", ec.EnvFileLoaded)
	}

	// Resolve the bind address: --addr flag wins, then WHPG_UI_ADDR, then default.
	bindAddr := *addr
	if bindAddr == "" {
		bindAddr = ec.UIAddr
	}
	// Resolve log dir similarly.
	resolvedLogDir := *logDir
	if resolvedLogDir == "" {
		resolvedLogDir = ec.LogDir
	}

	r := server.NewRunner(*cfgPath)
	api := &server.API{Runner: r}

	// Open a timestamped audit log file. Every emit() — step messages, command
	// log lines, errors — gets mirrored here, in addition to the in-memory
	// streaming buffer. The browser tab can be closed and reopened, the
	// process can crash, and this file still has the full trail.
	if resolvedLogDir != "" {
		f, path, err := openAuditLog(resolvedLogDir)
		if err != nil {
			log.Printf("⚠  could not open audit log in %s: %v (continuing without file logging)", resolvedLogDir, err)
		} else {
			r.SetFileLog(f)
			log.Printf("audit log: %s", path)
		}
	}

	log.Printf("whpg-deploy-ui listening on http://%s (config: %s)", bindAddr, *cfgPath)
	if ec.UIAuthToken == "" {
		log.Printf("⚠  No auth — bind to 127.0.0.1 or front with a reverse proxy + auth.")
	} else {
		log.Printf("auth: requiring Authorization: Bearer <WHPG_UI_AUTH_TOKEN> on every request")
	}
	if err := http.ListenAndServe(bindAddr, api.Routes()); err != nil {
		log.Fatal(err)
	}
}

// openAuditLog creates dir if needed, then opens
// dir/whpg-deploy-YYYYMMDD-HHMMSS.log for append, and refreshes a stable
// dir/whpg-deploy-latest.log symlink to point at it. Returns the open
// file and its absolute path.
func openAuditLog(dir string) (*os.File, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, "", err
	}
	name := fmt.Sprintf("whpg-deploy-%s.log", time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, "", err
	}
	// Refresh the "latest" symlink. Best-effort — symlink creation can fail on
	// odd filesystems, but it's just a convenience so we don't bail on error.
	latest := filepath.Join(dir, "whpg-deploy-latest.log")
	_ = os.Remove(latest)
	_ = os.Symlink(name, latest)
	return f, path, nil
}
