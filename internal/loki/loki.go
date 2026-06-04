// Package loki installs and runs a Grafana Loki server (monolithic mode) on
// one cluster host. It is the `loki` pipeline step, inserted BETWEEN the
// `prometheus` and `collector` steps so that a log backend exists before the
// observability collector is configured.
//
// Pipeline position: after prometheus, before collector.
//
// Why this matters: the EDB `deploy-observability` tool (run by the collector
// step) performs a readiness gate against BOTH Prometheus and Loki and will
// not generate the alloy config unless both answer. A missing Loki therefore
// takes down metrics too, not just logs.
//
// What it does on the install host (default: the coordinator):
//  1. Detect CPU arch (amd64/arm64) for the release zip name.
//  2. Create the `loki` system user/group and data dirs.
//  3. Obtain the release zip — GitHub releases (latest redirect or pinned
//     version), or a pre-staged zip (air-gapped) when loki.zip_path is set.
//  4. Unzip and install the loki binary to /usr/local/bin/loki.
//  5. Render /etc/loki/loki-config.yaml (monolithic, filesystem storage,
//     schema v13 + tsdb — what Grafana Alloy requires).
//  6. Render + start the systemd unit.
//  7. Poll /ready until the server is up (Loki returns 503 until the
//     ingester is ready, which can take ~20-30s).
//  8. Optionally open the listen port in firewalld.
//
// Idempotent: re-running re-installs the binary, re-renders config + unit,
// and restarts the service.
//
// Requires: loki.enabled = true (auto-defaulted on when WEM is enabled and no
// loki block was supplied); `unzip` (installed by this step if missing); and
// outbound HTTPS to GitHub from the install host, OR a pre-staged zip via
// loki.zip_path for air-gapped sites.
package loki

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. Returns nil (skips quietly) when the loki
// block is absent or disabled.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if c.Loki == nil || !c.Loki.Enabled {
		log.Info("loki step disabled or not configured — skipping")
		return nil
	}
	l := c.Loki

	host := l.InstallHost
	if host == "" {
		host = c.Coordinator.Address
	}
	cli := pool.Get(host)
	if cli == nil {
		return fmt.Errorf("no SSH client for loki install_host %q (must be one of the cluster hosts)", host)
	}

	log.Info(fmt.Sprintf("==> loki: installing %s on %s (port %d, data %s)",
		l.Version, host, l.ListenPort, l.DataDir))

	// 1. Detect arch for the release zip.
	log.Info("─── 1/8 detect architecture ─")
	archOut, err := cli.MustRun(ctx, `uname -m`)
	if err != nil {
		return fmt.Errorf("uname -m: %w", err)
	}
	arch := zipArch(strings.TrimSpace(archOut))
	if arch == "" {
		return fmt.Errorf("unsupported CPU architecture %q (need x86_64/aarch64)", strings.TrimSpace(archOut))
	}
	log.Info(fmt.Sprintf("│ arch = %s", arch))

	zipName := fmt.Sprintf("loki-linux-%s.zip", arch)
	binName := fmt.Sprintf("loki-linux-%s", arch)

	// 2. System user + directories.
	log.Info("─── 2/8 create loki user + directories ─")
	mkCmd := fmt.Sprintf(`set -e
getent group loki >/dev/null || groupadd --system loki
id loki >/dev/null 2>&1 || useradd --system --no-create-home --shell /sbin/nologin -g loki loki
mkdir -p /etc/loki %[1]s/chunks %[1]s/rules
chown -R loki:loki %[1]s
# unzip is needed to unpack the release; install it if absent.
command -v unzip >/dev/null 2>&1 || (yum -y install unzip >/dev/null 2>&1 || dnf -y install unzip >/dev/null 2>&1) || true
echo "dirs ready"`, l.DataDir)
	if _, err := cli.MustRun(ctx, mkCmd); err != nil {
		return fmt.Errorf("create user/dirs: %w", err)
	}

	// 3. Obtain the zip.
	log.Info("─── 3/8 obtain loki release zip ─")
	if strings.TrimSpace(l.ZipPath) != "" {
		log.Info(fmt.Sprintf("│ using pre-staged zip %s", l.ZipPath))
		copyCmd := fmt.Sprintf(`set -e
test -f %[1]q || { echo "zip not found: %[1]s" >&2; exit 1; }
cp -f %[1]q /tmp/%[2]s
echo "staged /tmp/%[2]s"`, l.ZipPath, zipName)
		if _, err := cli.MustRun(ctx, copyCmd); err != nil {
			return fmt.Errorf("stage zip: %w", err)
		}
	} else {
		var url string
		if l.Version == "" || strings.EqualFold(l.Version, "latest") {
			// GitHub's latest-release redirect — no version pinning needed.
			url = fmt.Sprintf("https://github.com/grafana/loki/releases/latest/download/%s", zipName)
		} else {
			url = fmt.Sprintf("%s/v%s/%s", strings.TrimRight(l.DownloadBaseURL, "/"), l.Version, zipName)
		}
		log.Info(fmt.Sprintf("│ downloading %s", url))
		dlCmd := fmt.Sprintf(`set -e
curl -fL --retry 3 -o /tmp/%[1]s %[2]q
echo "downloaded $(du -h /tmp/%[1]s | cut -f1)"`, zipName, url)
		if out, err := cli.MustRun(ctx, dlCmd); err != nil {
			return fmt.Errorf("download loki (set loki.zip_path for air-gapped hosts): %w", err)
		} else {
			log.Info("│ " + strings.TrimSpace(out))
		}
	}

	// 4. Unzip + install binary.
	log.Info("─── 4/8 unzip + install binary ─")
	extractCmd := fmt.Sprintf(`set -e
cd /tmp
unzip -o /tmp/%[1]s >/dev/null
install -m 0755 /tmp/%[2]s /usr/local/bin/loki
rm -f /tmp/%[1]s /tmp/%[2]s
/usr/local/bin/loki --version 2>&1 | head -1`, zipName, binName)
	if out, err := cli.MustRun(ctx, extractCmd); err != nil {
		return fmt.Errorf("unzip/install: %w", err)
	} else {
		log.Info("│ " + strings.TrimSpace(out))
	}

	// 5. Render loki-config.yaml (monolithic; schema v13 + tsdb + filesystem).
	log.Info("─── 5/8 render /etc/loki/loki-config.yaml ─")
	lokiYML := fmt.Sprintf(`# Generated by whpg-deploy — do not edit by hand
auth_enabled: false
server:
  http_listen_port: %[1]d
  grpc_listen_port: 9096
  log_level: info
common:
  instance_addr: 127.0.0.1
  path_prefix: %[2]s
  storage:
    filesystem:
      chunks_directory: %[2]s/chunks
      rules_directory: %[2]s/rules
  replication_factor: 1
  ring:
    kvstore:
      store: inmemory
schema_config:
  configs:
    - from: 2020-10-24
      store: tsdb
      object_store: filesystem
      schema: v13
      index:
        prefix: index_
        period: 24h
ruler:
  alertmanager_url: http://localhost:9093
`, l.ListenPort, l.DataDir)
	if err := cli.Put(ctx, []byte(lokiYML), "/etc/loki/loki-config.yaml", "0644"); err != nil {
		return fmt.Errorf("write loki-config.yaml: %w", err)
	}
	if _, err := cli.MustRun(ctx, `chown -R loki:loki /etc/loki`); err != nil {
		return fmt.Errorf("chown loki config: %w", err)
	}

	// 6. Render the systemd unit.
	log.Info("─── 6/8 render /etc/systemd/system/loki.service ─")
	unit := `# Generated by whpg-deploy — do not edit by hand
[Unit]
Description=Grafana Loki
Wants=network-online.target
After=network-online.target

[Service]
User=loki
Group=loki
Type=simple
Restart=on-failure
RestartSec=5
ExecStart=/usr/local/bin/loki -config.file=/etc/loki/loki-config.yaml

[Install]
WantedBy=multi-user.target
`
	if err := cli.Put(ctx, []byte(unit), "/etc/systemd/system/loki.service", "0644"); err != nil {
		return fmt.Errorf("write loki.service: %w", err)
	}

	// 7. Enable + start + readiness poll.
	log.Info("─── 7/8 enable + start loki ─")
	if _, err := cli.MustRun(ctx,
		`systemctl daemon-reload && systemctl enable loki 2>&1 | tail -2 && systemctl restart loki`); err != nil {
		return fmt.Errorf("start loki: %w", err)
	}

	// Loki's /ready returns 503 until the ingester is up — poll up to 60s.
	ready := false
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		out, err := cli.MustRun(ctx,
			fmt.Sprintf(`curl -fsS -o /dev/null -w '%%{http_code}' http://localhost:%d/ready 2>/dev/null || true`, l.ListenPort))
		if err == nil && strings.TrimSpace(out) == "200" {
			ready = true
			break
		}
		time.Sleep(3 * time.Second)
	}
	if !ready {
		j, _ := cli.MustRun(ctx, `journalctl -u loki -n 30 --no-pager 2>&1`)
		for _, line := range strings.Split(strings.TrimRight(j, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Warn("│ " + line)
			}
		}
		return fmt.Errorf("loki did not become ready on %s:%d within 60s", host, l.ListenPort)
	}
	log.Info(fmt.Sprintf("│ loki ready at http://%s:%d", host, l.ListenPort))

	// 8. Optional firewall.
	log.Info("─── 8/8 firewall ─")
	if l.OpenFirewallPort {
		fwCmd := fmt.Sprintf(`if systemctl is-active --quiet firewalld; then
  firewall-cmd --permanent --add-port=%d/tcp >/dev/null 2>&1 || true
  firewall-cmd --reload >/dev/null 2>&1 || true
  echo "opened %d/tcp in firewalld"
else
  echo "firewalld not active — nothing to open"
fi`, l.ListenPort, l.ListenPort)
		if out, err := cli.MustRun(ctx, fwCmd); err == nil {
			log.Info("│ " + strings.TrimSpace(out))
		}
	} else {
		log.Info("│ open_firewall_port=false — skipping")
	}

	log.Info(fmt.Sprintf("✓ loki deployed: http://%s:%d", host, l.ListenPort))
	log.Info(fmt.Sprintf("  push endpoint: http://%s:%d/loki/api/v1/push", host, l.ListenPort))
	return nil
}

// zipArch maps `uname -m` output to the arch token used in Loki release zip
// names. Returns "" for unsupported architectures.
func zipArch(unameM string) string {
	switch unameM {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return ""
	}
}
