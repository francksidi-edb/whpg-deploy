// Package perftest runs gpcheckperf as gpadmin on the coordinator to measure
// disk and network performance across the cluster. It's an optional step
// triggered by perftest.enabled: true in the YAML.
//
// gpcheckperf modes used here:
//
//   - Disk read/write (-r ds): writes a temp file under each segment's data
//     directory, reads it back, deletes it. Reports MB/s per host. Useful
//     for catching misconfigured filesystems, wrong mount options, or a
//     single host with a slow disk.
//   - Network bandwidth (-r N): point-to-point throughput between every
//     pair of hosts using gpsync. Reports MB/s. Useful for catching
//     misconfigured NICs or 1 Gbps links where 10 Gbps was expected.
//
// We do NOT enforce thresholds — the operator inspects the output. A future
// extension could add min_disk_mbps / min_network_mbps fields to PerfTest
// for automated pass/fail.
package perftest

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. It's safe to call when c.PerfTest is nil or
// disabled — it just logs a skip message and returns.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if c.PerfTest == nil || !c.PerfTest.Enabled {
		log.Info("perftest is disabled (set perftest.enabled: true in YAML to run gpcheckperf)")
		return nil
	}
	cfg := c.PerfTest
	if !cfg.DiskTest && !cfg.NetworkTest {
		log.Info("perftest enabled but neither disk_test nor network_test is true — nothing to do")
		return nil
	}

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH client to coordinator %q", c.Coordinator.Address)
	}

	// Apply defaults.
	sizeMB := cfg.TestSizeMB
	if sizeMB == 0 {
		sizeMB = 1024
	}
	rounds := cfg.NetRounds
	if rounds == 0 {
		rounds = 1
	}

	// Build the host file gpcheckperf -f expects (one address per line, no
	// duplicates). We write it on the coordinator at a stable path under
	// gpadmin's home for re-runnability and to avoid /tmp leakage.
	hostFile := "/home/" + c.AdminUser + "/whpg-deploy.gpcheckperf-hosts"
	hosts := strings.Join(c.AllHostAddresses(), "\n") + "\n"
	if err := coord.Put(ctx, []byte(hosts), hostFile, "0644"); err != nil {
		return fmt.Errorf("write hostfile %s: %w", hostFile, err)
	}
	chown := fmt.Sprintf("chown %[1]s:%[1]s %s", c.AdminUser, hostFile)
	if _, err := coord.MustRun(ctx, chown); err != nil {
		return err
	}

	// gpcheckperf is in $GPHOME/bin which is added to PATH by greenplum_path.sh.
	// We invoke as a gpadmin login shell so PATH and GPHOME are populated.
	// The -d argument should be a directory writable by gpadmin on every host —
	// the primary segment data dir works.
	dataDir := ""
	if len(c.DataDirs.SegmentDirs) > 0 {
		dataDir = c.DataDirs.SegmentDirs[0]
	} else {
		return fmt.Errorf("perftest needs at least one entry in data_dirs.segment_dirs")
	}

	if cfg.DiskTest {
		log.Info(fmt.Sprintf("─── gpcheckperf disk test (size=%d MB on %s) ───────────────", sizeMB, dataDir))
		cmd := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && `+
				`gpcheckperf -f %[2]s -d %[3]s -r ds -S %[4]dM 2>&1'`,
			c.AdminUser, hostFile, dataDir, sizeMB)
		if err := streamCmd(ctx, coord, cmd, log); err != nil {
			return fmt.Errorf("gpcheckperf disk: %w", err)
		}
	}

	if cfg.NetworkTest {
		// gpcheckperf -r N requires at least 2 hosts. Skip with a warning if smaller.
		if len(c.AllHostAddresses()) < 2 {
			log.Info("network test requires ≥ 2 hosts — skipping")
		} else {
			log.Info(fmt.Sprintf("─── gpcheckperf network test (rounds=%d) ───────────────", rounds))
			cmd := fmt.Sprintf(
				`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && `+
					`gpcheckperf -f %[2]s -r N -d %[3]s 2>&1'`,
				c.AdminUser, hostFile, dataDir)
			if err := streamCmd(ctx, coord, cmd, log); err != nil {
				return fmt.Errorf("gpcheckperf network: %w", err)
			}
		}
	}

	log.Info("✓ perftest complete — review the output above for any host with markedly lower throughput")
	return nil
}

// streamCmd runs cmd on the given client and streams every output line into
// the logger with a "│ " prefix. Returns the command's error if any.
func streamCmd(ctx context.Context, cli *ssh.Client, cmd string, log logx.Logger) error {
	out, err := cli.MustRun(ctx, cmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	return err
}
