// Package prometheus installs and runs a Prometheus server on one cluster
// host. It is the `prometheus` pipeline step, inserted BEFORE `collector`
// and `wem` so that a metrics backend exists before the observability
// collector starts remote-writing and before Enterprise Manager tries to
// query it.
//
// Pipeline position: after perftest, before collector.
//
// What it does on the install host (default: the coordinator):
//  1. Detect the CPU arch (amd64 / arm64) for the release tarball name.
//  2. Create the `prometheus` system user/group and the config + data dirs.
//  3. Obtain the release tarball — download from GitHub releases, or copy a
//     pre-staged tarball (air-gapped) when prometheus.tarball_path is set.
//  4. Extract it to /opt/prometheus-<ver>, symlink /opt/prometheus, and place
//     the prometheus + promtool binaries on PATH at /usr/local/bin.
//  5. Render /etc/prometheus/prometheus.yml (global scrape interval + a
//     self-scrape job).
//  6. Render /etc/systemd/system/prometheus.service with the remote-write
//     receiver enabled (so the WHPG collector can push metrics) and the
//     configured retention + listen address.
//  7. daemon-reload, enable --now, and poll /-/ready until the server is up.
//  8. Optionally open the listen port in firewalld.
//
// Idempotent: re-running re-extracts only if the version changed, always
// re-renders config + unit, and restarts the service.
//
// What it requires:
//   - prometheus.enabled = true in cluster.yaml (auto-defaulted on when WEM
//     is enabled and no prometheus block was supplied).
//   - Outbound HTTPS to GitHub from the install host, OR a pre-staged
//     tarball referenced by prometheus.tarball_path for air-gapped sites.
package prometheus

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. Returns nil (skips quietly) when the
// prometheus block is absent or disabled.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if c.Prometheus == nil || !c.Prometheus.Enabled {
		log.Info("prometheus step disabled or not configured — skipping")
		return nil
	}
	p := c.Prometheus

	host := p.InstallHost
	if host == "" {
		host = c.Coordinator.Address
	}
	cli := pool.Get(host)
	if cli == nil {
		return fmt.Errorf("no SSH client for prometheus install_host %q (must be one of the cluster hosts)", host)
	}

	remoteWrite := p.EnableRemoteWriteReceiver == nil || *p.EnableRemoteWriteReceiver

	log.Info(fmt.Sprintf("==> prometheus: installing v%s on %s (port %d, retention %s, remote-write=%v)",
		p.Version, host, p.ListenPort, p.RetentionTime, remoteWrite))

	// 1. Detect arch for the release tarball.
	log.Info("─── 1/8 detect architecture ─")
	archOut, err := cli.MustRun(ctx, `uname -m`)
	if err != nil {
		return fmt.Errorf("uname -m: %w", err)
	}
	arch := tarballArch(strings.TrimSpace(archOut))
	if arch == "" {
		return fmt.Errorf("unsupported CPU architecture %q (need x86_64/aarch64)", strings.TrimSpace(archOut))
	}
	log.Info(fmt.Sprintf("│ arch = %s", arch))

	tarName := fmt.Sprintf("prometheus-%s.linux-%s.tar.gz", p.Version, arch)
	extractedDir := fmt.Sprintf("prometheus-%s.linux-%s", p.Version, arch)

	// 2. System user + directories.
	log.Info("─── 2/8 create prometheus user + directories ─")
	mkCmd := fmt.Sprintf(`set -e
getent group prometheus >/dev/null || groupadd --system prometheus
id prometheus >/dev/null 2>&1 || useradd --system --no-create-home --shell /sbin/nologin -g prometheus prometheus
mkdir -p /etc/prometheus %[1]s
chown -R prometheus:prometheus /etc/prometheus %[1]s
echo "dirs ready"`, p.DataDir)
	if _, err := cli.MustRun(ctx, mkCmd); err != nil {
		return fmt.Errorf("create user/dirs: %w", err)
	}

	// 3. Obtain the tarball.
	log.Info("─── 3/8 obtain prometheus tarball ─")
	if strings.TrimSpace(p.TarballPath) != "" {
		// Air-gapped: copy the pre-staged tarball into /tmp for extraction.
		log.Info(fmt.Sprintf("│ using pre-staged tarball %s", p.TarballPath))
		copyCmd := fmt.Sprintf(`set -e
test -f %[1]q || { echo "tarball not found: %[1]s" >&2; exit 1; }
cp -f %[1]q /tmp/%[2]s
echo "staged /tmp/%[2]s"`, p.TarballPath, tarName)
		if _, err := cli.MustRun(ctx, copyCmd); err != nil {
			return fmt.Errorf("stage tarball: %w", err)
		}
	} else {
		url := fmt.Sprintf("%s/v%s/%s",
			strings.TrimRight(p.DownloadBaseURL, "/"), p.Version, tarName)
		log.Info(fmt.Sprintf("│ downloading %s", url))
		// -L follow redirects (GitHub releases redirect to a CDN), --fail
		// so a 404 (bad version) is a hard error rather than an HTML body
		// that later fails to untar with a confusing message.
		dlCmd := fmt.Sprintf(`set -e
curl -fL --retry 3 -o /tmp/%[1]s %[2]q
echo "downloaded $(du -h /tmp/%[1]s | cut -f1)"`, tarName, url)
		if out, err := cli.MustRun(ctx, dlCmd); err != nil {
			return fmt.Errorf("download prometheus (set prometheus.tarball_path for air-gapped hosts): %w", err)
		} else {
			log.Info("│ " + strings.TrimSpace(out))
		}
	}

	// 4. Extract + install binaries.
	log.Info("─── 4/8 extract + install binaries ─")
	extractCmd := fmt.Sprintf(`set -e
rm -rf /opt/%[1]s
tar -xzf /tmp/%[2]s -C /opt/
ln -sfn /opt/%[1]s /opt/prometheus
install -m 0755 /opt/%[1]s/prometheus /usr/local/bin/prometheus
install -m 0755 /opt/%[1]s/promtool   /usr/local/bin/promtool
# Seed the default console assets if the package ships them.
if [ -d /opt/%[1]s/consoles ]; then
  cp -rf /opt/%[1]s/consoles /opt/%[1]s/console_libraries /etc/prometheus/ 2>/dev/null || true
fi
chown -R prometheus:prometheus /etc/prometheus
rm -f /tmp/%[2]s
/usr/local/bin/prometheus --version 2>&1 | head -1`, extractedDir, tarName)
	if out, err := cli.MustRun(ctx, extractCmd); err != nil {
		return fmt.Errorf("extract/install: %w", err)
	} else {
		log.Info("│ " + strings.TrimSpace(out))
	}

	// 5. Render prometheus.yml.
	log.Info("─── 5/8 render /etc/prometheus/prometheus.yml ─")
	promYML := fmt.Sprintf(`# Generated by whpg-deploy — do not edit by hand
global:
  scrape_interval: %s
  evaluation_interval: %s

scrape_configs:
  - job_name: prometheus
    static_configs:
      - targets: ['localhost:%d']
`, p.ScrapeInterval, p.ScrapeInterval, p.ListenPort)
	if err := cli.Put(ctx, []byte(promYML), "/etc/prometheus/prometheus.yml", "0644"); err != nil {
		return fmt.Errorf("write prometheus.yml: %w", err)
	}
	if _, err := cli.MustRun(ctx, `chown prometheus:prometheus /etc/prometheus/prometheus.yml`); err != nil {
		return fmt.Errorf("chown prometheus.yml: %w", err)
	}

	// 6. Render the systemd unit.
	log.Info("─── 6/8 render /etc/systemd/system/prometheus.service ─")
	rwFlag := ""
	if remoteWrite {
		rwFlag = " \\\n  --web.enable-remote-write-receiver"
	}
	unit := fmt.Sprintf(`# Generated by whpg-deploy — do not edit by hand
[Unit]
Description=Prometheus
Wants=network-online.target
After=network-online.target

[Service]
User=prometheus
Group=prometheus
Type=simple
Restart=on-failure
ExecStart=/usr/local/bin/prometheus \
  --config.file=/etc/prometheus/prometheus.yml \
  --storage.tsdb.path=%s \
  --storage.tsdb.retention.time=%s \
  --web.listen-address=0.0.0.0:%d%s

[Install]
WantedBy=multi-user.target
`, p.DataDir, p.RetentionTime, p.ListenPort, rwFlag)
	if err := cli.Put(ctx, []byte(unit), "/etc/systemd/system/prometheus.service", "0644"); err != nil {
		return fmt.Errorf("write prometheus.service: %w", err)
	}

	// 7. Enable + start + readiness poll.
	log.Info("─── 7/8 enable + start prometheus ─")
	if _, err := cli.MustRun(ctx,
		`systemctl daemon-reload && systemctl enable prometheus 2>&1 | tail -2 && systemctl restart prometheus`); err != nil {
		return fmt.Errorf("start prometheus: %w", err)
	}

	ready := false
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := cli.MustRun(ctx,
			fmt.Sprintf(`curl -fsS -o /dev/null -w '%%{http_code}' http://localhost:%d/-/ready 2>/dev/null || true`, p.ListenPort))
		if err == nil && strings.TrimSpace(out) == "200" {
			ready = true
			break
		}
		time.Sleep(2 * time.Second)
	}
	if !ready {
		j, _ := cli.MustRun(ctx, `journalctl -u prometheus -n 30 --no-pager 2>&1`)
		for _, line := range strings.Split(strings.TrimRight(j, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Warn("│ " + line)
			}
		}
		return fmt.Errorf("prometheus did not become ready on %s:%d within 30s", host, p.ListenPort)
	}
	log.Info(fmt.Sprintf("│ prometheus ready at http://%s:%d", host, p.ListenPort))

	// 8. Optional firewall.
	log.Info("─── 8/8 firewall ─")
	if p.OpenFirewallPort {
		fwCmd := fmt.Sprintf(`if systemctl is-active --quiet firewalld; then
  firewall-cmd --permanent --add-port=%d/tcp >/dev/null 2>&1 || true
  firewall-cmd --reload >/dev/null 2>&1 || true
  echo "opened %d/tcp in firewalld"
else
  echo "firewalld not active — nothing to open"
fi`, p.ListenPort, p.ListenPort)
		if out, err := cli.MustRun(ctx, fwCmd); err == nil {
			log.Info("│ " + strings.TrimSpace(out))
		}
	} else {
		log.Info("│ open_firewall_port=false — skipping")
	}

	log.Info(fmt.Sprintf("✓ prometheus deployed: http://%s:%d", host, p.ListenPort))
	if remoteWrite {
		log.Info(fmt.Sprintf("  remote-write receiver: http://%s:%d/api/v1/write", host, p.ListenPort))
	}
	return nil
}

// tarballArch maps `uname -m` output to the arch token used in Prometheus
// release tarball names. Returns "" for unsupported architectures.
func tarballArch(unameM string) string {
	switch unameM {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return ""
	}
}
