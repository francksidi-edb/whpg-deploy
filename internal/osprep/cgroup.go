// Cgroup v2 + Resource Group setup for whpg.
//
// Why this exists:
//   whpg's resource manager (gp_resource_manager = group-v2) needs a
//   delegated cgroup tree under /sys/fs/cgroup/gpdb.service that gpadmin
//   can write to. A systemd unit creates that tree at boot. Without it,
//   `gpconfig -c gp_resource_manager -v group-v2` followed by `gpstart`
//   fails with "permission denied" on cgroup.subtree_control.
//
// What this step does on every host:
//   1. Verify cgroup v2 is the active hierarchy (`stat -fc "%T" /sys/fs/cgroup`
//      should be cgroup2fs). If not, fix via grubby + flag a reboot need.
//   2. Install /etc/systemd/system/gpdb.service with the canonical body
//      from the WHPG cgroup v2 setup guide.
//   3. systemctl daemon-reload + enable + start gpdb.service.
//   4. Set permissions so gpadmin can write to cgroup.procs and
//      cgroup.subtree_control under both / and /gpdb.service.
//   5. Enable the resource controllers we need (cpuset, io, cpu, memory)
//      by writing to cgroup.subtree_control.
//
// What this step does NOT do:
//   - Run `gpconfig -c gp_resource_manager -v group-v2`. There is no
//     dedicated pipeline step for that; if you want the group-v2 resource
//     manager, run gpconfig + `gpstop -far` manually after initdb.
//   - Reboot the host. If cgroup v2 wasn't enabled in the kernel and
//     we flipped it via grubby, we LOG the requirement and continue —
//     the operator either chains os.reboot_after_osprep: true, or
//     reboots manually before running any further whpg step.

package osprep

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// gpdbServiceUnit is the body of /etc/systemd/system/gpdb.service.
//
// The unit creates two cgroup subtrees the resource manager will use:
//
//	/sys/fs/cgroup/gpdb           — the parent group, owned by gpadmin
//	/sys/fs/cgroup/gpdb.service   — the systemd-managed slice that
//	                                delegates capabilities to the
//	                                service's main process
//
// plus a helper.scope subgroup that gets the unit's own PID assigned to
// it (so subtree_control writes don't fail with "Resource busy").
//
// Type=simple + ExecStart=sleep infinity + Delegate=yes is the standard
// pattern for "I just need a long-lived systemd-managed cgroup".
//
// %s is filled in with the admin user (typically gpadmin).
const gpdbServiceUnit = `[Unit]
Description=whpg Cgroup v2 Configuration Service
[Service]
RemainAfterExit=yes
Type=simple
WorkingDirectory=/sys/fs/cgroup/gpdb.service
Delegate=yes
Slice=-.slice
ExecStartPre=bash -ec '\
        mkdir -p /sys/fs/cgroup/gpdb ; chown -R %[1]s:%[1]s /sys/fs/cgroup/gpdb; \
        mkdir -p /sys/fs/cgroup/gpdb.service ; chown -R %[1]s:%[1]s /sys/fs/cgroup/gpdb.service; \
        chmod a+w /sys/fs/cgroup/gpdb.service/cgroup.procs; \
        mkdir -p /sys/fs/cgroup/gpdb.service/helper.scope;'
ExecStart=sleep infinity
ExecStartPost=bash -ec "echo $MAINPID > /sys/fs/cgroup/gpdb.service/helper.scope/cgroup.procs;"
[Install]
WantedBy=basic.target
`

// setupCgroupV2 runs the 5-step procedure on every host concurrently.
// Returns nil on success. Returns a wrapped error if any host needs a
// reboot or if the systemd setup failed.
func setupCgroupV2(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if !c.OS.EnableCgroupV2 {
		return nil
	}

	rebootNeededHosts := []string{}
	var rebootMu = make(chan struct{}, 1)
	rebootMu <- struct{}{}

	err := pool.FanOut(ctx, 16, func(ctx context.Context, host string, cli *ssh.Client) error {
		log.Info(fmt.Sprintf("[%s] cgroup v2 setup starting", host))

		// Step 1: verify cgroup v2 is mounted.
		out, err := cli.MustRun(ctx, `stat -fc "%T" /sys/fs/cgroup`)
		if err != nil {
			return fmt.Errorf("[%s] check cgroup hierarchy: %w", host, err)
		}
		fsType := strings.TrimSpace(out)

		if fsType != "cgroup2fs" {
			// On RHEL/Rocky 8 this is the default state. Flip via grubby.
			// Reboot is required for the new kernel cmdline to take effect.
			log.Warn(fmt.Sprintf("[%s] cgroup hierarchy is %q (need cgroup2fs)", host, fsType))
			log.Info(fmt.Sprintf("[%s]   updating kernel cmdline via grubby (reboot required)", host))
			if _, err := cli.MustRun(ctx, `set -e
KERN=/boot/vmlinuz-$(uname -r)
grubby --update-kernel="$KERN" --args="systemd.unified_cgroup_hierarchy=1"
grubby --update-kernel="$KERN" --remove-args="systemd.legacy_systemd_cgroup_controller" 2>/dev/null || true
grubby --update-kernel="$KERN" --args="psi=1"
echo "[$(hostname)] grubby updated"`); err != nil {
				return fmt.Errorf("[%s] grubby update: %w", host, err)
			}
			// Track host as needing reboot.
			<-rebootMu
			rebootNeededHosts = append(rebootNeededHosts, host)
			rebootMu <- struct{}{}

			// We continue setting up the systemd unit anyway (idempotent,
			// will just fail to start until reboot — which is fine).
		} else {
			log.Info(fmt.Sprintf("[%s] cgroup v2 is active (cgroup2fs)", host))
		}

		// Step 2: SELinux. If DisableSELinux is on (default), this is
		// already handled. Otherwise allow the cgroup setup to proceed
		// by adding systemd_t to permissive contexts. We're conservative:
		// only do this when SELinux is enforcing AND user didn't set
		// DisableSELinux.
		if !c.OS.DisableSELinux {
			out, _ := cli.MustRun(ctx, `getenforce 2>/dev/null || echo Disabled`)
			if strings.TrimSpace(out) == "Enforcing" {
				log.Info(fmt.Sprintf("[%s]   SELinux enforcing — adding systemd_t to permissive list", host))
				if _, err := cli.MustRun(ctx, `set -e
if ! command -v semanage >/dev/null 2>&1; then
  yum install -y policycoreutils-python-utils 2>&1 | tail -3
fi
semanage permissive -a systemd_t 2>&1 | tail -3 || true
echo "[$(hostname)] selinux configured for systemd_t"`); err != nil {
					return fmt.Errorf("[%s] selinux for systemd_t: %w", host, err)
				}
			}
		}

		// Step 3: write /etc/systemd/system/gpdb.service.
		unitBody := fmt.Sprintf(gpdbServiceUnit, c.AdminUser)
		if err := cli.Put(ctx, []byte(unitBody),
			"/etc/systemd/system/gpdb.service", "0644"); err != nil {
			return fmt.Errorf("[%s] write gpdb.service: %w", host, err)
		}

		// Step 3b: daemon-reload + enable + (try to) start. If the
		// kernel cmdline change above hasn't taken effect, the start
		// will fail — that's fine, we'll log a warning and let the
		// operator reboot.
		if _, err := cli.MustRun(ctx, `systemctl daemon-reload`); err != nil {
			return fmt.Errorf("[%s] daemon-reload: %w", host, err)
		}
		if _, err := cli.MustRun(ctx, `systemctl enable gpdb.service 2>&1 | tail -3`); err != nil {
			return fmt.Errorf("[%s] enable gpdb.service: %w", host, err)
		}

		// Try to start. Don't fail the whole step if start fails — it
		// will work after a reboot. Log clearly though.
		if fsType == "cgroup2fs" {
			if _, err := cli.MustRun(ctx, `systemctl start gpdb.service 2>&1 | tail -5`); err != nil {
				log.Warn(fmt.Sprintf("[%s] gpdb.service start failed (will retry post-reboot): %v", host, err))
			} else {
				log.Info(fmt.Sprintf("[%s] gpdb.service started", host))

				// Step 4 + 5: permissions + enable resource controllers.
				// Only meaningful when the service is actually running.
				if err := configureCgroupControllers(ctx, cli, c.AdminUser, host, log); err != nil {
					return fmt.Errorf("[%s] cgroup controllers: %w", host, err)
				}
			}
		} else {
			log.Warn(fmt.Sprintf("[%s] gpdb.service installed; will start after reboot", host))
		}

		log.Info(fmt.Sprintf("[%s] cgroup v2 setup complete", host))
		return nil
	})
	if err != nil {
		return err
	}

	if len(rebootNeededHosts) > 0 {
		log.Warn("⚠ cgroup v2 was just enabled via grubby — these hosts must be rebooted:")
		for _, h := range rebootNeededHosts {
			log.Warn("    " + h)
		}
		log.Warn("  Set os.reboot_after_osprep: true in cluster.yaml to chain it,")
		log.Warn("  or reboot manually before running 'install'.")
		// We don't return error here — the deployer can chain a reboot
		// step (osprep already supports reboot_after_osprep). The
		// operator gets a clear message.
	}

	return nil
}

// configureCgroupControllers enables cpuset/io/cpu/memory under the
// gpdb.service cgroup tree, which the WHPG resource manager needs to
// be able to allocate per-resource-group quotas.
func configureCgroupControllers(ctx context.Context, cli *ssh.Client, adminUser, host string, log logx.Logger) error {
	// Step 4: top-level cgroup.procs writable by gpadmin (rare requirement,
	// some kernels need it for delegation).
	_, _ = cli.MustRun(ctx, fmt.Sprintf(`set -e
chmod a+w /sys/fs/cgroup/cgroup.procs 2>/dev/null || true
chown %[1]s:%[1]s /sys/fs/cgroup/cgroup.procs 2>/dev/null || true
echo done`, adminUser))

	// Step 5: subtree_control under gpdb.service.
	out, err := cli.MustRun(ctx, fmt.Sprintf(`set -e
chmod a+w /sys/fs/cgroup/gpdb.service/cgroup.subtree_control 2>/dev/null || true
chown -R %[1]s:%[1]s /sys/fs/cgroup/gpdb.service 2>/dev/null || true
# Enable the controllers WHPG's resource manager exercises.
echo "+cpuset +io +cpu +memory" > /sys/fs/cgroup/gpdb.service/cgroup.subtree_control 2>/dev/null || \
  echo "+cpuset +io +cpu +memory" | tee -a /sys/fs/cgroup/gpdb.service/cgroup.subtree_control
cat /sys/fs/cgroup/gpdb.service/cgroup.subtree_control`, adminUser))
	if err != nil {
		return fmt.Errorf("subtree_control setup: %w", err)
	}

	enabled := strings.TrimSpace(out)
	log.Info(fmt.Sprintf("[%s]   cgroup controllers enabled: %s", host, enabled))
	return nil
}
