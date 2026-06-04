package osprep

import (
	"context"
	"fmt"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// sysctlConfTemplate is the tunable bits of /etc/sysctl.d/99-whpg.conf.
// Values match the WHPG 7 install guide ("Configuring Your Systems" / sysctl.conf
// section). Two values are computed per-host at deploy time and substituted in:
//
//   - kernel.shmall       — _PHYS_PAGES / 2 (half the system memory in pages)
//   - kernel.shmmax       — kernel.shmall * PAGE_SIZE (in bytes)
//   - vm.min_free_kbytes  — 3% of total system memory
//
// Hardcoding shared-memory values across heterogeneous hardware was wrong:
// a 16 GB and a 256 GB host need very different shmmax values. The deployer
// now reads /proc/meminfo + getconf on each host and substitutes the right
// numbers.
const sysctlConfTemplate = `# Managed by whpg-deploy
# Per WHPG 7 install guide: https://docs.vmware.com/en/VMware-Tanzu-Greenplum/...

# === Shared memory (computed per-host: _PHYS_PAGES / 2 and that * PAGE_SIZE) ===
kernel.shmall = %d
kernel.shmmax = %d
kernel.shmmni = 32768

# === Memory overcommit ===
vm.overcommit_memory = 2
vm.overcommit_ratio = 95
vm.swappiness = 1
vm.zone_reclaim_mode = 0

# === Dirty page writeback ===
vm.dirty_expire_centisecs = 500
vm.dirty_writeback_centisecs = 100
vm.dirty_background_bytes = 1610612736
vm.dirty_background_ratio = 0
vm.dirty_bytes = 4294967296
vm.dirty_ratio = 0

# === vm.min_free_kbytes (computed: 3%% of system RAM) ===
vm.min_free_kbytes = %d

# === Network: local port range + Azure reserved port ===
net.ipv4.ip_local_port_range = 10000 65535
net.ipv4.ip_local_reserved_ports = 65330

# === Semaphores and message queues ===
kernel.sem = 32000 1048576000 1000 32768
kernel.sysrq = 1
kernel.core_uses_pid = 1
kernel.msgmnb = 65536
kernel.msgmax = 65536
kernel.msgmni = 32768

# === Network: TCP / fragmentation / backlogs ===
net.ipv4.tcp_syncookies = 1
net.ipv4.conf.default.accept_source_route = 0
net.ipv4.tcp_max_syn_backlog = 4096
net.ipv4.conf.all.arp_filter = 1
net.ipv4.ipfrag_high_thresh = 41943040
net.ipv4.ipfrag_low_thresh = 31457280
net.ipv4.ipfrag_time = 60
net.core.netdev_max_backlog = 10000
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216

# === Core dump pattern (directory created by deployer) ===
kernel.core_pattern = /var/core/core.%%h.%%t
`

// limitsConf applies user limits to gpadmin AND to the wildcard pattern (*),
// matching the doc. The wildcard form covers any process spawned by any user
// who shells in (relevant when gpadmin is spawned via `su - gpadmin` from
// another sudo'd account, etc.).
func limitsConf(user string) string {
	return fmt.Sprintf(`# Managed by whpg-deploy
# Per WHPG 7 install guide / "System Resources Limits" section.

# Wildcard form catches any user including gpadmin spawned via su/sudo.
* soft nofile 524288
* hard nofile 524288
* soft nproc  131072
* hard nproc  131072
* soft core   unlimited
* hard core   unlimited

# Explicit gpadmin entries — redundant with * but make intent clear and
# survive any future tightening of the wildcard.
%[1]s soft nofile 524288
%[1]s hard nofile 524288
%[1]s soft nproc  131072
%[1]s hard nproc  131072
%[1]s soft core   unlimited
%[1]s hard core   unlimited
`, user)
}

// Run applies OS prep on every host concurrently.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if err := runOSPrep(ctx, pool, c, log); err != nil {
		return err
	}

	// /etc/hosts: managed entries for every cluster member. Done after
	// the per-host osprep so gpadmin already exists (the script doesn't
	// strictly need it, but we keep ordering consistent).
	if c.OS.ConfigureEtcHosts {
		log.Info("─── /etc/hosts: applying whpg-deploy managed block ─")
		if err := applyEtcHosts(ctx, pool, c, log); err != nil {
			return fmt.Errorf("/etc/hosts: %w", err)
		}
		log.Info("✓ /etc/hosts updated on all hosts")
	}

	// Cgroup v2 + gpdb.service for resource-group manager. Done after
	// the regular osprep because (a) DisableSELinux must run first if
	// configured, and (b) the gpadmin user must exist (created in
	// runOSPrep above) for chown.
	if c.OS.EnableCgroupV2 {
		log.Info("─── cgroup v2: setting up gpdb.service for resource manager ─")
		if err := setupCgroupV2(ctx, pool, c, log); err != nil {
			return fmt.Errorf("cgroup v2: %w", err)
		}
		log.Info("✓ cgroup v2 setup complete on all hosts")
	}

	// All hosts have had OS settings applied. By default sysctl + logind reload
	// + sshd reload are enough — no reboot needed. But if the operator has
	// pre-existing kernel tuning that may conflict, or simply wants a clean
	// state, the optional reboot_after_osprep flag triggers a sequential
	// reboot of every host with health-check between each.
	if c.OS.RebootAfterOSPrep {
		log.Info("⏎ rebooting hosts in sequence (reboot_after_osprep: true)")
		if err := rebootAllHosts(ctx, pool, c, log); err != nil {
			return fmt.Errorf("reboot after osprep: %w", err)
		}
		log.Info("✓ all hosts rebooted and reachable again")
	} else {
		log.Info("ℹ os prep complete. If you have pre-existing kernel tuning that " +
			"may conflict with the new sysctl values, consider rebooting the hosts " +
			"manually, or set os.reboot_after_osprep: true in cluster.yaml.")
	}
	return nil
}

func runOSPrep(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	return pool.FanOut(ctx, 16, func(ctx context.Context, host string, cli *ssh.Client) error {
		log.Info(fmt.Sprintf("[%s] preparing OS for %s", host, c.AdminUser))

		// Create gpadmin first — needed before we apply per-user limits.
		if err := ensureAdmin(ctx, cli, c.AdminUser, c.AdminPassword); err != nil {
			return fmt.Errorf("[%s] admin user: %w", host, err)
		}

		// sysctl: compute per-host values (shared memory and min_free_kbytes scale with RAM).
		if c.OS.ApplySysctl {
			shmall, shmmax, minFree, err := computeMemoryTunables(ctx, cli)
			if err != nil {
				return fmt.Errorf("[%s] compute memory tunables: %w", host, err)
			}
			log.Info(fmt.Sprintf("[%s] sysctl values: shmall=%d shmmax=%d min_free_kbytes=%d", host, shmall, shmmax, minFree))
			conf := fmt.Sprintf(sysctlConfTemplate, shmall, shmmax, minFree)
			if err := cli.Put(ctx, []byte(conf), "/etc/sysctl.d/99-whpg.conf", "0644"); err != nil {
				return fmt.Errorf("[%s] write sysctl: %w", host, err)
			}
			if _, err := cli.MustRun(ctx, "sysctl --system >/dev/null"); err != nil {
				return fmt.Errorf("[%s] reload sysctl: %w", host, err)
			}
			// Create /var/core so kernel.core_pattern has somewhere to write.
			// 0777 + sticky (1777) so any user can drop a core but not overwrite
			// another user's. Same model as /tmp.
			if _, err := cli.MustRun(ctx, "install -d -m 1777 /var/core"); err != nil {
				return fmt.Errorf("[%s] create /var/core: %w", host, err)
			}
		}

		if c.OS.ApplyLimits {
			if err := cli.Put(ctx, []byte(limitsConf(c.AdminUser)), "/etc/security/limits.d/99-whpg.conf", "0644"); err != nil {
				return fmt.Errorf("[%s] write limits: %w", host, err)
			}
			// On RHEL the default /etc/security/limits.d/20-nproc.conf can override
			// our nproc setting. Bump it too so users at large can fork enough
			// processes for parallel queries.
			if _, err := cli.MustRun(ctx,
				`if [ -f /etc/security/limits.d/20-nproc.conf ]; then `+
					`sed -ri 's/^\*[[:space:]]+soft[[:space:]]+nproc[[:space:]]+.*/* soft nproc 131072/' `+
					`/etc/security/limits.d/20-nproc.conf || true; fi`); err != nil {
				return fmt.Errorf("[%s] adjust 20-nproc.conf: %w", host, err)
			}
		}

		if c.OS.DisableSELinux {
			if _, err := cli.MustRun(ctx, "setenforce 0 || true; sed -ri 's/^SELINUX=.*/SELINUX=permissive/' /etc/selinux/config"); err != nil {
				return fmt.Errorf("[%s] selinux: %w", host, err)
			}
		}
		if c.OS.DisableFirewalld {
			if _, err := cli.MustRun(ctx, "systemctl disable --now firewalld 2>/dev/null || true"); err != nil {
				return fmt.Errorf("[%s] firewalld: %w", host, err)
			}
		}

		// systemd's RemoveIPC=yes (the default) wipes shared-memory segments and
		// semaphores when the gpadmin user logs out. gpinitsystem allocates these
		// and they MUST persist across login sessions, otherwise the next gp tool
		// dies with "could not attach to shared memory" or semaphore errors.
		if _, err := cli.MustRun(ctx,
			`grep -qE '^RemoveIPC=no' /etc/systemd/logind.conf || `+
				`(sed -ri 's/^#?RemoveIPC=.*/RemoveIPC=no/' /etc/systemd/logind.conf && `+
				`grep -q '^RemoveIPC=no' /etc/systemd/logind.conf || echo 'RemoveIPC=no' >> /etc/systemd/logind.conf) && `+
				`systemctl restart systemd-logind`); err != nil {
			return fmt.Errorf("[%s] RemoveIPC: %w", host, err)
		}

		// /tmp permissions. gpinitsystem and other gp tools write transient
		// files like /tmp/cluster_tmp_file.<pid> and lock files. Some RHEL/Rocky
		// AMIs ship with /tmp at mode 0755 (drwxr-xr-x) instead of the standard
		// 1777 (drwxrwxrwt sticky world-writable), which makes gpadmin unable
		// to write there and gpinitsystem FATALs with "Permission denied".
		// We force the canonical mode + ownership idempotently.
		if _, err := cli.MustRun(ctx,
			`chown root:root /tmp && chmod 1777 /tmp`); err != nil {
			return fmt.Errorf("[%s] /tmp permissions: %w", host, err)
		}

		// SSH daemon connection limits. gpinitsystem and gpssh-exkeys can saturate
		// the default MaxStartups (10) on a cluster with many segment instances.
		// Doc recommends 200/200.
		if err := tuneSSHd(ctx, cli); err != nil {
			return fmt.Errorf("[%s] sshd tuning: %w", host, err)
		}

		log.Info(fmt.Sprintf("[%s] os prep done", host))
		return nil
	})
}

// computeMemoryTunables reads the host's physical memory and page size, then
// returns (shmall, shmmax, min_free_kbytes) in the units sysctl wants:
//
//   - shmall: number of pages (= _PHYS_PAGES / 2)
//   - shmmax: bytes (= shmall * PAGE_SIZE)
//   - min_free_kbytes: KB (= 3% of MemTotal in /proc/meminfo)
//
// All three are read directly from the host so heterogeneous clusters
// (e.g. a small coordinator + larger segments) get correct per-host values.
func computeMemoryTunables(ctx context.Context, cli *ssh.Client) (uint64, uint64, uint64, error) {
	// One shell call returns three numbers separated by whitespace, parsed
	// in Go below. This avoids three separate SSH round-trips.
	out, err := cli.MustRun(ctx,
		`echo "$(getconf _PHYS_PAGES) $(getconf PAGE_SIZE) $(awk '/^MemTotal:/ {print $2}' /proc/meminfo)"`)
	if err != nil {
		return 0, 0, 0, err
	}
	var phys, pgsz, memKB uint64
	if _, err := fmt.Sscanf(out, "%d %d %d", &phys, &pgsz, &memKB); err != nil {
		return 0, 0, 0, fmt.Errorf("parse meminfo output %q: %w", out, err)
	}
	shmall := phys / 2
	shmmax := shmall * pgsz
	minFree := memKB * 3 / 100
	return shmall, shmmax, minFree, nil
}

// tuneSSHd raises MaxStartups / MaxSessions in /etc/ssh/sshd_config so
// gpinitsystem and gpssh fan-outs don't get rate-limited. Idempotent — uses
// a managed marker comment so re-runs replace the prior block in place.
func tuneSSHd(ctx context.Context, cli *ssh.Client) error {
	const block = `# >>> whpg-deploy sshd >>>
MaxStartups 200
MaxSessions 200
# <<< whpg-deploy sshd <<<`
	cmd := fmt.Sprintf(
		`f=/etc/ssh/sshd_config; `+
			`sed -i '/# >>> whpg-deploy sshd >>>/,/# <<< whpg-deploy sshd <<</d' "$f"; `+
			`printf '\n%%s\n' %q >> "$f"; `+
			`sshd -t && systemctl reload sshd`,
		block)
	_, err := cli.MustRun(ctx, cmd)
	return err
}

// ensureAdmin creates the admin user as a system account (-r) with a home
// directory (-m), matching the install guide's recommendation. System accounts
// are exempt from systemd's RemoveIPC default (additional belt-and-suspenders
// alongside the explicit RemoveIPC=no setting in logind.conf).
//
// We pin uid/gid to 1100 so they're consistent across hosts. Pinning matters
// for backups to networked filesystems where uid/gid is the identity.
// Operators who need a different number can override by pre-creating gpadmin
// before running the deployer; the `id ... ||` guard skips creation if the
// user already exists.
func ensureAdmin(ctx context.Context, c *ssh.Client, user, pass string) error {
	const fixedUID = 1100
	createCmd := fmt.Sprintf(
		`id %[1]s >/dev/null 2>&1 || (`+
			`groupadd -g %[2]d -r %[1]s 2>/dev/null || groupadd -r %[1]s; `+
			`useradd -r -m -s /bin/bash -u %[2]d -g %[1]s %[1]s)`,
		user, fixedUID)
	if _, err := c.MustRun(ctx, createCmd); err != nil {
		return err
	}
	if pass != "" {
		// Pipe via stdin so the password isn't visible in /proc/PID/cmdline.
		cmd := fmt.Sprintf("printf '%%s:%%s' %s '%s' | chpasswd", user, escapeSingle(pass))
		if _, err := c.MustRun(ctx, cmd); err != nil {
			return err
		}
	}
	// Normalize home directory ownership. useradd -m creates this correctly,
	// but if gpadmin already existed (e.g. from a previous bring-up attempt
	// or a pre-baked AMI) the home dir might be partially root-owned, which
	// breaks every subsequent step.
	if _, err := c.MustRun(ctx, fmt.Sprintf(
		`chown -R %[1]s:%[1]s /home/%[1]s && chmod 0755 /home/%[1]s`, user)); err != nil {
		return err
	}
	// Make sure ~/.ssh exists with sane perms; ssh-copy-id step depends on it.
	_, err := c.MustRun(ctx, fmt.Sprintf(
		"install -d -m 700 -o %[1]s -g %[1]s /home/%[1]s/.ssh && "+
			"touch /home/%[1]s/.ssh/authorized_keys && "+
			"chown %[1]s:%[1]s /home/%[1]s/.ssh/authorized_keys && "+
			"chmod 600 /home/%[1]s/.ssh/authorized_keys",
		user))
	return err
}

func escapeSingle(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\'' {
			out = append(out, `'\''`...)
			continue
		}
		out = append(out, s[i])
	}
	return string(out)
}

// rebootAllHosts reboots every host one at a time, waiting for each to come
// back online before moving to the next. Sequential (not parallel) so that
// the cluster never has zero-or-one hosts up — important when the deployer
// is itself running on one of the cluster hosts (typical for the coordinator
// running locally).
//
// We don't use systemctl reboot directly because that would kill our own SSH
// connection mid-command. Instead we schedule reboot for "+1 minute" via
// `shutdown` and disconnect; then poll SSH until the host comes back.
//
// If the host doesn't come back within rebootTimeout, the step fails — the
// operator can then investigate manually.
func rebootAllHosts(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	const rebootTimeout = 5 * time.Minute
	hosts := c.AllHostAddresses()
	for _, host := range hosts {
		cli := pool.Get(host)
		if cli == nil {
			return fmt.Errorf("[%s] no SSH client in pool", host)
		}
		log.Info(fmt.Sprintf("[%s] scheduling reboot in 5 seconds", host))
		// `at` isn't always installed; use a backgrounded shell instead.
		// We exit cleanly after queueing so SSH closes politely.
		_, err := cli.MustRun(ctx,
			`(sleep 5 && systemctl reboot) >/dev/null 2>&1 < /dev/null & disown; exit 0`)
		if err != nil {
			return fmt.Errorf("[%s] schedule reboot: %w", host, err)
		}
		// Tear down the cached SSH connection — it will be invalid after the host reboots.
		pool.Drop(host)

		// Wait for the host to actually go down, then come back up.
		// Step 1: poll until SSH refuses or fails (host going down).
		log.Info(fmt.Sprintf("[%s] waiting for host to go down", host))
		downBy := time.Now().Add(90 * time.Second)
		for time.Now().Before(downBy) {
			if !pool.HostReachable(ctx, host) {
				break
			}
			time.Sleep(2 * time.Second)
		}
		// Step 2: wait for SSH to be reachable again.
		log.Info(fmt.Sprintf("[%s] waiting for host to come back online (timeout %s)", host, rebootTimeout))
		upBy := time.Now().Add(rebootTimeout)
		for time.Now().Before(upBy) {
			if pool.HostReachable(ctx, host) {
				log.Info(fmt.Sprintf("[%s] back online", host))
				break
			}
			time.Sleep(5 * time.Second)
		}
		if !pool.HostReachable(ctx, host) {
			return fmt.Errorf("[%s] did not come back online within %s", host, rebootTimeout)
		}
		// Re-establish a usable client in the pool for downstream steps.
		if err := pool.Reconnect(ctx, host); err != nil {
			return fmt.Errorf("[%s] reconnect after reboot: %w", host, err)
		}
	}
	return nil
}
