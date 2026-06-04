// Package wizard implements `whpg-deploy init` — an interactive YAML
// generator. The goal is to take the most common cluster layouts (1-host
// dev, 2-host with mirrors, 3-host with HA standby) and turn three minutes
// of user prompts into a valid cluster.yaml.
//
// What it asks:
//   - Hostnames (comma-separated)
//   - Coordinator host, optional standby host
//   - Primaries per host (auto-suggests based on segment_dirs count)
//   - Whether to include PXF + S3
//   - Whether to include PGAA + Seafowl
//   - SSH user, key path
//
// What it does NOT ask (uses sensible defaults):
//   - Port bases (6000 / 7000 / 5432)
//   - Encoding (UNICODE)
//   - sysctl/limits/SELinux toggles (all on)
//   - data_dir paths (/data/coordinator, /data/primary, /data/primary_mirror)
//
// The generated YAML is written to the path given by --output (default
// cluster.yaml), with comments preserved for documentation. Existing files
// are NOT overwritten without --force.
package wizard

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Options holds the CLI flags for `init`.
type Options struct {
	OutputPath     string
	Force          bool
	NonInteractive bool // for tests; reads from stdin without re-prompting
}

// Answers is what the wizard collects. Exposed so tests can build it
// directly without going through stdin.
type Answers struct {
	Hosts            []string
	Coordinator      string
	Standby          string // empty = no standby
	SegmentDirs      []string
	MirrorDirs       []string
	EnableMirroring  bool
	SSHUser          string
	SSHKeyPath       string
	OSMajor          int
	WHPGMajor        int    // 6 or 7; 0 -> defaults to 7
	Version          string // expected WHPG version string; "" -> per-major default
	AllowRootEBS     bool
	IncludePXF       bool
	PXFMinIOEndpoint string
	PXFMinIOAccess   string
	IncludePGAA      bool
	IncludeVector    bool
	IncludePerfTest  bool

	// WEM (Enterprise Manager + Observability Collector)
	IncludeWEM       bool
	WEMPrometheusURL string // for WEM queries (http://prom:9090)
	WEMLokiURL       string // for WEM queries (http://loki:3100)

	// Prometheus server install (runs before collector/wem)
	IncludePrometheus     bool
	PrometheusVersion     string
	PrometheusInstallHost string // default: coordinator
	PrometheusPort        int    // default 9090

	// Loki server install (runs before collector/wem)
	IncludeLoki     bool
	LokiVersion     string
	LokiInstallHost string // default: coordinator
	LokiPort        int    // default 3100

	// Addons is the flat list of RPM packages installed on every host
	// during the addon_packages step. If nil, DefaultAddons() is used —
	// preserving back-compat for any caller (tests, other importers)
	// that built Answers before this field existed.
	Addons []string

	// CustomExtensions are user-supplied extensions that the wizard
	// cannot infer from the IncludeXxx booleans. Most users will leave
	// this nil; advanced users (or operators with private RPMs that
	// follow the same shape as the bundled extensions) can declare
	// arbitrary entries that are appended verbatim to the rendered
	// extensions: list.
	CustomExtensions []CustomExtension

	// Source picks where WHPG RPMs come from at deploy time:
	//   "online"          → public EDB repo via $EDB_SUBSCRIPTION_TOKEN
	//   "airgapped_http"  → internal nginx/apache mirror (base_url + GPG)
	//   "airgapped_local" → file:///<rpm_dir> on every host (USB / NFS)
	// Empty string is treated as "online" for backward compatibility.
	Source string

	// AirgappedHTTP holds the parameters used when Source is
	// "airgapped_http". Ignored otherwise. We keep all the optional
	// fields (basic auth, EPEL mirror) at the top level rather than in
	// a sub-struct because Go's zero values + omit-if-empty in Render()
	// produce a clean YAML without nullable pointers.
	AirgappedHTTP AirgappedHTTPParams

	// AirgappedLocal holds the parameters used when Source is
	// "airgapped_local". Ignored otherwise.
	AirgappedLocal AirgappedLocalParams
}

// AirgappedHTTPParams maps to edb.airgapped_http.* in cluster.yaml.
type AirgappedHTTPParams struct {
	BaseURL       string // https://repo.corp/edb-whpg7-mirror/rhel9
	GPGCheck      bool
	GPGKeyURL     string // https://repo.corp/.../RPM-GPG-KEY-EDB
	Username      string // optional HTTP basic auth user
	PasswordEnv   string // env var name (NEVER the password itself)
	EpelBaseURL   string // optional internal EPEL mirror
	EpelGPGKeyURL string
}

// AirgappedLocalParams maps to edb.airgapped_local.* in cluster.yaml.
type AirgappedLocalParams struct {
	RPMDir   string // absolute path containing RPMs + repodata/
	GPGCheck bool   // usually false for true air-gap (no signing infra)
}

// CustomExtension is a minimal user-defined entry in extensions:.
// We keep it small on purpose — full extension YAML supports many
// optional fields (java_package, pxf_init, pxf_servers, ...) but those
// are wired up by the deployer's predefined extensions. For custom
// entries we offer Name, Package, Database, plus the three most common
// flags. Anything more exotic should still be hand-edited in the YAML.
type CustomExtension struct {
	Name            string // e.g. "postgis"
	Package         string // e.g. "edb-whpg7-postgis"
	Database        string // single database; empty = gpadmin
	RequiresRestart bool
	Cascade         bool
	LibraryName     string // optional override (rarely needed)
}

// DefaultAddons returns the addon set that whpg-deploy has always
// shipped. Used when Answers.Addons is nil for backward compatibility.
// New callers (CLI wizard, UI wizard) should always set Addons
// explicitly — even if it's just to copy DefaultAddons() — so it's
// clear in the YAML what the user picked vs. what was implicit.
// DefaultAddons returns the addon set for WHPG 7 (backward-compatible
// default for callers that don't know the major). Prefer DefaultAddonsFor.
func DefaultAddons() []string {
	return DefaultAddonsFor(7)
}

// DefaultAddonsFor returns the default addon RPMs for a given WHPG major.
// The FlowServer package is version-suffixed (whpg6-flow-server /
// whpg7-flow-server per EDB docs); whpg-backup and edb-whpg-copy are not.
func DefaultAddonsFor(major int) []string {
	if major != 6 && major != 7 {
		major = 7
	}
	return []string{"whpg-backup", fmt.Sprintf("whpg%d-flow-server", major), "edb-whpg-copy"}
}

// whpgMajor returns the chosen WHPG major (6 or 7), defaulting to 7.
func (a *Answers) whpgMajor() int {
	if a.WHPGMajor == 6 || a.WHPGMajor == 7 {
		return a.WHPGMajor
	}
	return 7
}

// versionString returns the WHPG version to write into the YAML — the
// caller's explicit value, or a sensible per-major default.
func (a *Answers) versionString() string {
	if v := strings.TrimSpace(a.Version); v != "" {
		return v
	}
	if a.whpgMajor() == 6 {
		return "6.27.0"
	}
	return "7.4.0"
}

// pkgPrefix is the addon/extension RPM prefix, e.g. edb-whpg6 / edb-whpg7.
func (a *Answers) pkgPrefix() string {
	return fmt.Sprintf("edb-whpg%d", a.whpgMajor())
}

// Run is the entry point called by cmd/whpg-deploy. It reads from r,
// writes prompts to w, and on success creates the YAML at opts.OutputPath.
func Run(r io.Reader, w io.Writer, opts Options) error {
	if opts.OutputPath == "" {
		opts.OutputPath = "cluster.yaml"
	}
	if !opts.Force {
		if _, err := os.Stat(opts.OutputPath); err == nil {
			return fmt.Errorf("%s already exists (use --force to overwrite)", opts.OutputPath)
		}
	}

	a, err := ask(bufio.NewReader(r), w)
	if err != nil {
		return err
	}
	yaml := Render(a)

	if err := os.WriteFile(opts.OutputPath, []byte(yaml), 0o600); err != nil {
		return fmt.Errorf("write %s: %w", opts.OutputPath, err)
	}
	fmt.Fprintf(w, "\n✓ Wrote %s\n", opts.OutputPath)
	fmt.Fprintf(w, "Next steps:\n")
	fmt.Fprintf(w, "  1. Review the file — adjust ports / data dirs / extensions if needed\n")
	fmt.Fprintf(w, "  2. export EDB_SUBSCRIPTION_TOKEN=...\n")
	if a.IncludePXF {
		fmt.Fprintf(w, "  3. export PXF_S3_SECRET_KEY=...\n")
		fmt.Fprintf(w, "  4. ./whpg-deploy --config %s preflight\n", opts.OutputPath)
		fmt.Fprintf(w, "  5. If preflight passes: ./whpg-deploy --config %s all\n", opts.OutputPath)
	} else {
		fmt.Fprintf(w, "  3. ./whpg-deploy --config %s preflight\n", opts.OutputPath)
		fmt.Fprintf(w, "  4. If preflight passes: ./whpg-deploy --config %s all\n", opts.OutputPath)
	}
	return nil
}

// ask runs the interactive prompts. Each prompt has a default shown in [brackets].
func ask(r *bufio.Reader, w io.Writer) (*Answers, error) {
	a := &Answers{}

	fmt.Fprintln(w, "whpg-deploy init — generates cluster.yaml from your answers")
	fmt.Fprintln(w, "Press Enter to accept the [default]. Ctrl-C to abort.")
	fmt.Fprintln(w, "")

	// Hosts
	hostsRaw := prompt(r, w, "Comma-separated cluster hostnames (e.g. node1,node2,node3)", "")
	if hostsRaw == "" {
		return nil, fmt.Errorf("at least one hostname is required")
	}
	for _, h := range strings.Split(hostsRaw, ",") {
		h = strings.TrimSpace(h)
		if h != "" {
			a.Hosts = append(a.Hosts, h)
		}
	}
	if len(a.Hosts) == 0 {
		return nil, fmt.Errorf("hostname list is empty after parsing")
	}

	// Coordinator
	a.Coordinator = prompt(r, w, "Coordinator host", a.Hosts[0])

	// Standby
	if len(a.Hosts) >= 2 {
		standbyDefault := ""
		if len(a.Hosts) >= 2 {
			standbyDefault = a.Hosts[1]
		}
		s := prompt(r, w, "Standby coordinator host (empty = no standby)", standbyDefault)
		s = strings.TrimSpace(s)
		if s != "" && s != "none" && s != "no" {
			a.Standby = s
		}
	}

	// Mirroring
	a.EnableMirroring = promptYN(r, w, "Enable mirroring (recommended for 2+ hosts)", len(a.Hosts) >= 2)

	// Primaries per host
	nPrim := promptInt(r, w, "Primaries per host", 2)
	for i := 0; i < nPrim; i++ {
		dir := "/data/primary"
		if i > 0 {
			dir = fmt.Sprintf("/data/primary%d", i)
		}
		a.SegmentDirs = append(a.SegmentDirs, dir)
		if a.EnableMirroring {
			mdir := "/data/primary_mirror"
			if i > 0 {
				mdir = fmt.Sprintf("/data/primary_mirror%d", i)
			}
			a.MirrorDirs = append(a.MirrorDirs, mdir)
		}
	}

	// SSH
	a.SSHUser = prompt(r, w, "SSH user the deployer connects as", "root")
	a.SSHKeyPath = prompt(r, w, "SSH private key path", "/root/.ssh/whpg_bootstrap")

	// OS + product version
	a.WHPGMajor = promptInt(r, w, "WarehousePG major version (6 or 7)", 7)
	if a.WHPGMajor == 6 {
		a.OSMajor = promptInt(r, w, "RHEL/Rocky/Oracle Linux major version (7 or 8 for WHPG 6)", 7)
	} else {
		a.OSMajor = promptInt(r, w, "RHEL/Rocky/Oracle Linux major version (8 or 9 for WHPG 7)", 9)
	}

	// Filesystem
	a.AllowRootEBS = promptYN(r, w, "Allow data dirs on root filesystem (test/dev only)", true)

	// Extensions
	fmt.Fprintln(w, "")
	fmt.Fprintln(w, "Optional extensions:")
	a.IncludeVector = promptYN(r, w, "  Install pgvector + vchord (vector search)", true)
	a.IncludePGAA = promptYN(r, w, "  Install pgaa + Seafowl (analytics accelerator)", false)
	a.IncludePXF = promptYN(r, w, "  Install PXF + S3 / MinIO data lake access", false)

	if a.IncludePXF {
		a.PXFMinIOEndpoint = prompt(r, w, "    MinIO/S3 endpoint URL", "http://localhost:9000")
		a.PXFMinIOAccess = prompt(r, w, "    S3 access key", "minioadmin")
		fmt.Fprintln(w, "    NOTE: the secret key is read from $PXF_S3_SECRET_KEY at deploy time")
		fmt.Fprintln(w, "          (set in .env or via `export PXF_S3_SECRET_KEY=...`)")
	}

	a.IncludePerfTest = promptYN(r, w, "  Run gpcheckperf benchmarks at the end of deploy", true)

	a.IncludeWEM = promptYN(r, w, "  Install WEM (Enterprise Manager + Observability Collector)", false)
	if a.IncludeWEM {
		a.IncludePrometheus = promptYN(r, w, "    Also install a Prometheus server (metrics backend, runs before collector/wem)", true)
		if a.IncludePrometheus {
			a.PrometheusInstallHost = prompt(r, w, "    Prometheus install host (blank = coordinator)", "")
			a.PrometheusPort = promptInt(r, w, "    Prometheus listen port", 9090)
		}
		// Loki — the collector's deploy-observability tool REQUIRES a reachable
		// Loki, so offer to install one too (mirrors Prometheus).
		a.IncludeLoki = promptYN(r, w, "    Also install a Loki server (log backend, REQUIRED by the collector unless you have one)", true)
		if a.IncludeLoki {
			a.LokiInstallHost = prompt(r, w, "    Loki install host (blank = coordinator)", "")
			a.LokiPort = promptInt(r, w, "    Loki listen port", 3100)
		}
		// Default the WEM query URLs at whatever we're installing; the deployer
		// also auto-wires these if left blank.
		promHost := a.PrometheusInstallHost
		if promHost == "" {
			promHost = a.Coordinator
		}
		lokiHost := a.LokiInstallHost
		if lokiHost == "" {
			lokiHost = a.Coordinator
		}
		defProm := "http://prometheus.example.com:9090"
		if a.IncludePrometheus {
			defProm = fmt.Sprintf("http://%s:%d", promHost, a.PrometheusPort)
		}
		defLoki := "http://loki.example.com:3100"
		if a.IncludeLoki {
			defLoki = fmt.Sprintf("http://%s:%d", lokiHost, a.LokiPort)
		}
		if !a.IncludePrometheus || !a.IncludeLoki {
			fmt.Fprintln(w, "    NOTE: WEM requires Prometheus + Loki reachable from every host; anything not installed here must already exist.")
		}
		a.WEMPrometheusURL = prompt(r, w, "    Prometheus query URL", defProm)
		a.WEMLokiURL = prompt(r, w, "    Loki query URL", defLoki)
		fmt.Fprintln(w, "    NOTE: WHPG_USER_PASSWORD is read from .env at deploy time.")
		fmt.Fprintln(w, "    NOTE: WEM admin password is auto-generated unless WEM_ADMIN_PASSWORD is set in .env.")
	}

	// CLI wizard always selects the default addon set. Picking individual
	// addons is left to the UI wizard (web form) and to manual editing
	// of the generated YAML — exposing 3+ y/n prompts here would clutter
	// the CLI flow without helping the typical user.
	a.Addons = DefaultAddonsFor(a.whpgMajor())

	// CLI wizard defaults to online mode. Air-gapped setups have enough
	// moving parts (mirror URL, GPG keys, basic auth, optional EPEL
	// mirror) that the UI form is a much better experience than a stack
	// of prompts. CLI users who want air-gap can edit the generated YAML
	// or run the wizard via the UI.
	a.Source = "online"

	return a, nil
}

// prompt reads a single line, trims it, returns dflt if empty.
func prompt(r *bufio.Reader, w io.Writer, label, dflt string) string {
	if dflt != "" {
		fmt.Fprintf(w, "%s [%s]: ", label, dflt)
	} else {
		fmt.Fprintf(w, "%s: ", label)
	}
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return dflt
	}
	return line
}

func promptInt(r *bufio.Reader, w io.Writer, label string, dflt int) int {
	for {
		s := prompt(r, w, label, strconv.Itoa(dflt))
		n, err := strconv.Atoi(s)
		if err != nil {
			fmt.Fprintln(w, "  invalid number, try again")
			continue
		}
		return n
	}
}

func promptYN(r *bufio.Reader, w io.Writer, label string, dflt bool) bool {
	d := "y"
	if !dflt {
		d = "n"
	}
	for {
		s := strings.ToLower(prompt(r, w, label+" (y/n)", d))
		switch s {
		case "y", "yes":
			return true
		case "n", "no":
			return false
		default:
			fmt.Fprintln(w, "  please answer y or n")
		}
	}
}

// Render generates a fully-commented YAML file from collected answers.
// Public so the UI server can reuse it for the wizard tab without
// duplicating the YAML templating logic.
//
// We aim for "look at it once and understand every field" rather than
// minimalism — most users will edit the generated file rather than re-run
// the wizard, so leaving comments in is more valuable than terseness.
func Render(a *Answers) string {
	var sb strings.Builder

	// ─── Header ──────────────────────────────────────────────────────────
	sb.WriteString("# whpg-deploy cluster configuration\n")
	sb.WriteString("# Generated by `whpg-deploy init` — review before running.\n")
	sb.WriteString("#\n")
	sb.WriteString("# Required env vars (set in .env or your shell):\n")
	sb.WriteString("#   EDB_SUBSCRIPTION_TOKEN  authenticates to EDB private dnf repos\n")
	if a.IncludePXF {
		sb.WriteString("#   PXF_S3_SECRET_KEY       S3 secret for the MinIO server below\n")
	}
	sb.WriteString("#\n")
	sb.WriteString("# Run:\n")
	sb.WriteString("#   ./whpg-deploy validate                # check this file is well-formed\n")
	sb.WriteString("#   ./whpg-deploy preflight                # check hosts are reachable\n")
	sb.WriteString("#   ./whpg-deploy all                      # run the full pipeline\n")
	sb.WriteString("\n")

	// ─── Cluster identity ────────────────────────────────────────────────
	fmt.Fprintf(&sb, "version: %q            # WarehousePG version expected on hosts\n", a.versionString())
	sb.WriteString("admin_user: gpadmin\n")
	sb.WriteString(`admin_password: "admin"     # CHANGE before production` + "\n\n")

	// ─── Topology ────────────────────────────────────────────────────────
	sb.WriteString("# ─── Topology ──────────────────────────────────────────────────────\n")
	fmt.Fprintf(&sb, "coordinator:\n  hostname: %s\n  address: %s\n\n", a.Coordinator, a.Coordinator)
	if a.Standby != "" {
		sb.WriteString("# Standby coordinator (recommended for HA — automatic failover with gpactivatestandby)\n")
		fmt.Fprintf(&sb, "standby:\n  hostname: %s\n  address: %s\n\n", a.Standby, a.Standby)
	} else {
		sb.WriteString("# No standby coordinator declared — single point of failure.\n")
		sb.WriteString("# To add one later, define `standby:` and run `./whpg-deploy initdb`.\n\n")
	}
	sb.WriteString("# Every host listed here gets primary + (if mirroring) mirror segments.\n")
	sb.WriteString("# Any host can also serve as coordinator and/or standby above.\n")
	sb.WriteString("segments:\n")
	for _, h := range a.Hosts {
		fmt.Fprintf(&sb, "  - hostname: %s\n    address: %s\n", h, h)
	}
	sb.WriteString("\n")

	// ─── SSH ─────────────────────────────────────────────────────────────
	sb.WriteString("# ─── SSH (deployer → hosts) ────────────────────────────────────────\n")
	sb.WriteString("# The deployer SSHes here as `user` with `private_key_path`.\n")
	sb.WriteString("# n-to-n keys for gpadmin (cluster internal traffic) are set up by the\n")
	sb.WriteString("# `ssh-keys` step — not by these settings.\n")
	fmt.Fprintf(&sb, "ssh:\n  user: %s\n  private_key_path: %s\n  port: 22\n\n", a.SSHUser, a.SSHKeyPath)

	// ─── EDB ─────────────────────────────────────────────────────────────
	// Three modes — see configs/cluster_*.yaml for live samples and
	// scripts/airgapped/README.md for the operator workflow:
	//   online          → public EDB repo via $EDB_SUBSCRIPTION_TOKEN
	//   airgapped_http  → internal nginx/apache mirror (base_url + GPG)
	//   airgapped_local → file:///<rpm_dir> on every host
	//
	// Empty Source defaults to online for backward compatibility with
	// callers that were built before the field existed.
	source := a.Source
	if source == "" {
		source = "online"
	}
	switch source {
	case "online":
		sb.WriteString("# ─── EDB subscription ──────────────────────────────────────────────\n")
		sb.WriteString("# subscription_token is empty here — the deployer reads it from\n")
		sb.WriteString("# $EDB_SUBSCRIPTION_TOKEN at runtime so it never lives in the YAML.\n")
		sb.WriteString("# For air-gapped deployments, set source: airgapped_http or\n")
		sb.WriteString("# airgapped_local instead — see configs/cluster.example.yaml +\n")
		sb.WriteString("# scripts/airgapped/README.md for the full setup.\n")
		fmt.Fprintf(&sb, "edb:\n  source: online\n  subscription_token: \"\"\n  os_major: %d\n\n", a.OSMajor)

	case "airgapped_http":
		sb.WriteString("# ─── EDB (air-gapped HTTP mirror) ──────────────────────────────────\n")
		sb.WriteString("# RPMs are pulled from an internal mirror — no public-internet\n")
		sb.WriteString("# traffic. Build the mirror tree once with scripts/airgapped/\n")
		sb.WriteString("# build-mirror.sh, then rsync to your nginx server.\n")
		sb.WriteString("edb:\n")
		sb.WriteString("  source: airgapped_http\n")
		fmt.Fprintf(&sb, "  os_major: %d\n", a.OSMajor)
		sb.WriteString("  airgapped_http:\n")
		baseURL := a.AirgappedHTTP.BaseURL
		if baseURL == "" {
			baseURL = "https://repo.internal.corp/edb-whpg7-mirror/rhel9"
		}
		fmt.Fprintf(&sb, "    base_url: %q\n", baseURL)
		fmt.Fprintf(&sb, "    gpg_check: %t\n", a.AirgappedHTTP.GPGCheck)
		if a.AirgappedHTTP.GPGKeyURL != "" {
			fmt.Fprintf(&sb, "    gpg_key_url: %q\n", a.AirgappedHTTP.GPGKeyURL)
		} else {
			sb.WriteString("    # gpg_key_url: \"https://repo.internal.corp/.../RPM-GPG-KEY-EDB\"\n")
		}
		if a.AirgappedHTTP.Username != "" {
			fmt.Fprintf(&sb, "    username: %q\n", a.AirgappedHTTP.Username)
			pwEnv := a.AirgappedHTTP.PasswordEnv
			if pwEnv == "" {
				pwEnv = "INTERNAL_REPO_PASSWORD"
			}
			fmt.Fprintf(&sb, "    password_env: %q   # password read from this env var, never YAML\n", pwEnv)
		} else {
			sb.WriteString("    # username: \"deploy\"\n")
			sb.WriteString("    # password_env: \"INTERNAL_REPO_PASSWORD\"\n")
		}
		if a.AirgappedHTTP.EpelBaseURL != "" {
			fmt.Fprintf(&sb, "    epel_base_url: %q\n", a.AirgappedHTTP.EpelBaseURL)
			if a.AirgappedHTTP.EpelGPGKeyURL != "" {
				fmt.Fprintf(&sb, "    epel_gpg_key_url: %q\n", a.AirgappedHTTP.EpelGPGKeyURL)
			}
		} else {
			sb.WriteString("    # epel_base_url: \"https://repo.internal.corp/epel/9\"\n")
			sb.WriteString("    # epel_gpg_key_url: \"https://repo.internal.corp/epel/RPM-GPG-KEY-EPEL-9\"\n")
		}
		sb.WriteString("\n")

	case "airgapped_local":
		sb.WriteString("# ─── EDB (air-gapped local file:// repo) ───────────────────────────\n")
		sb.WriteString("# Zero outbound traffic at deploy time. Operator builds a bundle\n")
		sb.WriteString("# with scripts/airgapped/download-airgapped-rpms.sh, distributes\n")
		sb.WriteString("# it to every host, and points rpm_dir at the on-disk path.\n")
		sb.WriteString("edb:\n")
		sb.WriteString("  source: airgapped_local\n")
		fmt.Fprintf(&sb, "  os_major: %d\n", a.OSMajor)
		sb.WriteString("  airgapped_local:\n")
		rpmDir := a.AirgappedLocal.RPMDir
		if rpmDir == "" {
			rpmDir = "/var/local/whpg-rpms"
		}
		fmt.Fprintf(&sb, "    rpm_dir: %s\n", rpmDir)
		fmt.Fprintf(&sb, "    gpg_check: %t\n", a.AirgappedLocal.GPGCheck)
		sb.WriteString("\n")

	default:
		// Should never happen — server-side validation rejects unknown
		// sources before we get here. Fall through to online with a
		// hint comment so the YAML is still valid.
		fmt.Fprintf(&sb, "# WARNING: unknown source %q — falling back to online\n", source)
		fmt.Fprintf(&sb, "edb:\n  source: online\n  subscription_token: \"\"\n  os_major: %d\n\n", a.OSMajor)
	}

	// ─── OS ──────────────────────────────────────────────────────────────
	sb.WriteString("# ─── OS preparation ────────────────────────────────────────────────\n")
	sb.WriteString("# These toggles run inside step 2 (osprep). All four are recommended.\n")
	sb.WriteString("os:\n")
	sb.WriteString("  disable_selinux: true        # set to permissive — required by WHPG\n")
	sb.WriteString("  disable_firewalld: true      # WHPG inter-segment ports are wide; manage upstream\n")
	sb.WriteString("  apply_sysctl: true           # vm/kernel/net params per EDB recommendations\n")
	sb.WriteString("  apply_limits: true           # /etc/security/limits.d/99-whpg.conf\n")
	sb.WriteString("  reboot_after_osprep: false   # set true if you suspect existing kernel tuning\n\n")

	// ─── Data dirs ───────────────────────────────────────────────────────
	sb.WriteString("# ─── Data directories ──────────────────────────────────────────────\n")
	sb.WriteString("# Coordinator stores the master postgres instance here.\n")
	sb.WriteString("# segment_dirs holds primary segments; mirror_dirs holds mirrors.\n")
	sb.WriteString("# len(segment_dirs) determines how many primaries per host.\n")
	sb.WriteString("data_dirs:\n  coordinator_dir: /data/coordinator\n  segment_dirs:\n")
	for _, d := range a.SegmentDirs {
		fmt.Fprintf(&sb, "    - %s\n", d)
	}
	if len(a.MirrorDirs) > 0 {
		sb.WriteString("  mirror_dirs:\n")
		for _, d := range a.MirrorDirs {
			fmt.Fprintf(&sb, "    - %s\n", d)
		}
	}
	sb.WriteString("\n")

	// ─── initdb ──────────────────────────────────────────────────────────
	sb.WriteString("# ─── gpinitsystem ──────────────────────────────────────────────────\n")
	sb.WriteString("# primaries_per_host is auto-derived from len(segment_dirs) above.\n")
	sb.WriteString("initdb:\n  db_name: gpadmin\n")
	fmt.Fprintf(&sb, "  enable_mirroring: %v\n", a.EnableMirroring)
	sb.WriteString("  primary_port_base: 6000\n")
	sb.WriteString("  mirror_port_base: 7000\n")
	sb.WriteString("  coordinator_port: 5432\n")
	sb.WriteString("  encoding: UNICODE\n")
	if a.AllowRootEBS {
		sb.WriteString("  allow_root_ebs_test: true   # ⚠ test/dev only — data dirs on /\n")
	}
	sb.WriteString("  force_reinit: true            # set false once cluster is stable\n\n")

	// ─── Addon packages ──────────────────────────────────────────────────
	// Pulled from a.Addons. If nil (e.g. a caller built Answers manually
	// before this field existed), fall back to the historical default.
	addons := a.Addons
	if addons == nil {
		addons = DefaultAddons()
	}
	if len(addons) > 0 {
		sb.WriteString("# ─── Addon packages (installed on every host) ──────────────────────\n")
		sb.WriteString("addon_packages:\n")
		for _, p := range addons {
			fmt.Fprintf(&sb, "  - %s\n", p)
		}
		sb.WriteString("\n")
	}

	// ─── Extensions ──────────────────────────────────────────────────────
	if a.IncludeVector || a.IncludePGAA || a.IncludePXF || len(a.CustomExtensions) > 0 {
		sb.WriteString("# ─── Extensions ────────────────────────────────────────────────────\n")
		sb.WriteString("# Each entry runs dnf install on every host, then CREATE EXTENSION on\n")
		sb.WriteString("# the listed databases. requires_restart=true wires it into\n")
		sb.WriteString("# shared_preload_libraries with a rolling restart.\n")
		sb.WriteString("extensions:\n")

		if a.IncludeVector {
			fmt.Fprintf(&sb, `  - name: vector
    package: %[1]s-pgvector
    databases: [gpadmin]

  - name: vchord
    package: %[1]s-vectorchord
    databases: [gpadmin]
    requires_restart: true       # vchord needs shared_preload_libraries

  - name: pgaudit
    package: %[1]s-pgaudit
    databases: [gpadmin]
    requires_restart: true

`, a.pkgPrefix())
		}
		if a.IncludePGAA {
			fmt.Fprintf(&sb, `  # pgaa = analytics accelerator. Installs pgaa AND pgfs in one go,
  # plus the seafowl systemd service that backs pgfs queries.
  - name: pgaa
    package: %s-pgaa
    databases: [gpadmin]
    requires_restart: true
    library_name: pgaa,pgfs       # both libraries on shared_preload_libraries
    cascade: true                 # CREATE EXTENSION ... CASCADE
    systemd_service: seafowl

`, a.pkgPrefix())
		}
		if a.IncludePXF {
			fmt.Fprintf(&sb, `  # PXF = parallel external table framework. Talks S3 / HDFS / JDBC.
  # Each entry under pxf_servers renders to
  # $PXF_BASE/servers/<name>/s3-site.xml and is selectable from SQL via
  # &SERVER=<name> in the LOCATION URL.
  - name: pxf
    package: %[1]s-pxf
    databases: [gpadmin]
    java_package: java-17-openjdk-headless    # PXF 8 requires Java 17 or 21
    pxf_init: true
    pxf_base: /usr/local/pxf-base
    pxf_servers:
      - name: minio
        endpoint: %q
        access_key: %q
        secret_key_env: PXF_S3_SECRET_KEY     # secret read from this env var
        path_style_access: true               # required for MinIO; false for AWS S3
`, a.pkgPrefix(), a.PXFMinIOEndpoint, a.PXFMinIOAccess)
		}

		// User-supplied entries. Rendered last so they don't interleave
		// with the well-known ones (vector, pgaa, pxf), which makes
		// reviewing the YAML easier.
		for _, ce := range a.CustomExtensions {
			db := ce.Database
			if db == "" {
				db = "gpadmin"
			}
			fmt.Fprintf(&sb, "  - name: %s\n", ce.Name)
			fmt.Fprintf(&sb, "    package: %s\n", ce.Package)
			fmt.Fprintf(&sb, "    databases: [%s]\n", db)
			if ce.RequiresRestart {
				sb.WriteString("    requires_restart: true\n")
			}
			if ce.Cascade {
				sb.WriteString("    cascade: true\n")
			}
			if ce.LibraryName != "" {
				fmt.Fprintf(&sb, "    library_name: %s\n", ce.LibraryName)
			}
			sb.WriteString("\n")
		}
	}

	// ─── Perftest ────────────────────────────────────────────────────────
	if a.IncludePerfTest {
		sb.WriteString("\n# ─── Performance test (gpcheckperf) ────────────────────────────────\n")
		sb.WriteString("# Runs after smoketest. Use larger test_size_mb for realistic numbers.\n")
		sb.WriteString("perftest:\n")
		sb.WriteString("  enabled: true\n")
		sb.WriteString("  disk_test: true\n")
		sb.WriteString("  network_test: true\n")
		sb.WriteString("  test_size_mb: 1024              # 1 GiB per host; quick check use 256\n")
		sb.WriteString("  net_rounds: 1\n")
	}

	// ─── Prometheus ──────────────────────────────────────────────────────
	if a.IncludePrometheus {
		port := a.PrometheusPort
		if port == 0 {
			port = 9090
		}
		ver := a.PrometheusVersion
		if ver == "" {
			ver = "2.55.1"
		}
		sb.WriteString("\n# ─── Prometheus (installed before collector/wem) ───────────────────\n")
		sb.WriteString("# Stands up a Prometheus server with the remote-write receiver enabled,\n")
		sb.WriteString("# so the observability collector has a metrics backend and WEM has\n")
		sb.WriteString("# something to query. For air-gapped hosts set tarball_path to a\n")
		sb.WriteString("# pre-staged prometheus-<ver>.linux-<arch>.tar.gz on the install host.\n")
		sb.WriteString("prometheus:\n")
		sb.WriteString("  enabled: true\n")
		fmt.Fprintf(&sb, "  version: %q\n", ver)
		if a.PrometheusInstallHost != "" {
			fmt.Fprintf(&sb, "  install_host: %q\n", a.PrometheusInstallHost)
		} else {
			sb.WriteString("  # install_host: <addr>   # default: coordinator\n")
		}
		fmt.Fprintf(&sb, "  listen_port: %d\n", port)
		sb.WriteString("  retention_time: 15d\n")
		sb.WriteString("  enable_remote_write_receiver: true\n")
		sb.WriteString("  # tarball_path: /var/local/prometheus-2.55.1.linux-amd64.tar.gz  # air-gapped\n")
	}

	// ─── Loki ────────────────────────────────────────────────────────────
	if a.IncludeLoki {
		port := a.LokiPort
		if port == 0 {
			port = 3100
		}
		sb.WriteString("\n# ─── Loki (installed before collector/wem) ─────────────────────────\n")
		sb.WriteString("# The collector's deploy-observability tool will NOT configure alloy\n")
		sb.WriteString("# unless a Loki endpoint is reachable, so this stands one up. For\n")
		sb.WriteString("# air-gapped hosts set zip_path to a pre-staged loki-linux-<arch>.zip.\n")
		sb.WriteString("loki:\n")
		sb.WriteString("  enabled: true\n")
		sb.WriteString("  version: \"latest\"\n")
		if a.LokiInstallHost != "" {
			fmt.Fprintf(&sb, "  install_host: %q\n", a.LokiInstallHost)
		} else {
			sb.WriteString("  # install_host: <addr>   # default: coordinator\n")
		}
		fmt.Fprintf(&sb, "  listen_port: %d\n", port)
		sb.WriteString("  data_dir: /var/lib/loki\n")
		sb.WriteString("  # zip_path: /var/local/loki-linux-amd64.zip  # air-gapped\n")
	}

	// ─── WEM ─────────────────────────────────────────────────────────────
	if a.IncludeWEM {
		// Derive the remote_write + push endpoints by appending the standard
		// path suffixes to the query URLs the user gave us. Most prod stacks
		// have query and write on the same host:port, just different paths.
		promRW := a.WEMPrometheusURL + "/api/v1/write"
		lokiPush := a.WEMLokiURL + "/loki/api/v1/push"
		// Alertmanager defaults: same host as Prometheus on port 9093.
		// We don't try to derive — leave a placeholder for the user to edit.
		sb.WriteString("\n# ─── WEM (Enterprise Manager + Observability Collector) ────────────\n")
		sb.WriteString("# Two pipeline steps consume this:\n")
		sb.WriteString("#   collector — runs alloy on every host, pushes metrics + logs\n")
		sb.WriteString("#   wem       — runs the web portal on the coordinator (port 8080)\n")
		sb.WriteString("#\n")
		sb.WriteString("# Required env vars at deploy time (set them in .env):\n")
		sb.WriteString("#   WHPG_USER_PASSWORD     password for the WEM-on-WHPG superuser\n")
		sb.WriteString("#   WEM_ADMIN_PASSWORD     (optional) admin login for the WEM portal —\n")
		sb.WriteString("#                          auto-generated if not set\n")
		sb.WriteString("#   ANTHROPIC_API_KEY      (optional) enables the AI Assistant\n")
		sb.WriteString("wem:\n")
		sb.WriteString("  enabled: true\n")
		sb.WriteString("  port: 8080                                # WEM web portal listen port\n")
		sb.WriteString("\n")
		sb.WriteString("  # Query URLs — used by WEM to read metrics + logs\n")
		fmt.Fprintf(&sb, "  prometheus_url: %q\n", a.WEMPrometheusURL)
		fmt.Fprintf(&sb, "  loki_url: %q\n", a.WEMLokiURL)
		sb.WriteString("\n")
		sb.WriteString("  # Push URLs — used by the Collector to write metrics + logs\n")
		fmt.Fprintf(&sb, "  prometheus_remote_write_url: %q\n", promRW)
		fmt.Fprintf(&sb, "  loki_endpoint: %q\n", lokiPush)
		sb.WriteString("\n")
		sb.WriteString("  # Alertmanager (optional)\n")
		fmt.Fprintf(&sb, "  alertmanager_url: %q   # leave empty to disable centralized alerting\n", a.WEMPrometheusURL+":9093")
		sb.WriteString("\n")
		sb.WriteString("  # Cookie security — set to false when fronted with HTTPS\n")
		sb.WriteString("  insecure_cookies: true\n")
	}

	return sb.String()
}
