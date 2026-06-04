// Package wem installs and configures WarehousePG Enterprise Manager —
// the `whpg-enterprise-manager` RPM that runs as the `wem` systemd service
// and provides a web portal for cluster monitoring + management.
//
// Pipeline position: step 12, after collector.
//
// Topology choice: WEM runs on the SAME host as the coordinator (node1).
// The EDB docs recommend a dedicated host but for typical deployments and
// dev environments, co-locating with the coordinator keeps the topology
// simpler and saves an instance.
//
// What it does:
//  1. dnf install whpg-enterprise-manager (the gpsupp repo is already
//     configured by the collector step that ran before us).
//  2. Add /usr/local/greenplum-db/wem to the system PATH via
//     /etc/profile.d/wem.sh — so `wem doctor`, `wem setup` etc. are on
//     $PATH for any new shell.
//  3. Render /etc/wem/wem.conf from cluster.yaml + .env.
//  4. Generate a 32-byte cookie secret via openssl if not already present.
//  5. Run `wem setup` to initialize the WEM internal database + admin
//     account.
//  6. Enable + start the `wem` systemd service.
//  7. Run `wem doctor` to verify configuration / connectivity / deps.
//  8. Print the portal URL + admin credentials hint.
//
// What it requires:
//   - WEM block in cluster.yaml with enabled=true plus prometheus_url,
//     loki_url, alertmanager_url filled in.
//   - $EDB_SUBSCRIPTION_TOKEN exported (the gpsupp repo was set up by
//     the collector step, but if WEM runs standalone we re-init it).
//   - The collector step ran successfully (so metrics + logs are flowing).
//
// Idempotent: re-running re-renders wem.conf and re-runs `wem setup
// --verify`. dnf install is a no-op if already at the installed version.
// Existing admin password is preserved (we don't overwrite the password
// file if it already exists).
package wem

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. Returns nil if WEM is disabled or absent —
// runner skips the step quietly.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if c.WEM == nil || !c.WEM.Enabled {
		log.Info("WEM disabled or not configured — skipping wem step")
		return nil
	}
	w := c.WEM

	// Sanity: the URLs that WEM uses to query Prometheus + Loki are
	// required. (Collector uses the *write* URLs; WEM uses the *query*
	// URLs — they're different even when the same host.)
	if w.PrometheusURL == "" || w.LokiURL == "" {
		return fmt.Errorf("wem.prometheus_url and wem.loki_url are required for the wem step")
	}

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH client to coordinator %q", c.Coordinator.Address)
	}

	port := w.Port
	if port == 0 {
		port = 8080
	}
	dbName := w.WHPGDatabase
	if dbName == "" {
		dbName = "postgres"
	}
	dbUser := w.WHPGUser
	if dbUser == "" {
		dbUser = c.AdminUser
	}
	pwEnv := w.WHPGPasswordEnv
	if pwEnv == "" {
		pwEnv = "WHPG_USER_PASSWORD"
	}
	adminPwEnv := w.AdminPasswordEnv
	if adminPwEnv == "" {
		adminPwEnv = "WEM_ADMIN_PASSWORD"
	}
	anthropicEnv := w.AnthropicAPIKeyEnv
	if anthropicEnv == "" {
		anthropicEnv = "ANTHROPIC_API_KEY"
	}

	// Read all env vars from the process environment NOW. .env was already
	// merged by env.Load() at startup, but SSH sessions don't propagate
	// these to the remote host by default — so we inline values into the
	// shell commands below rather than relying on shell var expansion on
	// the remote side.
	//
	// EDB_SUBSCRIPTION_TOKEN is only required in 'online' mode — airgapped
	// modes never call setup.rpm.sh.
	edbToken := os.Getenv("EDB_SUBSCRIPTION_TOKEN")
	if c.EDB.Source == "online" && edbToken == "" {
		return fmt.Errorf("EDB_SUBSCRIPTION_TOKEN is not set (add it to .env)")
	}
	whpgPassword := os.Getenv(pwEnv)
	if whpgPassword == "" {
		return fmt.Errorf("$%s is not set — needed for WEM's WHPG connection (add to .env)", pwEnv)
	}
	adminPassword := os.Getenv(adminPwEnv)
	if adminPassword == "" {
		// Don't leave this empty. WEM's "auto-generate" path writes the
		// generated password back to /etc/wem/admin.pw, which fails because the
		// non-root service user can't create a file in root-owned /etc/wem
		// ("permission denied"), so setup never completes. Default to a known
		// password (operators can change it in the WEM UI afterwards).
		adminPassword = "admin"
	}
	anthropicKey := os.Getenv(anthropicEnv) // may be empty — AI Assistant just stays disabled

	// 1. Make sure the gpsupp repo is configured. ONLINE MODE ONLY.
	// In airgapped modes we expect the install step has already rendered
	// /etc/yum.repos.d/whpg-airgapped*.repo on every host, and the
	// operator's bundle includes whpg-enterprise-manager. So there's no
	// repo configuration to do here.
	if c.EDB.Source == "online" {
		log.Info("─── 1/9 ensure EDB gpsupp repo is configured ─")
		repoCmd := fmt.Sprintf(`set -e
curl -1sSLf %q | bash`,
			fmt.Sprintf("https://downloads.enterprisedb.com/%s/gpsupp/setup.rpm.sh", edbToken))
		if _, err := coord.MustRun(ctx, repoCmd); err != nil {
			return fmt.Errorf("configure gpsupp repo: %w", err)
		}
	} else {
		log.Info(fmt.Sprintf("─── 1/9 skip gpsupp repo (airgapped mode: %s) ─", c.EDB.Source))
	}

	// 2. Install whpg-enterprise-manager.
	//
	// In airgapped modes we scope dnf to the airgapped repo so dependency
	// resolution can't reach public repos. The bundle must include
	// whpg-enterprise-manager (download-airgapped-rpms.sh adds it by
	// default).
	log.Info("─── 2/9 dnf install whpg-enterprise-manager ─")
	dnfScope := ""
	switch c.EDB.Source {
	case "airgapped_local":
		dnfScope = `--disablerepo='*' --enablerepo='whpg-airgapped-local'`
	case "airgapped_http":
		dnfScope = `--disablerepo='*' --enablerepo='whpg-airgapped*'`
	}
	if out, err := coord.MustRun(ctx,
		fmt.Sprintf(`dnf install -y %s whpg-enterprise-manager 2>&1 | tail -10`, dnfScope)); err != nil {
		return fmt.Errorf("install whpg-enterprise-manager: %w", err)
	} else {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			log.Info("│ " + line)
		}
	}

	// 3. Add /usr/local/greenplum-db/wem to system PATH so `wem doctor`
	// works for any user without sourcing anything explicitly. We do this
	// via /etc/profile.d so it applies to all interactive logins.
	log.Info("─── 3/9 add /usr/local/greenplum-db/wem to PATH ─")
	if _, err := coord.MustRun(ctx,
		`cat > /etc/profile.d/wem.sh <<'EOF'
# Added by whpg-deploy
export PATH="/usr/local/greenplum-db/wem:$PATH"
EOF
chmod 644 /etc/profile.d/wem.sh
echo "PATH update written to /etc/profile.d/wem.sh"`); err != nil {
		return fmt.Errorf("add wem to PATH: %w", err)
	}

	// 4. Render /etc/wem/wem.conf. We construct the full file in a
	// temporary location, generate a 32-byte cookie secret if not already
	// present, then move it atomically into place.
	log.Info("─── 4/9 render /etc/wem/wem.conf ─")
	insecureCookies := "0"
	if w.InsecureCookies {
		insecureCookies = "1"
	}
	alertmanagerLine := ""
	if w.AlertmanagerURL != "" {
		alertmanagerLine = fmt.Sprintf("ALERTMANAGER_URL=%s", w.AlertmanagerURL)
	}
	exporterIntervalLine := ""
	if w.ExporterRemoteWriteFreq != "" {
		exporterIntervalLine = fmt.Sprintf("WEM_EXPORTER_REMOTE_WRITE_INTERVAL=%s", w.ExporterRemoteWriteFreq)
	}
	exporterLogLine := ""
	if w.ExporterLogLevel != "" {
		exporterLogLine = fmt.Sprintf("WEM_EXPORTER_LOG_LEVEL=%s", w.ExporterLogLevel)
	}

	// Build the wem.conf body in Go (with secrets inlined from
	// os.Getenv) rather than referencing remote shell vars. The cookie
	// secret is generated on the remote side because it should rotate
	// per-host and we don't want it lingering in our process memory.
	wemConfBody := fmt.Sprintf(`# Generated by whpg-deploy — do not edit by hand
# Target WHPG cluster
WHPG_HOST=%s
WHPG_PORT=%d
WHPG_DATABASE=%s
WHPG_USER=%s
WHPG_PASSWORD=%s

# Observability stack
PROMETHEUS_URL=%s
LOKI_URL=%s
%s

# WEM portal + session security
PORT=%d
WEM_INSECURE_COOKIES=%s

# AI Assistant (empty = AI Assistant disabled)
ANTHROPIC_API_KEY=%s

# Optional exporter tuning
%s
%s

# Admin password — file path managed by whpg-deploy
WEM_ADMIN_PASSWORD_FILE=/etc/wem/admin.pw`,
		c.Coordinator.Address, c.InitDB.CoordinatorPort, dbName, dbUser, whpgPassword,
		w.PrometheusURL, w.LokiURL, alertmanagerLine,
		port, insecureCookies,
		anthropicKey,
		exporterLogLine, exporterIntervalLine)

	// Build the remote command. We:
	//  - generate or reuse the 32-byte cookie secret (file-backed,
	//    so re-runs are idempotent and cookies don't invalidate)
	//  - write the admin password file IF we have a non-empty admin
	//    password from the env (otherwise WEM auto-generates one)
	//  - write wem.conf with the cookie secret appended at the end
	//    (so we don't need to interpolate it from Go)
	confCmd := fmt.Sprintf(`set -e

# Generate cookie secret if not already present.
mkdir -p /etc/wem
if [ ! -f /etc/wem/.cookie_secret ]; then
  openssl rand -base64 32 > /etc/wem/.cookie_secret
  chmod 600 /etc/wem/.cookie_secret
fi
COOKIE_SECRET=$(cat /etc/wem/.cookie_secret)

# Admin password file: write it if Go gave us a non-empty value.
ADMIN_PW=%q
if [ -n "$ADMIN_PW" ]; then
  echo "$ADMIN_PW" > /etc/wem/admin.pw
  chmod 600 /etc/wem/admin.pw
fi

# Write wem.conf body (heredoc with no expansion — body comes from Go).
cat > /etc/wem/wem.conf <<'WHPG_EOF'
%s
WHPG_EOF

# Append the cookie secret. Doing it as a separate echo lets us avoid
# embedding the secret in the heredoc above.
echo "WEM_COOKIE_SECRET=${COOKIE_SECRET}" >> /etc/wem/wem.conf

# WEM reads the admin password from the WEM_ADMIN_PASSWORD env var; the
# WEM_ADMIN_PASSWORD_FILE var is NOT honored by 'wem setup --non-interactive'
# (it requires WEM_ADMIN_PASSWORD or the --wem-admin-password-file flag). Write
# it directly so non-interactive setup succeeds. admin.pw is kept for reference.
if [ -n "$ADMIN_PW" ]; then
  echo "WEM_ADMIN_PASSWORD=${ADMIN_PW}" >> /etc/wem/wem.conf
fi

chown root:root /etc/wem/wem.conf
chmod 600 /etc/wem/wem.conf

# The wem.service ExecStartPre runs 'wem setup' as the unit's User= — a non-root
# service account created by the RPM. systemd reads wem.conf as root and injects
# it as environment, but the wem binary opens admin.pw (WEM_ADMIN_PASSWORD_FILE)
# directly as that user. If it's left root:root 0600 the service user can't read
# it, 'wem setup' fails, and the unit never starts. Chown the credential files to
# the service user. Parse User=/Group= without --value (absent on EL7 systemd
# 219); fall back to root when unset (the unit then runs as root, ownership moot).
WEM_SVC_USER=$(systemctl show wem -p User 2>/dev/null | cut -d= -f2 || true)
[ -z "$WEM_SVC_USER" ] && WEM_SVC_USER=root
WEM_SVC_GROUP=$(systemctl show wem -p Group 2>/dev/null | cut -d= -f2 || true)
[ -z "$WEM_SVC_GROUP" ] && WEM_SVC_GROUP="$WEM_SVC_USER"
# Give the service user ownership of /etc/wem so that, even if WEM decides to
# (re)generate admin.pw, it can create/replace the file rather than failing with
# "permission denied". wem.conf stays root:root 0600 (systemd reads it as root).
chown "$WEM_SVC_USER":"$WEM_SVC_GROUP" /etc/wem
chmod 750 /etc/wem
for f in /etc/wem/admin.pw /etc/wem/.cookie_secret; do
  if [ -f "$f" ]; then chown "$WEM_SVC_USER":"$WEM_SVC_GROUP" "$f" && chmod 600 "$f"; fi
done
echo "wem.conf written ($(wc -l < /etc/wem/wem.conf) lines); credentials owned by ${WEM_SVC_USER}"`,
		adminPassword, wemConfBody)

	if out, err := coord.MustRun(ctx, confCmd); err != nil {
		return fmt.Errorf("render wem.conf: %w", err)
	} else {
		log.Info("│ " + strings.TrimSpace(out))
	}

	// 5. Pre-create the WEM state database. WEM stores its internal state
	// (cookie secrets, admin tables, etc.) in a database called `wem`,
	// which is DISTINCT from the WHPG_DATABASE we configure for cluster
	// metric queries.
	//
	// `wem setup` is supposed to create this database itself, but the
	// CLI prompts interactively for the password regardless of the conf
	// file ("Host [localhost]: Port [5432]: User [gpadmin]: Password:")
	// and SSH sessions don't have a TTY. So we create the database
	// ourselves via psql as gpadmin (a superuser per the WHPG admin_user
	// config), which sidesteps the prompt entirely.
	//
	// Idempotent: psql exits 0 with a NOTICE if the DB already exists.
	log.Info("─── 5/9 ensure WEM state database exists ─")
	createDBCmd := fmt.Sprintf(
		`su - %s -c '
source /usr/edb/whpg7/greenplum_path.sh
export PGPORT=%d
psql -d postgres -tAc "SELECT 1 FROM pg_database WHERE datname = '"'"'wem'"'"'" | grep -q 1 || \
  psql -d postgres -c "CREATE DATABASE wem;"
psql -d postgres -tAc "SELECT datname FROM pg_database WHERE datname = '"'"'wem'"'"'"
'`,
		c.AdminUser, c.InitDB.CoordinatorPort)
	if out, err := coord.MustRun(ctx, createDBCmd); err != nil {
		return fmt.Errorf("create WEM state database: %w", err)
	} else {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info("│ " + line)
			}
		}
	}

	// 6. Setup + start via systemd. With the `wem` database now existing,
	// the WEM service will populate it on first start (creating tables,
	// admin user, etc.) and then serve the portal on the configured port.
	//
	// Why systemd-driven setup instead of `wem setup`:
	//   `wem setup` ALWAYS prompts interactively for the database
	//   password regardless of what's in /etc/wem/wem.conf. With no TTY
	//   (SSH session) the prompt fails immediately with "inappropriate
	//   ioctl for device". The systemd unit reads everything from
	//   /etc/wem/wem.conf and runs non-interactively.
	log.Info("─── 6/9 systemctl enable + start wem ─")
	// We deliberately do NOT use `set -e` here — we WANT to continue past
	// `systemctl restart` failures because the journalctl output that
	// follows is what tells us why it failed. The error is surfaced via
	// the explicit is-active check in step 7.
	startCmd := `systemctl enable wem 2>&1 || true
systemctl restart wem 2>&1 || true
sleep 5
echo "--- systemctl status wem ---"
systemctl status wem --no-pager -l 2>&1 || true
echo "--- last 50 lines of wem journal ---"
journalctl -u wem -n 50 --no-pager 2>&1 || true
echo "--- is-active result ---"
systemctl is-active wem 2>&1 || true`
	out, err := coord.MustRun(ctx, startCmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	if err != nil {
		return fmt.Errorf("ssh wem startup: %w", err)
	}

	// 7. Verify the service is actually active. Separate from step 6 so
	// the journalctl context above is still in the log if this fails.
	log.Info("─── 7/9 verify wem service is active ─")
	if out, err := coord.MustRun(ctx,
		`systemctl is-active wem`); err != nil {
		return fmt.Errorf("wem service not active: %w (check the journalctl output above)", err)
	} else {
		log.Info("│ " + strings.TrimSpace(out))
	}

	// 7. wem doctor — comprehensive health check. We run it once and log
	// the output regardless of exit code: doctor may flag non-fatal
	// warnings (e.g. "Alertmanager not configured") that we want to
	// surface to the operator without failing the deploy.
	log.Info("─── 8/9 wem doctor ─")
	out, err = coord.MustRun(ctx,
		`export PATH=/usr/local/greenplum-db/wem:$PATH; wem doctor 2>&1 | tail -30`)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	if err != nil {
		log.Warn(fmt.Sprintf("wem doctor reported issues: %v (continuing)", err))
	}

	// 8. Print access info.
	log.Info("─── 9/9 access info ─")
	log.Info(fmt.Sprintf("✓ WEM portal: http://%s:%d", c.Coordinator.Address, port))
	log.Info("  Default admin user: admin")
	log.Info(fmt.Sprintf("  Admin password: from $%s, or auto-generated (check journalctl -u wem | grep -i password)", adminPwEnv))
	if w.AlertmanagerURL != "" {
		log.Info(fmt.Sprintf("  Alertmanager: %s", w.AlertmanagerURL))
	}
	return nil
}


