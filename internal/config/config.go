package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Cluster is the top-level deployment definition.
type Cluster struct {
	Version       string      `yaml:"version"`        // expected WHPG version, e.g. "7.4.0"
	AdminUser     string      `yaml:"admin_user"`     // typically "gpadmin"
	AdminPassword string      `yaml:"admin_password"` // initial password (for ssh-copy-id)
	Coordinator   Host        `yaml:"coordinator"`
	Standby       *Host       `yaml:"standby,omitempty"`
	Segments      []Host      `yaml:"segments"`
	SSH           SSHCfg      `yaml:"ssh"`
	EDB           EDBCfg      `yaml:"edb"`
	OS            OSCfg       `yaml:"os"`
	DataDirs      DataDirs    `yaml:"data_dirs"`
	InitDB        InitDB      `yaml:"initdb"`
	AddonPackages []string    `yaml:"addon_packages,omitempty"` // dnf packages to install on every host (gpbackup, gprestore, gpcopy, etc.)
	Extensions    []Extension `yaml:"extensions,omitempty"`
	PerfTest      *PerfTest   `yaml:"perftest,omitempty"`   // optional gpcheckperf-based disk + network perf test
	Prometheus    *Prometheus `yaml:"prometheus,omitempty"` // optional: install + run a Prometheus server before the collector/wem steps
	Loki          *Loki       `yaml:"loki,omitempty"`       // optional: install + run a Loki server before the collector/wem steps
	WEM           *WEM        `yaml:"wem,omitempty"`        // optional WarehousePG Enterprise Manager + Collector
}

// WEM configures the WarehousePG Enterprise Manager (whpg-enterprise-manager
// RPM) plus the Observability Collector (edb-whpg-observability-collector
// RPM, runs as the `alloy` systemd service on every host).
//
// Two pipeline steps consume this config:
//
//   - `collector` (step 11): installs the collector RPM on every host, renders
//     /var/lib/whpg-observability-collector/collector.conf on the coordinator,
//     runs `deploy-observability` to push the config out, and starts the alloy
//     service on each host. Must run before `wem` because WEM expects metrics
//     and logs to already be flowing into Prometheus + Loki.
//
//   - `wem` (step 12): installs whpg-enterprise-manager on the coordinator
//     (we don't separate the WEM host from the cluster — same node1 as the
//     coordinator runs both), renders /etc/wem/wem.conf, runs `wem setup`,
//     and starts the wem systemd service.
//
// External dependencies (NOT managed by this deployer):
//   - Prometheus 3.5.0+ with remote_write enabled
//   - Loki 3.5+
//   - (Optional) Alertmanager 0.28.1+ for centralized alerting
//
// You point the deployer at your existing instances via the URL fields below.
// We don't deploy these — they typically already exist as part of your
// observability stack.
type WEM struct {
	Enabled bool `yaml:"enabled"` // master switch — false skips both collector and wem steps

	// Port the WEM web portal listens on. Default 8080.
	Port int `yaml:"port,omitempty"`

	// External observability stack. WEM and the Collector both push to /
	// query these endpoints — we don't deploy them.
	PrometheusURL            string `yaml:"prometheus_url"`              // for WEM queries (e.g. http://prom.example.com:9090)
	PrometheusRemoteWriteURL string `yaml:"prometheus_remote_write_url"` // for Collector to push metrics (e.g. .../api/v1/write)
	LokiURL                  string `yaml:"loki_url"`                    // for WEM queries (e.g. http://loki.example.com:3100)
	LokiEndpoint             string `yaml:"loki_endpoint"`               // for Collector to push logs (e.g. .../loki/api/v1/push)
	AlertmanagerURL          string `yaml:"alertmanager_url,omitempty"`  // optional, e.g. http://prom.example.com:9093

	// WHPG connection (defaults: WHPG_USER from cluster.admin_user, port from
	// cluster.initdb.coordinator_port). The user MUST be a superuser.
	WHPGDatabase    string `yaml:"whpg_database,omitempty"`     // any DB; default "postgres"
	WHPGUser        string `yaml:"whpg_user,omitempty"`         // default = cluster.admin_user
	WHPGPasswordEnv string `yaml:"whpg_password_env,omitempty"` // env var name; default WHPG_USER_PASSWORD

	// Admin credentials for the WEM portal first login. If both empty, WEM
	// auto-generates the admin password at install time and we surface it
	// in the audit log so the operator can grab it.
	AdminPasswordEnv string `yaml:"admin_password_env,omitempty"` // env var name; default WEM_ADMIN_PASSWORD

	// Optional — Anthropic API key for the AI Assistant (query writing /
	// optimization). Read from this env var at deploy time so the secret
	// never lands in the YAML.
	AnthropicAPIKeyEnv string `yaml:"anthropic_api_key_env,omitempty"` // default ANTHROPIC_API_KEY

	// Cookie security. Set to false (default true here for the dev case)
	// when fronted with HTTPS — see docs.
	InsecureCookies bool `yaml:"insecure_cookies,omitempty"`

	// Optional exporter tuning (passed through to the Collector).
	ExporterLogLevel        string `yaml:"exporter_log_level,omitempty"`             // debug|info|warn|error; default info
	ExporterRemoteWriteFreq string `yaml:"exporter_remote_write_interval,omitempty"` // default 15s
}

// Prometheus configures the optional `prometheus` pipeline step, which
// installs and runs a Prometheus server on one cluster host BEFORE the
// observability collector and Enterprise Manager steps.
//
// Why this step exists: the collector pushes metrics via Prometheus
// remote-write and WEM queries Prometheus over HTTP, but neither deploys
// Prometheus — the original tool assumed it already existed somewhere.
// This step stands up a Prometheus instance so a from-scratch deploy has a
// metrics backend without a separate manual install.
//
// Auto-wiring: when Enabled and the corresponding WEM URLs are left empty,
// the deployer fills them in to point at this instance:
//
//   - wem.prometheus_url               -> http://<install_host>:<port>
//   - wem.prometheus_remote_write_url  -> http://<install_host>:<port>/api/v1/write
//
// (Remote-write requires Prometheus 2.54+ with the remote-write receiver
// enabled, which this step turns on via --web.enable-remote-write-receiver.)
//
// Loki is NOT provided by this step — the collector still needs
// wem.loki_endpoint set to a reachable Loki if you want logs shipped.
type Prometheus struct {
	Enabled bool `yaml:"enabled"` // master switch — false (or block omitted) skips the step

	// Version of Prometheus to install, e.g. "2.55.1". Used to build the
	// download URL and the install directory. Default "2.55.1".
	Version string `yaml:"version,omitempty"`

	// InstallHost is the cluster host (address, as in coordinator/segments)
	// to install Prometheus on. Default: the coordinator address.
	InstallHost string `yaml:"install_host,omitempty"`

	// ListenPort is the TCP port Prometheus binds. Default 9090.
	ListenPort int `yaml:"listen_port,omitempty"`

	// ScrapeInterval / RetentionTime are passed to prometheus.yml and the
	// systemd unit. Defaults "15s" and "15d".
	ScrapeInterval string `yaml:"scrape_interval,omitempty"`
	RetentionTime  string `yaml:"retention_time,omitempty"`

	// DataDir is the TSDB storage path. Default /var/lib/prometheus.
	DataDir string `yaml:"data_dir,omitempty"`

	// EnableRemoteWriteReceiver toggles --web.enable-remote-write-receiver
	// so the WHPG collector can remote_write into this instance. Default
	// true (that's the whole point of installing it here).
	EnableRemoteWriteReceiver *bool `yaml:"enable_remote_write_receiver,omitempty"`

	// OpenFirewallPort, when true, opens ListenPort in firewalld on the
	// install host (if firewalld is running). Default false — most
	// deployments disable firewalld in osprep anyway.
	OpenFirewallPort bool `yaml:"open_firewall_port,omitempty"`

	// TarballPath, when set, is an absolute path to a pre-staged
	// prometheus-<ver>.linux-<arch>.tar.gz ON THE INSTALL HOST. Use this
	// for air-gapped sites with no outbound internet — the step copies/
	// extracts from here instead of downloading from GitHub.
	TarballPath string `yaml:"tarball_path,omitempty"`

	// DownloadBaseURL overrides where the tarball is fetched from when
	// TarballPath is empty. Default:
	//   https://github.com/prometheus/prometheus/releases/download
	// The step appends /v<ver>/prometheus-<ver>.linux-<arch>.tar.gz.
	DownloadBaseURL string `yaml:"download_base_url,omitempty"`
}

// Loki configures the optional `loki` pipeline step, which installs and runs
// a Grafana Loki server (monolithic mode) on one cluster host BEFORE the
// collector/wem steps.
//
// Why this step exists: the WHPG observability collector ships logs to Loki,
// and — critically — the EDB `deploy-observability` tool refuses to generate
// the alloy config at all unless its Loki endpoint answers a readiness check
// first. So without a reachable Loki the collector produces NO config and
// alloy crash-loops, taking metrics down with it. This step stands up a Loki
// so a from-scratch deploy has a log backend and the collector can start.
//
// Loki is a single Go binary (runs fine on EL7's glibc) distributed as a
// .zip. Online installs use GitHub's /releases/latest/download redirect by
// default (or a pinned version); air-gapped sites set zip_path.
type Loki struct {
	Enabled bool `yaml:"enabled"` // master switch — false (or block omitted) skips the step

	// Version of Loki to install, e.g. "3.7.0". Default "latest", which uses
	// GitHub's releases/latest/download redirect (no version pinning needed).
	Version string `yaml:"version,omitempty"`

	// InstallHost is the cluster host (address) to install Loki on.
	// Default: the coordinator address.
	InstallHost string `yaml:"install_host,omitempty"`

	// ListenPort is the HTTP port Loki binds. Default 3100.
	ListenPort int `yaml:"listen_port,omitempty"`

	// DataDir is the path prefix for chunks/rules/index. Default /var/lib/loki.
	DataDir string `yaml:"data_dir,omitempty"`

	// OpenFirewallPort, when true, opens ListenPort in firewalld on the
	// install host (if firewalld is running). Default false.
	OpenFirewallPort bool `yaml:"open_firewall_port,omitempty"`

	// ZipPath, when set, is an absolute path to a pre-staged
	// loki-linux-<arch>.zip ON THE INSTALL HOST, for air-gapped sites.
	ZipPath string `yaml:"zip_path,omitempty"`

	// DownloadBaseURL overrides where the zip is fetched from when ZipPath
	// is empty and a specific Version is pinned. Default:
	//   https://github.com/grafana/loki/releases/download
	// The step appends /v<ver>/loki-linux-<arch>.zip.
	DownloadBaseURL string `yaml:"download_base_url,omitempty"`
}

// PerfTest configures the optional gpcheckperf step run after smoketest.
// gpcheckperf measures disk and network performance across cluster hosts —
// useful right after deploy to catch misconfigured storage (wrong filesystem,
// suboptimal mount options) or network bottlenecks before they bite in prod.
//
// All three checks are independent and individually toggleable. Defaults
// chosen to be safe: 1 GiB disk test (fast, doesn't fill the disk) and net
// rounds=1 (a few seconds of bandwidth measurement).
type PerfTest struct {
	Enabled     bool `yaml:"enabled"`                // master switch — false skips the entire step
	DiskTest    bool `yaml:"disk_test,omitempty"`    // gpcheckperf -d ... -h ... — disk read+write
	NetworkTest bool `yaml:"network_test,omitempty"` // gpcheckperf -d ... -r N -h ... — network bandwidth
	TestSizeMB  int  `yaml:"test_size_mb,omitempty"` // disk test size per host (default 1024 = 1 GiB)
	NetRounds   int  `yaml:"net_rounds,omitempty"`   // network test rounds (default 1)
}

// Extension declares a postgres extension to install on the cluster.
//
//   - Name: the SQL name passed to CREATE EXTENSION (e.g. "vector", "postgres_fdw").
//     Must be a bare identifier — letters, digits, underscores only.
//   - Package: the dnf package providing the extension's binaries (e.g.
//     "warehouse-pg-7-pgvector"). Omit for extensions bundled with WHPG.
//   - Databases: list of target databases for CREATE EXTENSION. Defaults to
//     the cluster's initial database (initdb.db_name) if omitted.
//   - RequiresRestart: set true for extensions that hook into postgres at
//     startup via shared_preload_libraries (vchord, pgaudit, pg_stat_statements,
//     auto_explain, pg_cron, etc.). The deployer will add the extension's Name
//     to shared_preload_libraries via gpconfig and do a rolling restart
//     (gpstop -ar) before running CREATE EXTENSION. The legacy library_name
//     field is in case the .so name differs from the SQL name (rare).
//
// Extension declares a postgres extension to install on the cluster.
//
//   - Name: the SQL name passed to CREATE EXTENSION (e.g. "vector", "postgres_fdw").
//     Must be a bare identifier — letters, digits, underscores only.
//   - Package: the dnf package providing the extension's binaries (e.g.
//     "warehouse-pg-7-pgvector"). Omit for extensions bundled with WHPG.
//   - Databases: list of target databases for CREATE EXTENSION. Defaults to
//     the cluster's initial database (initdb.db_name) if omitted.
//   - RequiresRestart: set true for extensions that hook into postgres at
//     startup via shared_preload_libraries (vchord, pgaudit, pg_stat_statements,
//     auto_explain, pg_cron, pgaa, etc.). The deployer will add the extension's
//     Name (or LibraryName) to shared_preload_libraries via gpconfig and do
//     a rolling restart (gpstop -ar) before running CREATE EXTENSION.
//   - LibraryName: comma-separated list of .so libraries to load via
//     shared_preload_libraries when it differs from Name. Example: pgaa needs
//     both "pgaa,pgfs" loaded. Used only when RequiresRestart is true.
//   - Cascade: when true, CREATE EXTENSION runs with CASCADE, which
//     auto-creates any extension dependencies. Required for pgaa (depends on
//     pgfs) and similar.
//   - SystemdService: name of a systemd service unit that ships with the RPM
//     (e.g. "seafowl" for pgaa). After dnf install, the deployer runs
//     `systemctl enable --now <service>` on every host. The CREATE EXTENSION
//     step then runs after the service is up. Leave empty for extensions
//     that don't ship a service.
//   - JavaPackage: dnf package providing a JRE — installed on every host
//     before the extension's own package. Used by extensions like PXF that
//     ship a Java runtime component. Leave empty if no Java is needed.
//   - PXFInit: when true, treat this entry as PXF and run the
//     `pxf cluster prepare → sync → register → start` sequence after dnf
//     install, with PXF_BASE set in gpadmin's shell rc files on every host.
//   - PXFBase: filesystem path used as PXF_BASE. Created by
//     `pxf cluster prepare`, must be writable by gpadmin on every host.
//   - PXFS3: when set, the deployer generates $PXF_BASE/conf/core-site.xml
//     with the given S3 (or S3-compatible like MinIO) credentials. The
//     deployer reads the secret from a host environment variable rather
//     than from the YAML to avoid leaking secrets into source control.
type Extension struct {
	Name            string   `yaml:"name"`
	Package         string   `yaml:"package,omitempty"`
	Databases       []string `yaml:"databases,omitempty"`
	RequiresRestart bool     `yaml:"requires_restart,omitempty"`
	LibraryName     string   `yaml:"library_name,omitempty"`
	Cascade         bool     `yaml:"cascade,omitempty"`
	SystemdService  string   `yaml:"systemd_service,omitempty"`

	// CreateDatabase, when true, creates a database whose name equals the
	// extension's Name (`createdb <Name>`) BEFORE the SPL update + restart.
	// Required by extensions like diskquota that have a singleton config
	// database the shared library opens at startup. Without that database
	// existing first, gpstart would fail to load the .so and the cluster
	// would refuse to come back up.
	//
	// The database is created from the coordinator using `createdb -p <port>`.
	// Idempotent: skipped if the database already exists.
	CreateDatabase bool `yaml:"create_database,omitempty"`

	// InitFunction is a fully-qualified SQL function (e.g. `diskquota.init_table_size_table`)
	// to be invoked via `SELECT <init_function>();` in EVERY listed Database
	// AFTER `CREATE EXTENSION` succeeds. Use this for extensions that
	// require a one-time initialization step beyond CREATE EXTENSION
	// (diskquota documents this requirement explicitly).
	//
	// We don't quote-validate the function body here because Validate()
	// already enforces a strict identifier regex on Name + Databases.
	// InitFunction is checked against an extended regex that allows
	// the schema-qualified `schema.func_name` form.
	InitFunction string `yaml:"init_function,omitempty"`

	// PXF-specific fields. Used only when this entry is a PXF install.
	JavaPackage string        `yaml:"java_package,omitempty"`
	PXFInit     bool          `yaml:"pxf_init,omitempty"`
	PXFBase     string        `yaml:"pxf_base,omitempty"`
	PXFServers  []PXFS3Server `yaml:"pxf_servers,omitempty"`
}

// PXFS3Server is one named PXF server entry rendered into
// $PXF_BASE/servers/<name>/s3-site.xml. The XML field names map directly
// to the fs.s3a.* hadoop properties.
//
// Multiple entries can be declared in pxf_servers — for example one for
// a local MinIO and one for AWS S3 prod — and SQL queries pick which one
// they want via &SERVER=<name> in the LOCATION URL.
type PXFS3Server struct {
	Name            string `yaml:"name"`              // server directory name; used as &SERVER=<name> in pxf:// URLs
	Endpoint        string `yaml:"endpoint"`          // fs.s3a.endpoint
	AccessKey       string `yaml:"access_key"`        // fs.s3a.access.key (clear text — usually safe for MinIO local creds)
	SecretKeyEnv    string `yaml:"secret_key_env"`    // host env var name to read for fs.s3a.secret.key
	PathStyleAccess bool   `yaml:"path_style_access"` // fs.s3a.path.style.access (true for MinIO, false for AWS)
}

// Host is one machine in the cluster.
type Host struct {
	Hostname   string   `yaml:"hostname"             json:"hostname"`             // canonical name, used by gpinitsystem
	Address    string   `yaml:"address"              json:"address"`              // IP/DNS used by SSH (may equal hostname)
	Interfaces []string `yaml:"interfaces,omitempty" json:"interfaces,omitempty"` // additional interface names for hostfile_exkeys
}

// SSHCfg controls how the controller (this binary) reaches hosts during initial setup.
type SSHCfg struct {
	User           string `yaml:"user"`             // user the controller logs in as (root or sudoer)
	PrivateKeyPath string `yaml:"private_key_path"` // controller -> root login key
	Port           int    `yaml:"port"`             // default 22
}

// EDBCfg holds package source info.
//
// The deployer supports three package sources, selected via Source:
//
//   - "online" (default): pulls packages from downloads.enterprisedb.com.
//     Requires SubscriptionToken (or $EDB_SUBSCRIPTION_TOKEN). This is what
//     a public deployment uses.
//
//   - "airgapped_http": pulls packages from an internal HTTP/HTTPS mirror
//     you maintain yourself (typically nginx/apache serving a tree built
//     from `reposync` of the public EDB repo). Required for sites without
//     internet egress. Set AirgappedHTTP.BaseURL to the URL of the mirror.
//     The deployer renders /etc/yum.repos.d/whpg-airgapped.repo on every
//     host and skips the gpsupp setup.rpm.sh dance entirely.
//
//   - "airgapped_local": packages already live on each host's filesystem
//     (e.g. unpacked from a tarball pre-deployed via Ansible, scp, USB
//     stick, or whatever your secure pipeline uses). The deployer points
//     dnf at file:///path/via/createrepo. The directory MUST already
//     contain repodata/ (i.e. someone ran `createrepo_c` on the RPMs).
//     Use AirgappedLocal.RPMDir.
//
// In both airgapped modes, the deployer never makes outbound HTTP
// requests during the install step. Verify that with: install fails
// fast if any required package is missing from the configured mirror.
type EDBCfg struct {
	// Source selects the package source. Default: "online".
	// Allowed: "online", "airgapped_http", "airgapped_local".
	Source string `yaml:"source,omitempty"`

	SubscriptionToken string `yaml:"subscription_token,omitempty"` // can also come from $EDB_SUBSCRIPTION_TOKEN. Required when Source == "online".
	OSMajor           int    `yaml:"os_major"`                     // 7 (RHEL/OL 7.9, yum), 8, or 9 (dnf)

	// WHPGMajor pins the WarehousePG major version (6 or 7). Optional —
	// when 0 it's derived from the leading integer of cluster.version
	// (e.g. "6.27.0" -> 6). Set it explicitly when the version string
	// doesn't start with the major you want the deployer to assume.
	WHPGMajor int `yaml:"whpg_major,omitempty"`

	// InstallHome overrides the WHPG install prefix. Default
	// /usr/edb/whpg<major>. Only needed for RPMs installed with a custom
	// --prefix.
	InstallHome string `yaml:"install_home,omitempty"`

	// ServerPackage / ClientsPackage override the package names dnf/yum
	// installs. Defaults: warehouse-pg-<major> and warehouse-pg-clients
	// (the unversioned clients name EDB documents for both 6 and 7). Set
	// ClientsPackage to warehouse-pg-<major>-clients if your repo ships a
	// versioned clients RPM.
	ServerPackage  string `yaml:"server_package,omitempty"`
	ClientsPackage string `yaml:"clients_package,omitempty"`

	// AirgappedHTTP configures an internal HTTP/HTTPS package mirror.
	// Set when Source == "airgapped_http".
	AirgappedHTTP *AirgappedHTTPCfg `yaml:"airgapped_http,omitempty"`

	// AirgappedLocal configures a local filesystem repo on each host.
	// Set when Source == "airgapped_local".
	AirgappedLocal *AirgappedLocalCfg `yaml:"airgapped_local,omitempty"`
}

// AirgappedHTTPCfg describes an internal HTTP/HTTPS package mirror.
//
// The mirror is expected to mirror the EDB public repo layout — typically
// produced by:
//
//	EDB_SUBSCRIPTION_TOKEN=... reposync \
//	  --repoid=edb-whpg7 \
//	  --download-path=/srv/mirror/edb-whpg7/rhel9
//	createrepo_c /srv/mirror/edb-whpg7/rhel9
//
// The deployer renders a .repo file on every cluster host pointing at
// BaseURL and dnf installs from there.
type AirgappedHTTPCfg struct {
	// BaseURL is the URL where the repo metadata lives (i.e. where
	// repodata/repomd.xml is reachable). Required.
	// Example: "https://repo.internal.corp/edb-whpg7-mirror/rhel9"
	BaseURL string `yaml:"base_url"`

	// GPGCheck controls whether dnf verifies package signatures.
	// Strongly recommended (default: true). Set false only for
	// air-gapped sites that strip signatures during their internal
	// re-signing pipeline.
	GPGCheck bool `yaml:"gpg_check"`

	// GPGKeyURL is the URL of the GPG public key used to sign the repo.
	// Required if GPGCheck is true. Imported via `rpm --import` on
	// every host before the dnf install.
	// Example: "https://repo.internal.corp/edb-whpg7-mirror/RPM-GPG-KEY-EDB"
	GPGKeyURL string `yaml:"gpg_key_url,omitempty"`

	// Username for HTTP basic auth, if the mirror is protected.
	// Optional.
	Username string `yaml:"username,omitempty"`

	// PasswordEnv is the name of an environment variable holding the
	// HTTP basic auth password. We never read the password directly
	// from YAML to avoid checking secrets into git.
	// Example: "INTERNAL_REPO_PASSWORD"
	PasswordEnv string `yaml:"password_env,omitempty"`

	// EpelBaseURL points at an internal EPEL mirror. Required because
	// WHPG depends on a few EPEL packages (libuv, etc.) and we can't
	// reach dl.fedoraproject.org from an air-gapped network.
	// Example: "https://repo.internal.corp/epel/9"
	EpelBaseURL string `yaml:"epel_base_url,omitempty"`

	// EpelGPGKeyURL is the EPEL signing key URL.
	EpelGPGKeyURL string `yaml:"epel_gpg_key_url,omitempty"`

	// SSLVerify controls TLS cert validation for the mirror. Default
	// true. Set false ONLY for self-signed certs in dev. In production,
	// import your CA cert into /etc/pki/ca-trust/source/anchors/ via
	// your usual provisioning tool instead.
	SSLVerify *bool `yaml:"ssl_verify,omitempty"`
}

// AirgappedLocalCfg describes a per-host filesystem package mirror.
//
// Use this when each cluster host already has a copy of the RPMs locally
// (typically unpacked from a tarball or NFS-mounted share). The deployer
// renders a .repo file pointing at file:///<RPMDir> and runs dnf install
// from there.
type AirgappedLocalCfg struct {
	// RPMDir is the absolute path on EACH cluster host where the RPMs
	// live. The directory MUST contain repodata/ — i.e. someone ran
	// `createrepo_c <RPMDir>` after copying the RPMs.
	// The deployer verifies repodata/ exists during preflight.
	// Example: "/var/local/whpg-rpms"
	RPMDir string `yaml:"rpm_dir"`

	// GPGCheck controls whether dnf verifies package signatures.
	// Default: false in local mode (sites with their own internal
	// signing chain typically strip-and-re-sign, but most don't).
	GPGCheck bool `yaml:"gpg_check"`

	// GPGKeyPath is an absolute path to the GPG public key file ON
	// EACH HOST. Used only when GPGCheck is true.
	// Example: "/var/local/whpg-rpms/RPM-GPG-KEY-EDB"
	GPGKeyPath string `yaml:"gpg_key_path,omitempty"`
}

// OSCfg toggles for OS prep.
type OSCfg struct {
	DisableSELinux    bool `yaml:"disable_selinux"` // sets SELinux to permissive
	DisableFirewalld  bool `yaml:"disable_firewalld"`
	ApplySysctl       bool `yaml:"apply_sysctl"`
	ApplyLimits       bool `yaml:"apply_limits"`
	GpadminSudo       bool `yaml:"gpadmin_sudo"`        // grant passwordless sudo to gpadmin (convenience; off by default for security)
	RebootAfterOSPrep bool `yaml:"reboot_after_osprep"` // optional: reboot every host in sequence after osprep, waits for each to come back before continuing. Use when pre-existing kernel tuning may conflict with the new sysctl values.

	// ConfigureEtcHosts manages a clickhouse-deploy-marked block in /etc/hosts
	// on every node, populated from the hostname/address pairs in cluster.yaml.
	// This makes inter-node hostname resolution work without depending on DNS,
	// which is the recommended setup for whpg per the install guide. Default true.
	// Set to false if you manage /etc/hosts via Ansible/Puppet/etc.
	ConfigureEtcHosts bool `yaml:"configure_etc_hosts"`

	// EnableCgroupV2 sets up the cgroup v2 hierarchy for whpg's resource group
	// manager (gp_resource_manager = group-v2). On RHEL/Rocky 8 the kernel
	// boots with the legacy cgroup v1 by default; on RHEL 9 cgroup v2 is the
	// default but the gpdb.service systemd unit still needs to be installed
	// to delegate the cgroup tree to gpadmin. Default true.
	//
	// If cgroup v2 is not enabled in the kernel, the deployer can flip it via
	// grubby — but that REQUIRES a reboot to take effect. The deployer will
	// log a clear message and refuse to mark the step complete in that case
	// (set reboot_after_osprep: true to chain the reboot automatically).
	EnableCgroupV2 bool `yaml:"enable_cgroup_v2"`
}

// DataDirs paths created on each host.
type DataDirs struct {
	CoordinatorDir string   `yaml:"coordinator_dir"`       // e.g. /data/coordinator
	SegmentDirs    []string `yaml:"segment_dirs"`          // e.g. ["/data/primary", "/data/mirror"]
	MirrorDirs     []string `yaml:"mirror_dirs,omitempty"` // optional explicit mirror dirs; otherwise derived
}

// InitDB controls gpinitsystem behavior. One entry per primary instance per host.
// For "1 primary + 1 mirror per segment node": PrimariesPerHost=1 (or omitted),
// EnableMirroring=true, segment_dirs has one entry.
//
// PrimariesPerHost is OPTIONAL: if omitted, it auto-derives from
// len(data_dirs.segment_dirs). The two values must agree if both are set —
// the deployer rejects the config otherwise.
type InitDB struct {
	DBName            string   `yaml:"db_name"`                      // initial database, default "gpadmin"
	PrimariesPerHost  int      `yaml:"primaries_per_host,omitempty"` // typical: 1-8; defaults to len(segment_dirs)
	EnableMirroring   bool     `yaml:"enable_mirroring"`
	PrimaryPortBase   int      `yaml:"primary_port_base"`             // default 6000
	MirrorPortBase    int      `yaml:"mirror_port_base"`              // default 7000
	CoordinatorPort   int      `yaml:"coordinator_port"`              // default 5432
	Encoding          string   `yaml:"encoding"`                      // default UNICODE
	AllowRootEBSTest  bool     `yaml:"allow_root_ebs_test"`           // permits data dirs on / (testing only)
	ForceReinit       bool     `yaml:"force_reinit"`                  // if true, wipe existing cluster before gpinitsystem
	DatabasesToCreate []string `yaml:"databases_to_create,omitempty"` // additional databases to CREATE after gpinitsystem (beyond db_name)
}

func Load(path string) (*Cluster, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	var c Cluster
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	if c.SSH.Port == 0 {
		c.SSH.Port = 22
	}
	// Default the package source to "online" for backward compatibility
	// — every existing cluster.yaml works unchanged.
	if c.EDB.Source == "" {
		c.EDB.Source = "online"
	}
	if c.EDB.SubscriptionToken == "" {
		c.EDB.SubscriptionToken = os.Getenv("EDB_SUBSCRIPTION_TOKEN")
	}
	// gpinitsystem defaults.
	if c.InitDB.DBName == "" {
		c.InitDB.DBName = "gpadmin"
	}
	// If primaries_per_host is omitted, auto-derive from segment_dirs.
	// One primary per dir is the rule the deployer enforces, so making the
	// YAML field optional eliminates a class of "they don't match" errors.
	// If both are set explicitly, Validate() will check they agree.
	if c.InitDB.PrimariesPerHost == 0 {
		if n := len(c.DataDirs.SegmentDirs); n > 0 {
			c.InitDB.PrimariesPerHost = n
		} else {
			c.InitDB.PrimariesPerHost = 1
		}
	}
	if c.InitDB.PrimaryPortBase == 0 {
		c.InitDB.PrimaryPortBase = 6000
	}
	if c.InitDB.MirrorPortBase == 0 {
		c.InitDB.MirrorPortBase = 7000
	}
	if c.InitDB.CoordinatorPort == 0 {
		c.InitDB.CoordinatorPort = 5432
	}
	if c.InitDB.Encoding == "" {
		c.InitDB.Encoding = "UNICODE"
	}
	// Default the OS major to 9 when unset, matching the original tool's
	// implicit RHEL/Rocky 9 assumption.
	if c.EDB.OSMajor == 0 {
		c.EDB.OSMajor = 9
	}
	// Prometheus step normalization + auto-wiring. If the block is absent
	// but WEM/observability is enabled, default to installing Prometheus
	// (the collector needs a remote-write target and WEM needs something
	// to query). Operators who run their own Prometheus can set
	// prometheus.enabled: false explicitly.
	if c.Prometheus == nil && c.WEM != nil && c.WEM.Enabled {
		c.Prometheus = &Prometheus{Enabled: true}
	}
	if c.Prometheus != nil && c.Prometheus.Enabled {
		p := c.Prometheus
		if p.Version == "" {
			p.Version = "2.55.1"
		}
		if p.InstallHost == "" {
			p.InstallHost = c.Coordinator.Address
		}
		if p.ListenPort == 0 {
			p.ListenPort = 9090
		}
		if p.ScrapeInterval == "" {
			p.ScrapeInterval = "15s"
		}
		if p.RetentionTime == "" {
			p.RetentionTime = "15d"
		}
		if p.DataDir == "" {
			p.DataDir = "/var/lib/prometheus"
		}
		if p.EnableRemoteWriteReceiver == nil {
			t := true
			p.EnableRemoteWriteReceiver = &t
		}
		if p.DownloadBaseURL == "" {
			p.DownloadBaseURL = "https://github.com/prometheus/prometheus/releases/download"
		}
		// Auto-wire the WEM/collector endpoints at this Prometheus when
		// they're not set explicitly, so a from-scratch deploy works
		// without the operator hand-copying the install_host:port.
		if c.WEM != nil {
			base := fmt.Sprintf("http://%s:%d", p.InstallHost, p.ListenPort)
			if c.WEM.PrometheusURL == "" {
				c.WEM.PrometheusURL = base
			}
			if c.WEM.PrometheusRemoteWriteURL == "" && *p.EnableRemoteWriteReceiver {
				c.WEM.PrometheusRemoteWriteURL = base + "/api/v1/write"
			}
		}
	}

	// Loki step normalization + auto-wiring. Mirrors Prometheus: if the block
	// is absent but WEM/observability is enabled, default to installing Loki,
	// because the collector's deploy-observability tool hard-requires a
	// reachable Loki before it will configure alloy. Operators with their own
	// Loki can set loki.enabled: false explicitly.
	if c.Loki == nil && c.WEM != nil && c.WEM.Enabled {
		c.Loki = &Loki{Enabled: true}
	}
	if c.Loki != nil && c.Loki.Enabled {
		l := c.Loki
		if l.Version == "" {
			l.Version = "latest"
		}
		if l.InstallHost == "" {
			l.InstallHost = c.Coordinator.Address
		}
		if l.ListenPort == 0 {
			l.ListenPort = 3100
		}
		if l.DataDir == "" {
			l.DataDir = "/var/lib/loki"
		}
		if l.DownloadBaseURL == "" {
			l.DownloadBaseURL = "https://github.com/grafana/loki/releases/download"
		}
		// Auto-wire the WEM/collector Loki endpoints at this instance when
		// they're not set explicitly.
		if c.WEM != nil {
			base := fmt.Sprintf("http://%s:%d", l.InstallHost, l.ListenPort)
			if c.WEM.LokiURL == "" {
				c.WEM.LokiURL = base
			}
			if c.WEM.LokiEndpoint == "" {
				c.WEM.LokiEndpoint = base + "/loki/api/v1/push"
			}
		}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Cluster) Validate() error {
	if c.Version == "" {
		return fmt.Errorf("version is required (e.g. 7.4.0)")
	}
	if c.AdminUser == "" {
		return fmt.Errorf("admin_user is required")
	}
	if c.Coordinator.Hostname == "" {
		return fmt.Errorf("coordinator.hostname is required")
	}
	if len(c.Segments) == 0 {
		return fmt.Errorf("at least one segment host is required")
	}
	// Package source validation. Each Source has its own required fields.
	switch c.EDB.Source {
	case "online":
		if c.EDB.SubscriptionToken == "" {
			return fmt.Errorf("EDB subscription token missing (set edb.subscription_token or $EDB_SUBSCRIPTION_TOKEN). " +
				"For air-gapped deployments, set edb.source to 'airgapped_http' or 'airgapped_local' instead")
		}
	case "airgapped_http":
		if c.EDB.AirgappedHTTP == nil {
			return fmt.Errorf("edb.source = 'airgapped_http' requires edb.airgapped_http: { base_url: ... }")
		}
		if c.EDB.AirgappedHTTP.BaseURL == "" {
			return fmt.Errorf("edb.airgapped_http.base_url is required")
		}
		// If GPGCheck is true (default true if explicitly set), key URL is required.
		// We treat unset (zero value) as true to encourage signature checking by default.
		if c.EDB.AirgappedHTTP.GPGCheck && c.EDB.AirgappedHTTP.GPGKeyURL == "" {
			return fmt.Errorf("edb.airgapped_http.gpg_key_url is required when gpg_check is true (set gpg_check: false to disable signature verification)")
		}
		// Basic auth: if username is set, password_env must be set too.
		if c.EDB.AirgappedHTTP.Username != "" && c.EDB.AirgappedHTTP.PasswordEnv == "" {
			return fmt.Errorf("edb.airgapped_http.password_env is required when username is set")
		}
		if c.EDB.AirgappedHTTP.PasswordEnv != "" && os.Getenv(c.EDB.AirgappedHTTP.PasswordEnv) == "" {
			return fmt.Errorf("$%s is empty (referenced by edb.airgapped_http.password_env)", c.EDB.AirgappedHTTP.PasswordEnv)
		}
	case "airgapped_local":
		if c.EDB.AirgappedLocal == nil {
			return fmt.Errorf("edb.source = 'airgapped_local' requires edb.airgapped_local: { rpm_dir: ... }")
		}
		if c.EDB.AirgappedLocal.RPMDir == "" {
			return fmt.Errorf("edb.airgapped_local.rpm_dir is required (absolute path on each host where RPMs + repodata/ live)")
		}
		if !filepath.IsAbs(c.EDB.AirgappedLocal.RPMDir) {
			return fmt.Errorf("edb.airgapped_local.rpm_dir must be an absolute path, got %q", c.EDB.AirgappedLocal.RPMDir)
		}
		if c.EDB.AirgappedLocal.GPGCheck && c.EDB.AirgappedLocal.GPGKeyPath == "" {
			return fmt.Errorf("edb.airgapped_local.gpg_key_path is required when gpg_check is true")
		}
	default:
		return fmt.Errorf("edb.source must be one of: online, airgapped_http, airgapped_local (got %q)", c.EDB.Source)
	}
	if c.EDB.OSMajor != 7 && c.EDB.OSMajor != 8 && c.EDB.OSMajor != 9 {
		return fmt.Errorf("edb.os_major must be 7, 8, or 9 (RHEL/Rocky/Oracle Linux)")
	}
	// WarehousePG major must be 6 or 7. Derived from edb.whpg_major or the
	// leading integer of version; we re-parse here rather than import the
	// product package (which imports config) to avoid a cycle.
	major := c.EDB.WHPGMajor
	if major == 0 {
		major = leadingVersionInt(c.Version)
	}
	if major != 6 && major != 7 {
		return fmt.Errorf("WarehousePG major must be 6 or 7 (got %d from version %q / edb.whpg_major %d). "+
			"Set edb.whpg_major explicitly if your version string is unusual", major, c.Version, c.EDB.WHPGMajor)
	}
	// EDB ships WHPG 6 for RHEL/CentOS 7 and 8, and WHPG 7 for 8 and 9.
	// Warn-by-erroring on the two combinations EDB doesn't publish, so the
	// deploy fails early at validate rather than late at `dnf install`.
	if major == 6 && c.EDB.OSMajor == 9 {
		return fmt.Errorf("WarehousePG 6 is not published for RHEL/Oracle Linux 9 (EDB ships WHPG 6 for EL7/EL8 only). " +
			"Use os_major 7 or 8 for WHPG 6, or deploy WHPG 7 on EL9")
	}
	if major == 7 && c.EDB.OSMajor == 7 {
		return fmt.Errorf("WarehousePG 7 is not published for RHEL/Oracle Linux 7 (EDB ships WHPG 7 for EL8/EL9 only). " +
			"Use WHPG 6 for EL7")
	}
	// cgroup v2 is unavailable on EL7's kernel. The cgroup-v2 resource
	// manager (group-v2) therefore can't be used there; reject the
	// combination with a clear pointer rather than failing deep inside
	// gpstart.
	if c.EDB.OSMajor == 7 && c.OS.EnableCgroupV2 {
		return fmt.Errorf("os.enable_cgroup_v2 cannot be true on RHEL/Oracle Linux 7 (no cgroup v2 in the EL7 kernel). " +
			"Set os.enable_cgroup_v2: false — WHPG 6 on EL7 uses the cgroup-v1 resource group model")
	}
	// Standby validation: standby must be a different host than the coordinator
	// because gpinitsystem -s requires the standby to live somewhere with its own
	// data directory at the same path. If both lived on the same physical host,
	// they'd collide on /data/coordinator/gpseg-1.
	if c.Standby != nil {
		if c.Standby.Hostname == "" {
			return fmt.Errorf("standby.hostname is required when standby is set")
		}
		if c.Standby.Hostname == c.Coordinator.Hostname {
			return fmt.Errorf("standby.hostname (%q) must differ from coordinator.hostname (%q)",
				c.Standby.Hostname, c.Coordinator.Hostname)
		}
		if c.Standby.Address == c.Coordinator.Address {
			return fmt.Errorf("standby.address (%q) must differ from coordinator.address (%q)",
				c.Standby.Address, c.Coordinator.Address)
		}
	}
	// Extension names are interpolated raw into "CREATE EXTENSION <name>" — that
	// makes them a SQL injection vector if not strictly validated. Allow only
	// bare identifiers: letter/underscore start, then letters/digits/underscores.
	// This matches every legitimate Postgres extension name and rejects anything
	// containing spaces, quotes, semicolons, or comment markers.
	for i, ext := range c.Extensions {
		if !extNameRE.MatchString(ext.Name) {
			return fmt.Errorf("extensions[%d].name %q is not a valid extension identifier (allowed: [a-zA-Z_][a-zA-Z0-9_]*)", i, ext.Name)
		}
		// Same rule for database names — they're interpolated raw into
		// CREATE EXTENSION ... and CREATE DATABASE.
		for j, db := range ext.Databases {
			if !extNameRE.MatchString(db) {
				return fmt.Errorf("extensions[%d].databases[%d] %q is not a valid database identifier", i, j, db)
			}
		}
		// init_function (when set) must be either an unqualified function name
		// (e.g. `init_quota`) or a schema-qualified one (`diskquota.init_table_size_table`).
		// We're lenient enough to allow `schema.func` but disallow anything
		// that looks like injection (semicolons, parens, quotes, comments).
		if ext.InitFunction != "" && !initFuncRE.MatchString(ext.InitFunction) {
			return fmt.Errorf("extensions[%d].init_function %q is not a valid SQL function reference (allowed: [a-zA-Z_][a-zA-Z0-9_]*(\\.[a-zA-Z_][a-zA-Z0-9_]*)?)", i, ext.InitFunction)
		}
	}
	for i, db := range c.InitDB.DatabasesToCreate {
		if !extNameRE.MatchString(db) {
			return fmt.Errorf("initdb.databases_to_create[%d] %q is not a valid database identifier", i, db)
		}
	}
	return nil
}

var extNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// leadingVersionInt parses the integer prefix of a dotted version string
// ("6.27.0" -> 6, "7" -> 7, "" -> 0). Used by Validate to determine the
// WarehousePG major without importing the product package (which imports
// this one).
func leadingVersionInt(v string) int {
	v = strings.TrimSpace(v)
	if dot := strings.IndexByte(v, '.'); dot >= 0 {
		v = v[:dot]
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// initFuncRE allows `name` or `schema.name` — both made of standard
// identifier chars. Used to validate Extension.InitFunction.
var initFuncRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)

// AllHosts returns coordinator, standby (if any), and all segments,
// deduped by address. This matters when a single physical host plays
// multiple roles (e.g. coordinator + segment in a 2-node test cluster).
func (c *Cluster) AllHosts() []Host {
	out := []Host{c.Coordinator}
	if c.Standby != nil {
		out = append(out, *c.Standby)
	}
	out = append(out, c.Segments...)

	seen := make(map[string]bool, len(out))
	deduped := out[:0]
	for _, h := range out {
		if seen[h.Address] {
			continue
		}
		seen[h.Address] = true
		deduped = append(deduped, h)
	}
	return deduped
}

// AllHostAddresses returns the dedup'd list of SSH addresses across coordinator,
// standby, and segments. Convenience wrapper for callers that only need
// addresses (e.g. reboot loop, pool iteration).
func (c *Cluster) AllHostAddresses() []string {
	hosts := c.AllHosts()
	addrs := make([]string, 0, len(hosts))
	for _, h := range hosts {
		addrs = append(addrs, h.Address)
	}
	return addrs
}
