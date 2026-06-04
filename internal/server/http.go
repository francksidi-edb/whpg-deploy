package server

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/wizard"
)

//go:embed all:web
var webFS embed.FS

// API wires HTTP endpoints to a Runner.
type API struct {
	Runner *Runner
}

func (a *API) Routes() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/state", a.getState)
	mux.HandleFunc("/api/run/", a.postRun)          // POST /api/run/{step|all}
	mux.HandleFunc("/api/run-from/", a.postRunFrom) // POST /api/run-from/{step}
	mux.HandleFunc("/api/cancel", a.postCancel)
	mux.HandleFunc("/api/reset", a.postReset)
	mux.HandleFunc("/api/stream", a.getStream)
	mux.HandleFunc("/api/cluster", a.getCluster)

	// Wizard endpoints. /preview returns the rendered YAML without
	// touching disk; /save writes to the configured cluster.yaml path
	// (with auto-backup of any existing file).
	mux.HandleFunc("/api/wizard/preview", a.postWizardPreview)
	mux.HandleFunc("/api/wizard/save", a.postWizardSave)

	// Static UI. Embedded FS keeps the binary self-contained; no separate web dir to ship.
	sub, _ := fs.Sub(webFS, "web")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	return mux
}

func (a *API) getState(w http.ResponseWriter, r *http.Request) {
	steps, bufs := a.Runner.Snapshot()
	resp := map[string]any{
		"steps":  steps,
		"recent": bufs,
		// Wizard tab is always available — it has no external dependencies.
		// Kept as a flag so the UI's tab logic mirrors the (clickhouse-deploy)
		// pattern and we have a hook to disable it later if needed.
		"wizard_enabled": true,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *API) postRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	step := strings.TrimPrefix(r.URL.Path, "/api/run/")
	if step == "" {
		http.Error(w, "missing step", http.StatusBadRequest)
		return
	}
	// The runner validates the step ID and returns an informative error.
	// 409 Conflict if another run is in progress; 400 Bad Request for unknown step.
	if err := a.Runner.Run(StepID(step)); err != nil {
		code := http.StatusConflict
		if strings.HasPrefix(err.Error(), "unknown step") {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started", "step": step})
}

// postRunFrom is a thin wrapper around postRun that turns the URL into the
// "from:<step>" syntax the runner expects. Kept as a separate endpoint so the
// UI's intent is explicit in the network panel and access logs.
func (a *API) postRunFrom(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	step := strings.TrimPrefix(r.URL.Path, "/api/run-from/")
	if step == "" {
		http.Error(w, "missing step", http.StatusBadRequest)
		return
	}
	if err := a.Runner.Run(StepID("from:" + step)); err != nil {
		code := http.StatusConflict
		if strings.HasPrefix(err.Error(), "unknown step") {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "started", "from": step})
}

func (a *API) postCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.Runner.Cancel()
	writeJSON(w, http.StatusOK, map[string]string{"status": "cancel-requested"})
}

func (a *API) postReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	a.Runner.Reset()
	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

func (a *API) getCluster(w http.ResponseWriter, r *http.Request) {
	// Show non-sensitive cluster summary so the UI can render hosts.
	// We only need the YAML parsed — opening SSH would be wasteful and
	// would 500 the page if any host happens to be temporarily unreachable.
	c, err := a.Runner.loadConfigOnly()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := map[string]any{
		"version":      c.Version,
		"admin_user":   c.AdminUser,
		"coordinator":  c.Coordinator,
		"standby":      c.Standby,
		"segments":     c.Segments,
		"data_dirs":    c.DataDirs,
		"os":           c.OS,
		"edb_os_major": c.EDB.OSMajor,
	}
	writeJSON(w, http.StatusOK, resp)
}

// getStream is a Server-Sent Events endpoint that pushes every log line.
// Browsers reconnect automatically on disconnect; we replay nothing on reconnect — clients
// should call /api/state to backfill, then resume the stream.
func (a *API) getStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable nginx buffering if reverse-proxied

	ch, cancel := a.Runner.Subscribe()
	defer cancel()

	// Heartbeat every 15s so intermediaries don't time out the connection.
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case line, ok := <-ch:
			if !ok {
				return
			}
			payload, _ := json.Marshal(line)
			fmt.Fprintf(w, "event: log\ndata: %s\n\n", payload)
			// Also push the latest step states so the UI badges update without polling.
			steps, _ := a.Runner.Snapshot()
			statePayload, _ := json.Marshal(steps)
			fmt.Fprintf(w, "event: state\ndata: %s\n\n", statePayload)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprintf(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

// ─── Wizard endpoints ────────────────────────────────────────────────────
//
// /api/wizard/preview accepts a JSON body matching wizard.Answers, returns
// the rendered YAML as plain text in a {"yaml": "..."} envelope. No disk
// I/O. Used to give the user a live preview before they commit.
//
// /api/wizard/save accepts the same JSON body PLUS a "filename" override,
// renders the YAML, and writes it to disk. Behaviour:
//   - If the target file already exists, it's renamed to
//     <path>.backup-YYYYMMDD-HHMMSS BEFORE the new file is written.
//     This way the user always has at least one fallback they can diff.
//   - Atomic write: render to a temp file in the same directory, then
//     rename. Avoids leaving a half-written file if the process is
//     killed mid-flight.
//   - Returns {ok, path, backup} on success, {error} with a non-200
//     status on any failure.

// wizardRequest is the on-the-wire shape. It mirrors wizard.Answers
// exactly so we can decode straight into it. The Filename field is only
// consumed by /save.
type wizardRequest struct {
	Filename              string                  `json:"filename,omitempty"`
	Hosts                 []string                `json:"hosts"`
	Coordinator           string                  `json:"coordinator"`
	Standby               string                  `json:"standby"`
	EnableMirroring       bool                    `json:"enable_mirroring"`
	PrimariesPerHost      int                     `json:"primaries_per_host"` // → expanded to SegmentDirs
	SSHUser               string                  `json:"ssh_user"`
	SSHKeyPath            string                  `json:"ssh_key_path"`
	OSMajor               int                     `json:"os_major"`
	WHPGMajor             int                     `json:"whpg_major"`
	Version               string                  `json:"version"`
	AllowRootEBS          bool                    `json:"allow_root_ebs"`
	IncludeVector         bool                    `json:"include_vector"`
	IncludePGAA           bool                    `json:"include_pgaa"`
	IncludePXF            bool                    `json:"include_pxf"`
	PXFMinIOEndpoint      string                  `json:"pxf_minio_endpoint"`
	PXFMinIOAccess        string                  `json:"pxf_minio_access"`
	IncludePerfTest       bool                    `json:"include_perftest"`
	IncludeWEM            bool                    `json:"include_wem"`
	WEMPrometheusURL      string                  `json:"wem_prometheus_url"`
	WEMLokiURL            string                  `json:"wem_loki_url"`
	IncludePrometheus     bool                    `json:"include_prometheus"`
	PrometheusVersion     string                  `json:"prometheus_version"`
	PrometheusInstallHost string                  `json:"prometheus_install_host"`
	PrometheusPort        int                     `json:"prometheus_port"`
	IncludeLoki           bool                    `json:"include_loki"`
	LokiInstallHost       string                  `json:"loki_install_host"`
	LokiPort              int                     `json:"loki_port"`
	Addons                []string                `json:"addons,omitempty"`
	CustomExtensions      []customExtensionParams `json:"custom_extensions,omitempty"`

	// Package source selector. One of "online", "airgapped_http",
	// "airgapped_local". Empty defaults to "online" server-side.
	Source         string               `json:"source"`
	AirgappedHTTP  airgappedHTTPParams  `json:"airgapped_http"`
	AirgappedLocal airgappedLocalParams `json:"airgapped_local"`
}

// airgappedHTTPParams is the JSON shape for the HTTP-mirror mode.
type airgappedHTTPParams struct {
	BaseURL       string `json:"base_url"`
	GPGCheck      bool   `json:"gpg_check"`
	GPGKeyURL     string `json:"gpg_key_url"`
	Username      string `json:"username"`
	PasswordEnv   string `json:"password_env"`
	EpelBaseURL   string `json:"epel_base_url"`
	EpelGPGKeyURL string `json:"epel_gpg_key_url"`
}

// airgappedLocalParams is the JSON shape for the local file:// mode.
type airgappedLocalParams struct {
	RPMDir   string `json:"rpm_dir"`
	GPGCheck bool   `json:"gpg_check"`
}

// customExtensionParams is the JSON form of wizard.CustomExtension.
// We use snake_case in JSON to match the rest of the request body.
type customExtensionParams struct {
	Name            string `json:"name"`
	Package         string `json:"package"`
	Database        string `json:"database"`
	RequiresRestart bool   `json:"requires_restart"`
	Cascade         bool   `json:"cascade"`
	LibraryName     string `json:"library_name"`
}

// toAnswers converts the wire format into wizard.Answers. The wizard
// expects SegmentDirs/MirrorDirs as explicit lists; we expand
// primaries_per_host into the conventional /data/primary, /data/primary1,
// /data/primary2, ... pattern (matching what the CLI wizard does).
//
// Addons: if the request omits the field (or sends an empty list), we
// fall back to wizard.DefaultAddons() so the generated YAML always has
// at least the historically-shipped addon set. If the user explicitly
// wants ZERO addons, they can pass `["__none__"]` and we'll detect that
// sentinel value.
func (req *wizardRequest) toAnswers() *wizard.Answers {
	primaries := req.PrimariesPerHost
	if primaries < 1 {
		primaries = 2
	}
	segs := make([]string, primaries)
	mirs := make([]string, primaries)
	for i := 0; i < primaries; i++ {
		suffix := ""
		if i > 0 {
			suffix = fmt.Sprintf("%d", i)
		}
		segs[i] = "/data/primary" + suffix
		mirs[i] = "/data/primary_mirror" + suffix
	}

	major := req.WHPGMajor
	if major != 6 && major != 7 {
		major = 7
	}
	addons := req.Addons
	if len(addons) == 0 {
		addons = wizard.DefaultAddonsFor(major)
	} else if len(addons) == 1 && addons[0] == "__none__" {
		addons = []string{} // explicit empty
	}

	customs := make([]wizard.CustomExtension, 0, len(req.CustomExtensions))
	for _, c := range req.CustomExtensions {
		// Ignore entirely-empty rows (the UI can send these from
		// half-filled custom rows the user added then forgot about).
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Package) == "" {
			continue
		}
		customs = append(customs, wizard.CustomExtension{
			Name:            strings.TrimSpace(c.Name),
			Package:         strings.TrimSpace(c.Package),
			Database:        strings.TrimSpace(c.Database),
			RequiresRestart: c.RequiresRestart,
			Cascade:         c.Cascade,
			LibraryName:     strings.TrimSpace(c.LibraryName),
		})
	}

	// Resolve the source. Empty / unknown defaults to "online" — the
	// validateRequest call upstream will have already rejected truly
	// invalid values.
	source := req.Source
	if source == "" {
		source = "online"
	}

	return &wizard.Answers{
		Hosts:                 req.Hosts,
		Coordinator:           req.Coordinator,
		Standby:               req.Standby,
		SegmentDirs:           segs,
		MirrorDirs:            mirs,
		EnableMirroring:       req.EnableMirroring,
		SSHUser:               req.SSHUser,
		SSHKeyPath:            req.SSHKeyPath,
		OSMajor:               req.OSMajor,
		WHPGMajor:             major,
		Version:               req.Version,
		AllowRootEBS:          req.AllowRootEBS,
		IncludeVector:         req.IncludeVector,
		IncludePGAA:           req.IncludePGAA,
		IncludePXF:            req.IncludePXF,
		PXFMinIOEndpoint:      req.PXFMinIOEndpoint,
		PXFMinIOAccess:        req.PXFMinIOAccess,
		IncludePerfTest:       req.IncludePerfTest,
		IncludeWEM:            req.IncludeWEM,
		WEMPrometheusURL:      req.WEMPrometheusURL,
		WEMLokiURL:            req.WEMLokiURL,
		IncludePrometheus:     req.IncludePrometheus,
		PrometheusVersion:     req.PrometheusVersion,
		PrometheusInstallHost: req.PrometheusInstallHost,
		PrometheusPort:        req.PrometheusPort,
		IncludeLoki:           req.IncludeLoki,
		LokiInstallHost:       req.LokiInstallHost,
		LokiPort:              req.LokiPort,
		Addons:                addons,
		CustomExtensions:      customs,
		Source:                source,
		AirgappedHTTP: wizard.AirgappedHTTPParams{
			BaseURL:       strings.TrimSpace(req.AirgappedHTTP.BaseURL),
			GPGCheck:      req.AirgappedHTTP.GPGCheck,
			GPGKeyURL:     strings.TrimSpace(req.AirgappedHTTP.GPGKeyURL),
			Username:      strings.TrimSpace(req.AirgappedHTTP.Username),
			PasswordEnv:   strings.TrimSpace(req.AirgappedHTTP.PasswordEnv),
			EpelBaseURL:   strings.TrimSpace(req.AirgappedHTTP.EpelBaseURL),
			EpelGPGKeyURL: strings.TrimSpace(req.AirgappedHTTP.EpelGPGKeyURL),
		},
		AirgappedLocal: wizard.AirgappedLocalParams{
			RPMDir:   strings.TrimSpace(req.AirgappedLocal.RPMDir),
			GPGCheck: req.AirgappedLocal.GPGCheck,
		},
	}
}

// validateRequest catches the few constraints the wizard's interactive
// loop normally enforces but that we lose when accepting JSON directly.
// Anything more sophisticated (e.g. SSH key file existence) belongs in
// a future /api/wizard/validate endpoint.
func (req *wizardRequest) validateRequest() error {
	if len(req.Hosts) == 0 {
		return fmt.Errorf("at least one host is required")
	}
	for i, h := range req.Hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			return fmt.Errorf("host #%d is empty", i+1)
		}
		req.Hosts[i] = h
	}
	if req.Coordinator == "" {
		return fmt.Errorf("coordinator host is required")
	}
	// Coordinator must be one of the listed hosts.
	found := false
	for _, h := range req.Hosts {
		if h == req.Coordinator {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("coordinator %q is not in the hosts list", req.Coordinator)
	}
	// Standby must also be a known host (if set), and not the coordinator.
	if req.Standby != "" {
		if req.Standby == req.Coordinator {
			return fmt.Errorf("standby cannot be the same as coordinator")
		}
		found = false
		for _, h := range req.Hosts {
			if h == req.Standby {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("standby %q is not in the hosts list", req.Standby)
		}
	}
	if req.OSMajor != 7 && req.OSMajor != 8 && req.OSMajor != 9 {
		return fmt.Errorf("os_major must be 7, 8, or 9 (got %d)", req.OSMajor)
	}

	// Source validation. Empty is treated as "online" downstream so we
	// only reject explicit unknown values here.
	switch req.Source {
	case "", "online":
		// nothing else to check; subscription_token is read from env at
		// deploy time, not from the YAML.
	case "airgapped_http":
		if strings.TrimSpace(req.AirgappedHTTP.BaseURL) == "" {
			return fmt.Errorf("airgapped_http requires base_url")
		}
		// If the user enabled GPG check, they must also give us the key URL.
		if req.AirgappedHTTP.GPGCheck && strings.TrimSpace(req.AirgappedHTTP.GPGKeyURL) == "" {
			return fmt.Errorf("airgapped_http: gpg_check is true but gpg_key_url is empty")
		}
		// If username is set, password_env must also be set (we never
		// take a raw password — only the env var name).
		if strings.TrimSpace(req.AirgappedHTTP.Username) != "" &&
			strings.TrimSpace(req.AirgappedHTTP.PasswordEnv) == "" {
			return fmt.Errorf("airgapped_http: username is set but password_env is empty " +
				"(env var name to read the password from)")
		}
	case "airgapped_local":
		rpmDir := strings.TrimSpace(req.AirgappedLocal.RPMDir)
		if rpmDir == "" {
			return fmt.Errorf("airgapped_local requires rpm_dir (absolute path on every host)")
		}
		// rpm_dir lives on the cluster hosts, not on the controller —
		// we can't stat it from here. Just sanity-check it's absolute.
		if !strings.HasPrefix(rpmDir, "/") {
			return fmt.Errorf("airgapped_local rpm_dir must be an absolute path (got %q)", rpmDir)
		}
	default:
		return fmt.Errorf("source must be online, airgapped_http, or airgapped_local (got %q)", req.Source)
	}
	return nil
}

func (a *API) postWizardPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req wizardRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if err := req.validateRequest(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	yaml := wizard.Render(req.toAnswers())
	writeJSON(w, http.StatusOK, map[string]string{"yaml": yaml})
}

func (a *API) postWizardSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req wizardRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	if err := req.validateRequest(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	// Pick the target path. Filename in the request body wins; otherwise
	// fall back to the path the runner was started with.
	target := req.Filename
	if target == "" {
		target = a.Runner.ConfigPath()
	}
	if target == "" {
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": "no target path: runner has no configured cluster.yaml"})
		return
	}

	// 1. Backup existing file if present.
	backupPath := ""
	if _, err := os.Stat(target); err == nil {
		ts := time.Now().Format("20060102-150405")
		backupPath = target + ".backup-" + ts
		// os.Rename is the cheapest "backup" — no copy, just a relink.
		// On the same filesystem this is atomic and instant.
		if err := os.Rename(target, backupPath); err != nil {
			writeJSON(w, http.StatusInternalServerError,
				map[string]string{"error": fmt.Sprintf("backup failed: %v", err)})
			return
		}
	}

	// 2. Render + atomic write.
	yamlBytes := []byte(wizard.Render(req.toAnswers()))
	dir := filepath.Dir(target)
	tmp, err := os.CreateTemp(dir, ".whpg-wizard-*.yaml")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": fmt.Sprintf("create temp file: %v", err)})
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(yamlBytes); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": fmt.Sprintf("write temp file: %v", err)})
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": fmt.Sprintf("close temp file: %v", err)})
		return
	}
	// 0644 — readable by the deploy user + reviewable by anyone with
	// shell access. Matches the convention of the sample configs in
	// configs/.
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": fmt.Sprintf("chmod: %v", err)})
		return
	}
	if err := os.Rename(tmpPath, target); err != nil {
		os.Remove(tmpPath)
		writeJSON(w, http.StatusInternalServerError,
			map[string]string{"error": fmt.Sprintf("rename into place: %v", err)})
		return
	}

	resp := map[string]any{
		"ok":   true,
		"path": target,
	}
	if backupPath != "" {
		resp["backup"] = backupPath
	}
	writeJSON(w, http.StatusOK, resp)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
