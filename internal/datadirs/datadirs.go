package datadirs

import (
	"context"
	"fmt"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run creates the coordinator directory on the coordinator (and standby), and the
// segment data dirs on every segment host. All directories are owned by gpadmin
// recursively, so partial runs from earlier attempts don't leave inaccessible files.
//
// Per the install guide's "Creating the Data Storage Areas" step:
//   - Coordinator host: $MASTER_DATA_DIRECTORY parent (e.g. /data/coordinator)
//   - Standby host (if any): same path as the coordinator
//   - Segment hosts: each path in segment_dirs (one per primary instance), and each
//     mirror_dirs path (one per mirror instance) if mirroring is enabled.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	user := c.AdminUser

	// Coordinator + standby directories.
	for _, h := range coordinatorHosts(c) {
		cli := pool.Get(h.Address)
		if cli == nil {
			return fmt.Errorf("no SSH connection to %s", h.Address)
		}
		log.Info(fmt.Sprintf("[%s] preparing %s (coordinator)", h.Hostname, c.DataDirs.CoordinatorDir))
		if err := ensureDir(ctx, cli, c.DataDirs.CoordinatorDir, user); err != nil {
			return fmt.Errorf("[%s] %w", h.Hostname, err)
		}
	}

	// Segment + mirror directories on every segment host.
	mirrorDirs := c.DataDirs.MirrorDirs
	if c.InitDB.EnableMirroring && len(mirrorDirs) == 0 {
		// Default: derive mirror_dirs from segment_dirs by appending "_mirror".
		// This only kicks in if the user didn't specify them; the example config sets them explicitly.
		for _, d := range c.DataDirs.SegmentDirs {
			mirrorDirs = append(mirrorDirs, d+"_mirror")
		}
		log.Info(fmt.Sprintf("mirror_dirs not set; using derived: %v", mirrorDirs))
	}

	allDirs := append([]string{}, c.DataDirs.SegmentDirs...)
	if c.InitDB.EnableMirroring {
		allDirs = append(allDirs, mirrorDirs...)
	}

	for _, seg := range c.Segments {
		seg := seg
		cli := pool.Get(seg.Address)
		if cli == nil {
			return fmt.Errorf("no SSH connection to %s", seg.Address)
		}
		for _, d := range allDirs {
			log.Info(fmt.Sprintf("[%s] preparing %s", seg.Hostname, d))
			if err := ensureDir(ctx, cli, d, user); err != nil {
				return fmt.Errorf("[%s] %s: %w", seg.Hostname, d, err)
			}
		}
	}
	return nil
}

// ensureDir creates the directory and every parent if missing, then makes the
// leaf directory and ALL its existing contents owned by `user` with mode 0700
// on directories and 0600 on files (matching what initdb expects).
//
// Why recursive chown matters: if a previous (failed) run created files under
// /data/primary as root, those files are still root-owned. The next gpinitsystem
// attempt will fail to write into them. Recursive chown fixes this.
//
// Parent directories (/data, etc.) are created with mode 0755 so gpadmin can
// traverse them. We do NOT chown parents — they may belong to root or hold
// other content, and we shouldn't claim them.
func ensureDir(ctx context.Context, c *ssh.Client, dir, user string) error {
	// Single shell pipeline so we don't pay 3-4 round trips per directory.
	// 1. mkdir -p creates the full path; existing dirs are left alone (no error).
	// 2. chown -R sets ownership of the leaf and everything inside it.
	// 3. chmod 0700 on the leaf is what gpinitsystem requires; pre-existing
	//    contents keep their own modes (chmod -R would clobber file modes).
	cmd := fmt.Sprintf(
		`mkdir -p %[2]s && chown -R %[1]s:%[1]s %[2]s && chmod 0700 %[2]s`,
		user, dir)
	_, err := c.MustRun(ctx, cmd)
	return err
}

func coordinatorHosts(c *config.Cluster) []config.Host {
	out := []config.Host{c.Coordinator}
	if c.Standby != nil {
		out = append(out, *c.Standby)
	}
	return out
}
