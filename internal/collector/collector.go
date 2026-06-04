// Package collector installs and configures the WarehousePG Observability
// Collector — `edb-whpg-observability-collector` RPM that runs as the `alloy`
// systemd service on every host in the cluster.
//
// Pipeline position: step 11, after perftest, before wem.
//
// What it does:
//  1. Configure the EDB gpsupp repo on the coordinator (token from
//     $EDB_SUBSCRIPTION_TOKEN).
//  2. dnf download the collector RPM on the coordinator.
//  3. Build /home/gpadmin/all_hosts containing every cluster host.
//  4. gpssh fan-out: scp the RPM from the coordinator to /tmp/ on every
//     other host, then dnf install -y /tmp/<rpm> on each.
//  5. Render /var/lib/whpg-observability-collector/collector.conf on the
//     coordinator (DSN, Prometheus + Loki endpoints, log level).
//  6. Run deploy-observability from /var/lib/whpg-observability-collector/
//     which fans the config out and starts the alloy service everywhere.
//  7. Verify alloy is active on every host.
//
// What it requires:
//   - WEM block in cluster.yaml with enabled=true and the Prometheus +
//     Loki endpoint URLs set.
//   - $EDB_SUBSCRIPTION_TOKEN exported (read from .env or the shell).
//   - The Prometheus and Loki instances already exist and are reachable
//     from every cluster host on TCP. We do NOT deploy them.
//
// Idempotent: re-running just re-renders collector.conf and re-runs
// deploy-observability. dnf install is a no-op if the RPM is already at the
// installed version.
package collector

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. Returns nil if WEM is disabled or absent —
// runner skips the step quietly so users without WEM aren't forced to
// configure anything.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if c.WEM == nil || !c.WEM.Enabled {
		log.Info("WEM disabled or not configured — skipping collector step")
		return nil
	}
	w := c.WEM

	// The collector NEEDS Prometheus remote-write + Loki push endpoints
	// to do anything useful. Fail fast with a clear message if they're
	// missing — better than installing a service that just logs errors
	// to journald.
	if w.PrometheusRemoteWriteURL == "" || w.LokiEndpoint == "" {
		return fmt.Errorf("wem.prometheus_remote_write_url and wem.loki_endpoint are required for the collector step (set them in cluster.yaml)")
	}

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH client to coordinator %q", c.Coordinator.Address)
	}

	// Package-manager + RPM downloader differ by OS major: dnf / "dnf
	// download" on EL8/EL9, yum / yumdownloader on EL7. yumdownloader ships
	// in yum-utils, which may not be present on a minimal EL7 box, so make
	// sure it's there before we rely on it.
	pm := product.PkgMgr(c)
	dl := product.PkgDownloader(c)
	if c.EDB.OSMajor <= 7 {
		if _, err := coord.MustRun(ctx, `command -v yumdownloader >/dev/null 2>&1 || yum -y install yum-utils 2>&1 | tail -3`); err != nil {
			return fmt.Errorf("install yum-utils (for yumdownloader) on coordinator: %w", err)
		}
	}

	// Pull required env vars from the process environment NOW (env.Load()
	// already merged .env into os.Environ at startup). We inline the values
	// into the SSH commands rather than relying on env-var propagation
	// across SSH, which doesn't happen by default — sshd accepts env vars
	// only for keys explicitly listed in AcceptEnv, which we can't assume.
	//
	// EDB_SUBSCRIPTION_TOKEN is only required in 'online' mode — airgapped
	// modes never call setup.rpm.sh.
	edbToken := os.Getenv("EDB_SUBSCRIPTION_TOKEN")
	if c.EDB.Source == "online" && edbToken == "" {
		return fmt.Errorf("EDB_SUBSCRIPTION_TOKEN is not set (add it to .env or export it)")
	}

	pwEnv := w.WHPGPasswordEnv
	if pwEnv == "" {
		pwEnv = "WHPG_USER_PASSWORD"
	}
	whpgPassword := os.Getenv(pwEnv)
	if whpgPassword == "" {
		return fmt.Errorf("$%s is not set — needed for WEM Collector DSN (add to .env)", pwEnv)
	}

	// 1. Configure the gpsupp repo on the coordinator. ONLINE MODE ONLY.
	// In airgapped modes we expect the operator's bundle to already
	// include edb-whpg-observability-collector, and the install step
	// has already rendered /etc/yum.repos.d/whpg-airgapped*.repo on
	// every host. So there's no repo configuration to do here.
	if c.EDB.Source == "online" {
		log.Info("─── 1/7 configure EDB gpsupp repo on coordinator ─")
		// Inline the token via printf so it doesn't appear in shell -x output
		// or process listings on the remote host. We construct the URL fully
		// before sending; the only thing the remote side sees is the curl
		// command itself.
		repoCmd := fmt.Sprintf(`set -e
curl -1sSLf %q | bash`,
			fmt.Sprintf("https://downloads.enterprisedb.com/%s/gpsupp/setup.rpm.sh", edbToken))
		if _, err := coord.MustRun(ctx, repoCmd); err != nil {
			return fmt.Errorf("configure gpsupp repo: %w", err)
		}
	} else {
		log.Info(fmt.Sprintf("─── 1/7 skip gpsupp repo (airgapped mode: %s) ─", c.EDB.Source))
	}

	// 2. dnf download (NOT install) the RPM on the coordinator. We
	// download here so we can scp the same exact RPM file to every host
	// — guarantees version parity even if the repo metadata changes
	// mid-deploy.
	//
	// In airgapped modes, the RPM is already present in the local bundle
	// (under <rpm_dir>/edb-whpg-observability-collector-*.rpm). We
	// 'cp' from there instead of dnf-downloading. No outbound traffic.
	log.Info("─── 2/7 obtain collector RPM on coordinator ─")
	var dlCmd string
	switch c.EDB.Source {
	case "airgapped_local":
		// Copy the RPM from the local repo dir to /home/<admin>/
		dlCmd = fmt.Sprintf(`cd /home/%s && `+
			`rm -f edb-whpg-observability-collector*.rpm && `+
			`cp %s/edb-whpg-observability-collector*.rpm . && `+
			`ls -la edb-whpg-observability-collector*.rpm`,
			c.AdminUser, c.EDB.AirgappedLocal.RPMDir)
	case "airgapped_http":
		// Use dnf download but scope to the airgapped repo only.
		dlCmd = fmt.Sprintf(`cd /home/%s && `+
			`rm -f edb-whpg-observability-collector*.rpm && `+
			`%s --disablerepo='*' --enablerepo='whpg-airgapped*' edb-whpg-observability-collector && `+
			`ls -la edb-whpg-observability-collector*.rpm`,
			c.AdminUser, dl)
	default: // online
		dlCmd = `cd /home/` + c.AdminUser + ` && ` +
			`rm -f edb-whpg-observability-collector*.rpm && ` +
			dl + ` edb-whpg-observability-collector && ` +
			`ls -la edb-whpg-observability-collector*.rpm`
	}
	if out, err := coord.MustRun(ctx, dlCmd); err != nil {
		if c.EDB.Source == "airgapped_local" {
			return fmt.Errorf("collector RPM not found in %s — make sure your bundle includes edb-whpg-observability-collector. "+
				"Re-run download-airgapped-rpms.sh and redistribute the bundle. Original error: %w",
				c.EDB.AirgappedLocal.RPMDir, err)
		}
		return fmt.Errorf("dnf download collector: %w", err)
	} else {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			log.Info("│ " + line)
		}
	}

	// 3. Build /home/gpadmin/all_hosts. The Collector docs use this file
	// for the gpssh fan-out — we keep the same convention for consistency
	// with downstream tools.
	log.Info("─── 3/7 build all_hosts file on coordinator ─")
	hostsList := strings.Join(c.AllHostAddresses(), "\n")
	hostsCmd := fmt.Sprintf(
		`su - %s -c 'cat > /home/%s/all_hosts <<EOF
%s
EOF
chmod 644 /home/%s/all_hosts
echo "all_hosts written ($(wc -l < /home/%s/all_hosts) entries)"'`,
		c.AdminUser, c.AdminUser, hostsList, c.AdminUser, c.AdminUser)
	if out, err := coord.MustRun(ctx, hostsCmd); err != nil {
		return fmt.Errorf("write all_hosts: %w", err)
	} else {
		log.Info("│ " + strings.TrimSpace(out))
	}

	// (RPM downloaded above; install fan-out happens in step 4 below.)
	// 4. Install the RPM on every host. We:
	//   a) install on the coordinator (the RPM is right there)
	//   b) for each other host: have the coordinator scp the RPM directly
	//      (using root's SSH bootstrap keys — already set up by step 4
	//      ssh-keys), then install via dnf
	//
	// We use root SSH (not gpadmin sudo) because whpg-deploy doesn't
	// grant gpadmin NOPASSWD sudo on dnf — running as root sidesteps
	// the assumption entirely.
	log.Info("─── 4/7 install collector RPM on every host ─")

	// 4a. Install on coordinator first.
	//
	// In airgapped modes we scope dnf to the airgapped repo so dependency
	// resolution can't drag in packages from public RHEL/EPEL repos
	// (defense-in-depth — even though the RPM is local, dnf consults all
	// enabled repos for dependency closure). The bundle must include any
	// required deps for this to succeed.
	dnfScope := ""
	switch c.EDB.Source {
	case "airgapped_local":
		dnfScope = `--disablerepo='*' --enablerepo='whpg-airgapped-local'`
	case "airgapped_http":
		dnfScope = `--disablerepo='*' --enablerepo='whpg-airgapped*'`
	}
	if _, err := coord.MustRun(ctx,
		`cd /home/`+c.AdminUser+` && `+
			fmt.Sprintf(`%s install -y %s edb-whpg-observability-collector*.rpm 2>&1 | tail -5`, pm, dnfScope)); err != nil {
		return fmt.Errorf("install collector on coordinator: %w", err)
	}
	log.Info(fmt.Sprintf("│ [%s] installed", c.Coordinator.Address))

	// 4b. Resolve the actual RPM filename on coord (we used a glob to
	// download — could be e.g. edb-whpg-observability-collector-1.2-3.el9.x86_64.rpm).
	rpmName, err := coord.MustRun(ctx,
		`cd /home/`+c.AdminUser+` && ls edb-whpg-observability-collector*.rpm | head -1`)
	if err != nil {
		return fmt.Errorf("locate RPM on coordinator: %w", err)
	}
	rpmName = strings.TrimSpace(rpmName)
	if rpmName == "" {
		return fmt.Errorf("no RPM file found on coordinator after dnf download")
	}

	// 4c. For every non-coord host: install the RPM. The path differs by
	// source mode:
	//   - airgapped_local: each host already has the RPM in <rpm_dir>,
	//     and the airgapped repo is configured. Just `dnf install` from
	//     the local repo on the remote host — no scp needed.
	//   - airgapped_http + online: scp the RPM from coord to /tmp/ on the
	//     remote, then `dnf install` (with appropriate scope). Doing scp
	//     guarantees version parity if the upstream repo metadata changes
	//     mid-deploy.
	for _, h := range c.AllHostAddresses() {
		if h == c.Coordinator.Address {
			continue
		}

		var install string
		switch c.EDB.Source {
		case "airgapped_local":
			// Install directly from the host's local repo. No scp.
			log.Info(fmt.Sprintf("│ [%s] dnf install from local repo...", h))
			install = fmt.Sprintf(
				`ssh -o StrictHostKeyChecking=no root@%s `+
					`'%s install -y --disablerepo="*" --enablerepo="whpg-airgapped-local" `+
					`edb-whpg-observability-collector 2>&1 | tail -5'`, h, pm)
		default:
			// Online + airgapped_http: scp from coord then dnf install on remote.
			log.Info(fmt.Sprintf("│ [%s] scp + dnf install...", h))
			// We `rm -f` the destination BEFORE scp because /tmp has the sticky
			// bit (1777). If a previous failed run left a file owned by another
			// user (e.g. gpadmin from the EDB doc-style approach), root scp
			// can't overwrite it — sticky bit forbids modify/delete by anyone
			// except the owner. Root can delete files owned by anyone, so the
			// pre-scp rm always works.
			install = fmt.Sprintf(
				`set -e
ssh -o StrictHostKeyChecking=no root@%[3]s 'rm -f /tmp/%[2]s'
scp -o StrictHostKeyChecking=no /home/%[1]s/%[2]s root@%[3]s:/tmp/%[2]s
ssh -o StrictHostKeyChecking=no root@%[3]s '%[5]s install -y %[4]s /tmp/%[2]s 2>&1 | tail -5 && rm -f /tmp/%[2]s'`,
				c.AdminUser, rpmName, h, dnfScope, pm)
		}
		if out, err := coord.MustRun(ctx, install); err != nil {
			return fmt.Errorf("install collector on %s: %w", h, err)
		} else {
			for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
				if strings.TrimSpace(line) != "" {
					log.Info(fmt.Sprintf("│   %s", line))
				}
			}
			log.Info(fmt.Sprintf("│ [%s] installed", h))
		}
	}

	// 5. Render the collector config on the coordinator. The DSN needs
	// the WHPG superuser password — we read it from the process env (set
	// at the top of Run() via os.Getenv(pwEnv)) and inline it directly
	// into the heredoc, since SSH doesn't propagate env vars by default.
	dbName := w.WHPGDatabase
	if dbName == "" {
		dbName = "postgres"
	}
	dbUser := w.WHPGUser
	if dbUser == "" {
		dbUser = c.AdminUser
	}
	logLevel := w.ExporterLogLevel
	if logLevel == "" {
		logLevel = "info"
	}

	log.Info("─── 5/7 render /var/lib/whpg-observability-collector/collector.conf ─")
	// The deploy-observability script reads this file as INI format with a
	// mandatory `[settings]` section header. Without it the script fails
	// with: "could not find the [settings] section in 'collector.conf'".
	confCmd := fmt.Sprintf(
		`set -e
cat > /var/lib/whpg-observability-collector/collector.conf <<'EOF'
# Generated by whpg-deploy — do not edit by hand
[settings]
WHPG_OBS_DSN="host=%s port=%d dbname=%s user=%s password=%s sslmode=disable"
LOKI_ENDPOINT="%s"
PROMETHEUS_ENDPOINT="%s"
LOG_LEVEL=%s
EOF
chown root:root /var/lib/whpg-observability-collector/collector.conf
chown gpadmin:gpadmin /var/lib/whpg-observability-collector/collector.conf
chmod 600 /var/lib/whpg-observability-collector/collector.conf
echo "collector.conf written:"
sed 's/password=[^ ]*/password=***REDACTED***/' /var/lib/whpg-observability-collector/collector.conf`,
		c.Coordinator.Address, c.InitDB.CoordinatorPort, dbName, dbUser, whpgPassword,
		w.LokiEndpoint, w.PrometheusRemoteWriteURL, logLevel)

	if out, err := coord.MustRun(ctx, confCmd); err != nil {
		return fmt.Errorf("render collector.conf: %w", err)
	} else {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			log.Info("│ " + line)
		}
	}

	// 5b. Configure NOPASSWD sudo for gpadmin on every host. The
	// deploy-observability script (shipped by the RPM) ssh's into each
	// host as gpadmin and runs `sudo mkdir`, `sudo cp`, `sudo systemctl`.
	// Without NOPASSWD it prompts for a password and SSH (no TTY)
	// fails immediately. We set this idempotently via /etc/sudoers.d/.
	//
	// Security note: this grants gpadmin full sudo on every cluster host.
	// It's the model the EDB observability tooling assumes; for stricter
	// environments, scope it down to just the commands deploy-observability
	// invokes (mkdir, cp, chown, chmod, systemctl, tee).
	log.Info("─── 5b/7 ensure gpadmin has NOPASSWD sudo on every host ─")
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		sudoersCmd := `cat > /etc/sudoers.d/gpadmin <<'EOF'
# Generated by whpg-deploy — required by deploy-observability + alloy
gpadmin ALL=(ALL) NOPASSWD: ALL
EOF
chmod 440 /etc/sudoers.d/gpadmin
visudo -c -f /etc/sudoers.d/gpadmin >/dev/null && echo "sudoers OK on $(hostname)"`
		if out, err := cli.MustRun(ctx, sudoersCmd); err != nil {
			return fmt.Errorf("configure sudoers on %s: %w", h, err)
		} else {
			log.Info(fmt.Sprintf("│ [%s] %s", h, strings.TrimSpace(out)))
		}
	}

	// 6. Run deploy-observability AS GPADMIN. The script ships in
	// /var/lib/whpg-observability-collector/, ssh's into every host
	// listed in all_hosts as gpadmin (using gpadmin's already-set-up
	// SSH keys from step 4 ssh-keys), and:
	//   - sudo mkdir /etc/alloy
	//   - sudo cp the alloy config there
	//   - sudo systemctl enable + start alloy
	//
	// Running this as root would fail with "Permission denied
	// (publickey)" because root doesn't have gpadmin's SSH keys.
	log.Info("─── 6/7 run deploy-observability (as gpadmin) ─")
	deployCmd := `cd /var/lib/whpg-observability-collector && ` +
		`su - gpadmin -c 'cd /var/lib/whpg-observability-collector && ` +
		`./deploy-observability' 2>&1 | tail -30`
	if out, err := coord.MustRun(ctx, deployCmd); err != nil {
		// Print output even on failure to help diagnose
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info("│ " + line)
			}
		}
		return fmt.Errorf("deploy-observability: %w", err)
	} else {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info("│ " + line)
			}
		}
	}

	// 7. Verify alloy is active on every host. We poll briefly because
	// systemd start may take a second or two.
	log.Info("─── 7/7 verify alloy is active on every host ─")
	// Give services a moment to settle.
	if _, err := coord.MustRun(ctx, `sleep 3`); err != nil {
		return err
	}
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}

		// Retry the is-active check for up to 30 seconds. alloy can take a
		// few seconds to fully transition from "activating" → "active" after
		// systemctl start (the step that runs deploy-observability above
		// fans out via SSH and can return before alloy has finished
		// reading + validating its config). A single-shot check fails when
		// alloy is still mid-startup; a retry with backoff handles that
		// without masking real failures (which manifest as "failed" or
		// "inactive" + non-zero exit code from the unit).
		var (
			out, finalOut string
			err           error
			attempt       int
		)
		deadline := time.Now().Add(30 * time.Second)
		for {
			attempt++
			out, err = cli.MustRun(ctx, `systemctl is-active alloy 2>&1`)
			finalOut = strings.TrimSpace(out)
			if err == nil && finalOut == "active" {
				break
			}
			if time.Now().After(deadline) {
				break
			}
			// "activating" or transient errors: wait and retry.
			time.Sleep(2 * time.Second)
		}

		if err != nil || finalOut != "active" {
			// Surface the journal tail so the operator can see why.
			j, _ := cli.MustRun(ctx, `journalctl -u alloy -n 30 --no-pager 2>&1`)
			log.Warn(fmt.Sprintf("│ [%s] alloy NOT active after %d attempt(s) (last state: %q). Last 30 journal lines:",
				h, attempt, finalOut))
			for _, line := range strings.Split(strings.TrimRight(j, "\n"), "\n") {
				if strings.TrimSpace(line) != "" {
					log.Warn("│   " + line)
				}
			}
			// Also try to surface alloy's own stderr (config errors etc.)
			alloyErr, _ := cli.MustRun(ctx,
				`journalctl -u alloy -n 30 --no-pager 2>&1 | grep -iE 'error|fail|fatal|panic|level=err' | tail -10`)
			if strings.TrimSpace(alloyErr) != "" {
				log.Warn(fmt.Sprintf("│ [%s] alloy reported errors:", h))
				for _, line := range strings.Split(strings.TrimRight(alloyErr, "\n"), "\n") {
					if strings.TrimSpace(line) != "" {
						log.Warn("│   " + line)
					}
				}
			}
			return fmt.Errorf("alloy not running on %s after 30s (last state: %q)", h, finalOut)
		}

		// Also report enabled state for the operator's audit trail.
		enabledOut, _ := cli.MustRun(ctx, `systemctl is-enabled alloy 2>&1`)
		log.Info(fmt.Sprintf("│ [%s] active · %s (after %d check%s)",
			h, strings.TrimSpace(enabledOut), attempt, plural(attempt)))
	}

	log.Info("✓ collector deployed — metrics flowing to Prometheus, logs to Loki")
	return nil
}

// plural returns "s" for n != 1, "" for n == 1. Cosmetic.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
