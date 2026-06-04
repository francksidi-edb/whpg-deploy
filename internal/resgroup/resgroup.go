// Package resgroup activates whpg's cgroup-v2 resource manager
// (gp_resource_manager = "group-v2").
//
// Prerequisites — must be done BEFORE this step:
//
//  1. cgroup v2 must be the active kernel hierarchy. The osprep step
//     handles this when os.enable_cgroup_v2 = true (see internal/osprep/cgroup.go).
//     Verifies via `stat -fc "%T" /sys/fs/cgroup` == cgroup2fs.
//
//  2. /etc/systemd/system/gpdb.service must be installed AND running.
//     Same osprep step handles this — it creates the systemd unit that
//     delegates the /sys/fs/cgroup/gpdb.service tree to gpadmin.
//
//  3. gpinitsystem must have completed (i.e. the initdb step). This is
//     a postgresql GUC, so the cluster must exist and be running.
//
// What this step does:
//
//  1. Reads current value of gp_resource_manager via `gpconfig -s`.
//     If already "group-v2", no-op (idempotent).
//  2. Writes new value via `gpconfig -c gp_resource_manager -v group-v2`.
//  3. Restarts the cluster via `gpstop -far`. A full restart is required
//     (not a SIGHUP reload) because gp_resource_manager controls which
//     cgroup hierarchy postgres writes to at backend startup; existing
//     backends keep their old cgroup until they restart. -f forces past
//     active connections, -a skips prompts, -r restarts (vs just stop).
//     Takes ~30 seconds on a small cluster.
//  4. Verifies the new value with `gpconfig -s` and logs.
//
// This step lives between initdb and extensions in the pipeline order
// because (a) it needs gpinitsystem to have run, and (b) running it
// before extensions means any extension that wants to allocate per-
// resource-group quotas can do so immediately after install.
package resgroup

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// targetValue is what we want gp_resource_manager set to. "group-v2" is
// the cgroup v2 backed resource manager. Other valid values are "group"
// (cgroup v1, deprecated on RHEL 9) and "queue" (legacy, no cgroups).
const targetValue = "group-v2"

// Run activates gp_resource_manager = group-v2 on the cluster.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	// Gate on the same flag as the kernel-level cgroup setup. If the
	// operator opted out of cgroup v2 in osprep, don't try to flip the
	// resource manager either — it would fail at gpstart with permission
	// denied on cgroup.subtree_control.
	if !c.OS.EnableCgroupV2 {
		log.Info("==> resgroup: os.enable_cgroup_v2 is false — skipping")
		log.Info("    (set os.enable_cgroup_v2: true in cluster.yaml to use the cgroup-v2 resource manager)")
		return nil
	}

	log.Info("==> resgroup: configure gp_resource_manager = group-v2")

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH client for coordinator %s", c.Coordinator.Address)
	}

	// 1. Check current value. Idempotent — skip if already set.
	current, err := readGUC(ctx, coord, c)
	if err != nil {
		return fmt.Errorf("read gp_resource_manager: %w", err)
	}
	log.Info(fmt.Sprintf("[%s] current gp_resource_manager: %q", c.Coordinator.Address, current))

	if current == targetValue {
		log.Info("✓ already set to group-v2 — no change needed")
		return nil
	}

	// 2. Apply new value via gpconfig -c.
	log.Info(fmt.Sprintf("[%s] writing gpconfig -c gp_resource_manager -v %s", c.Coordinator.Address, targetValue))
	out, err := runAsAdmin(ctx, coord, c, fmt.Sprintf(
		`gpconfig -c gp_resource_manager -v "%s" 2>&1`, targetValue))
	logBlock(log, out)
	if err != nil {
		return fmt.Errorf("gpconfig -c gp_resource_manager: %w", err)
	}

	// 3. Restart to pick up the new value. -f forces past active connections,
	// -a no-prompt, -r restart. A full restart is required because
	// gp_resource_manager affects backend cgroup placement at startup;
	// SIGHUP reload (-u) wouldn't move existing backends into the new
	// hierarchy. Takes ~30 seconds on a small cluster.
	log.Info(fmt.Sprintf("[%s] restarting cluster (gpstop -far) — this takes ~30 seconds...", c.Coordinator.Address))
	out, err = runAsAdmin(ctx, coord, c, `gpstop -far 2>&1`)
	logBlock(log, out)
	if err != nil {
		return fmt.Errorf("gpstop -far: %w", err)
	}

	// 4. Verify.
	verified, err := readGUC(ctx, coord, c)
	if err != nil {
		return fmt.Errorf("verify gp_resource_manager: %w", err)
	}
	if verified != targetValue {
		return fmt.Errorf("gp_resource_manager is %q after gpstop -far, expected %q",
			verified, targetValue)
	}
	log.Info(fmt.Sprintf("✓ gp_resource_manager = %q", verified))
	return nil
}

// readGUC returns the current Coordinator-side value of gp_resource_manager,
// or empty string if the GUC isn't found. Parses gpconfig -s output
// shaped like:
//
//	Values on all segments are consistent
//	GUC          : gp_resource_manager
//	Coordinator value: queue
//	Segment     value: queue
func readGUC(ctx context.Context, coord *ssh.Client, c *config.Cluster) (string, error) {
	out, err := runAsAdmin(ctx, coord, c, `gpconfig -s gp_resource_manager 2>&1`)
	if err != nil {
		// gpconfig sometimes prints a warning about gpsync but exits 0.
		// Only surface the error if the cluster is actually unreachable.
		if !strings.Contains(out, "GUC") {
			return "", fmt.Errorf("gpconfig -s: %s: %w", strings.TrimSpace(out), err)
		}
	}
	return parseGpconfigValue(out), nil
}

// parseGpconfigValue scans gpconfig -s output for the coordinator value
// line and returns its content (no quotes, no whitespace).
func parseGpconfigValue(out string) string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		// Coordinator value: queue
		// Master value:      queue       (legacy; older Greenplum uses Master)
		if strings.HasPrefix(line, "Coordinator value:") || strings.HasPrefix(line, "Master value:") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) != 2 {
				continue
			}
			v := strings.TrimSpace(parts[1])
			v = strings.Trim(v, `'"`)
			return v
		}
	}
	return ""
}

// runAsAdmin runs a command as gpadmin with the WHPG environment loaded.
// Same pattern used in extensions.go; centralized here for clarity.
//
// We `su -` to pick up gpadmin's login profile, then source greenplum_path.sh
// and export COORDINATOR_DATA_DIRECTORY before running the actual command.
// The triple-quote dance ('"'"') passes single quotes through both the
// outer su -c and the shell's own quoting.
func runAsAdmin(ctx context.Context, cli *ssh.Client, c *config.Cluster, gpCmd string) (string, error) {
	cmd := fmt.Sprintf(
		`su - %[1]s -c 'source /usr/edb/whpg7/greenplum_path.sh && export COORDINATOR_DATA_DIRECTORY=%[2]s/gpseg-1 && %[3]s'`,
		c.AdminUser, c.DataDirs.CoordinatorDir, gpCmd)
	return cli.MustRun(ctx, cmd)
}

// logBlock writes a multi-line command output to the logger one line at
// a time, prefixed with a vertical bar so console viewers can tell at a
// glance which lines are tool output vs deployer messages.
func logBlock(log logx.Logger, out string) {
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
}
