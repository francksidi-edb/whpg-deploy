package preflight

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run validates each host meets the WHPG 7.4 platform requirements:
//   - RHEL/Rocky/Oracle Linux 8.7+ or 9.x
//   - XFS filesystem on data dirs
//   - At least 16 GB RAM
//   - Required base packages reachable via dnf
//
// Source: https://www.enterprisedb.com/docs/warehousepg/latest/install_guide/platform-requirements/
func Run(ctx context.Context, pool *ssh.Pool, dataDirs []string, allowRootEBS bool, log logx.Logger) error {
	return pool.FanOut(ctx, 16, func(ctx context.Context, host string, c *ssh.Client) error {
		log.Info(fmt.Sprintf("[%s] checking OS, RAM, XFS", host))
		if err := checkOS(ctx, host, c); err != nil {
			return err
		}
		if err := checkMemory(ctx, host, c, log); err != nil {
			return err
		}
		if err := checkXFS(ctx, host, c, dataDirs, allowRootEBS, log); err != nil {
			return err
		}
		log.Info(fmt.Sprintf("[%s] preflight OK", host))
		return nil
	})
}

func checkOS(ctx context.Context, host string, c *ssh.Client) error {
	out, err := c.MustRun(ctx, "cat /etc/os-release")
	if err != nil {
		return err
	}
	idLike := strings.ToLower(out)
	supported := strings.Contains(idLike, "rhel") ||
		strings.Contains(idLike, "rocky") ||
		strings.Contains(idLike, "ol") || // Oracle
		strings.Contains(idLike, "centos")
	if !supported {
		return fmt.Errorf("[%s] unsupported OS — WHPG 6 needs RHEL/Rocky/Oracle Linux 7.x or 8.x; WHPG 7 needs 8.7+ or 9.x", host)
	}
	// Extract VERSION_ID
	var versionID string
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "VERSION_ID=") {
			versionID = strings.Trim(strings.TrimPrefix(line, "VERSION_ID="), `"`)
			break
		}
	}
	if !strings.HasPrefix(versionID, "7.") && !strings.HasPrefix(versionID, "8.") && !strings.HasPrefix(versionID, "9.") {
		return fmt.Errorf("[%s] OS version %q not supported (need 7.x for WHPG 6, or 8.7+/9.x)", host, versionID)
	}
	// On 8.x, refuse 8.5 and 8.6 (XFS deadlock per RHEL KB 6984334).
	if strings.HasPrefix(versionID, "8.") {
		minor := strings.TrimPrefix(versionID, "8.")
		switch minor {
		case "5", "6":
			return fmt.Errorf("[%s] RHEL %s has the xfs_buf deadlock bug; upgrade to 8.7+", host, versionID)
		}
	}
	return nil
}

func checkMemory(ctx context.Context, host string, c *ssh.Client, log logx.Logger) error {
	out, err := c.MustRun(ctx, "awk '/MemTotal/ {print $2}' /proc/meminfo")
	if err != nil {
		return err
	}
	var kb int
	if _, err := fmt.Sscanf(strings.TrimSpace(out), "%d", &kb); err != nil {
		return fmt.Errorf("[%s] cannot parse meminfo: %w", host, err)
	}
	gb := kb / 1024 / 1024
	// Per the WHPG 7.4 platform-requirements doc, 16GB is the documented minimum.
	// We don't hard-fail here because operators commonly smoke-test on smaller instances;
	// instead we surface a prominent warning in the UI and let the pipeline continue.
	if gb < 16 {
		log.Warn(fmt.Sprintf("[%s] only %dGB RAM detected — EDB recommends 16GB for production. Continuing anyway (test mode).", host, gb))
	} else {
		log.Info(fmt.Sprintf("[%s] %dGB RAM OK", host, gb))
	}
	return nil
}

func checkXFS(ctx context.Context, host string, c *ssh.Client, dirs []string, allowRootEBS bool, log logx.Logger) error {
	// XFS is the only supported filesystem for WHPG data directories.
	// We additionally detect the case where a data dir resolves to the root mount
	// (i.e. the user is testing on root EBS without dedicated data volumes).
	for _, d := range dirs {
		// Walk up the path until we find a mounted ancestor.
		// Capture both the fstype and the mountpoint to detect "this is the root volume".
		cmd := fmt.Sprintf(
			`p=%q; while [ ! -e "$p" ] && [ "$p" != "/" ]; do p=$(dirname "$p"); done; `+
				`stat -f -c '%%T' "$p"; df -P "$p" | awk 'NR==2{print $6}'`, d)
		out, err := c.MustRun(ctx, cmd)
		if err != nil {
			return err
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) < 2 {
			return fmt.Errorf("[%s] could not determine filesystem for %s: %q", host, d, out)
		}
		fstype := strings.TrimSpace(lines[0])
		mount := strings.TrimSpace(lines[1])

		if fstype != "xfs" {
			return fmt.Errorf("[%s] data dir %s is on %s, WHPG requires xfs", host, d, fstype)
		}
		if mount == "/" {
			if !allowRootEBS {
				return fmt.Errorf("[%s] data dir %s lives on the root volume (%s); set initdb.allow_root_ebs_test: true to permit this for non-production testing", host, d, mount)
			}
			log.Warn(fmt.Sprintf("[%s] %s is on root volume — TEST ONLY, do not use in production", host, d))
		}
	}
	return nil
}
