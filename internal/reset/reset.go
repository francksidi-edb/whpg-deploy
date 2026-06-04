// Package reset tears down a whpg-deploy cluster — the inverse of the `all`
// pipeline. Useful for re-deploying from a clean slate during dev/test
// without re-bootstrapping SSH, OS prep, or package installs.
//
// Sequence:
//
//  1. gpstop -af (graceful) — best-effort, ignores errors
//  2. Stop PXF cluster + Seafowl + kill orphaned gpadmin processes
//     (TERM, sleep, then KILL)
//  3. Run gpdeletesystem -d <coord> -f (the -f flag bypasses the two
//     interactive Y/Y prompts gpdeletesystem normally asks)
//  4. Wipe data directory CONTENTS on every host (coord + primary +
//     mirror dirs). We delete contents not the dirs themselves so
//     mounted volumes stay mounted.
//  5. Wipe $PXF_BASE contents on every host
//  6. Wipe stale postgres sockets and lock files. Sockets live under
//     /home/<admin>/.pg_sockets (see initdb.UNIX_SOCKET_DIRECTORIES)
//     but we ALSO clean legacy /tmp/.s.PGSQL.* in case this cluster
//     was first deployed before the socket-relocation change.
//  7. Remove the # >>> whpg-deploy ... # <<< whpg-deploy block from
//     gpadmin's .bashrc / .bash_profile, plus older bare-export
//     remnants. Purge gpAdminLogs.
//  8. Verify clean state on every host: no postgres/pxf/seafowl
//     processes left, no postgres ports listening anywhere. Retries
//     a few times so TCP TIME_WAIT sockets have a chance to drain.
//     Fails the step (with a clear message) if anything remains —
//     this catches issues here rather than letting them surface as
//     a confusing "active database process on port = N" later in
//     gpinitsystem.
//
// Reset is idempotent — running it twice on an already-reset cluster is a
// no-op (every step gracefully handles missing state).
package reset

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run is the step entry point. Destructive — callers should confirm
// intent before invoking. The CLI command does this with a y/N prompt
// unless --yes is passed.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH client to coordinator %q", c.Coordinator.Address)
	}

	ports := postgresPorts(c)
	socketDir := fmt.Sprintf("/home/%s/.pg_sockets", c.AdminUser)

	// 1. gpstop graceful.
	log.Info("─── 1/8 gpstop -af (graceful) ─────────")
	gpstop := fmt.Sprintf(
		`su - %[1]s -c '`+
			`source `+product.Home(c)+`/greenplum_path.sh 2>/dev/null; `+
			`export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1; `+
			`export MASTER_DATA_DIRECTORY=$`+product.DataDirEnv(c)+`; `+
			`if [ -d "$`+product.DataDirEnv(c)+`" ] && command -v gpstop >/dev/null 2>&1; then `+
			`  gpstop -af 2>&1 | tail -20 || true; `+
			`else `+
			`  echo "(no coordinator dir or gpstop unavailable - skipping)"; `+
			`fi'`,
		c.AdminUser, c.DataDirs.CoordinatorDir)
	if out, _ := coord.MustRun(ctx, gpstop); strings.TrimSpace(out) != "" {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			log.Info("│ " + line)
		}
	}

	// 2. Stop PXF + Seafowl, kill stragglers (TERM then KILL).
	log.Info("─── 2/8 stop PXF, Seafowl, gpadmin processes ─")
	pxfStop := fmt.Sprintf(
		`su - %s -c '`+
			`if command -v pxf >/dev/null 2>&1; then pxf cluster stop 2>&1 || true; fi'`,
		c.AdminUser)
	_, _ = coord.MustRun(ctx, pxfStop)

	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		_, _ = cli.MustRun(ctx,
			`systemctl stop seafowl 2>/dev/null; `+
				`pkill -TERM -u `+c.AdminUser+` 2>/dev/null; `+
				`pkill -TERM -f postgres 2>/dev/null; `+
				`pkill -TERM -f pxf 2>/dev/null; `+
				`pkill -TERM -f seafowl 2>/dev/null; `+
				`sleep 2; `+
				`pkill -9   -u `+c.AdminUser+` 2>/dev/null; `+
				`pkill -9   -f postgres 2>/dev/null; `+
				`pkill -9   -f pxf 2>/dev/null; `+
				`pkill -9   -f seafowl 2>/dev/null; `+
				`true`)
	}

	// 3. gpdeletesystem on coord.
	log.Info("─── 3/8 gpdeletesystem -df ────────────")
	delCmd := fmt.Sprintf(
		`su - %[1]s -c '`+
			`source `+product.Home(c)+`/greenplum_path.sh 2>/dev/null; `+
			`export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1; `+
			`export MASTER_DATA_DIRECTORY=$`+product.DataDirEnv(c)+`; `+
			`if [ -d "$`+product.DataDirEnv(c)+`" ]; then `+
			`  gpdeletesystem -d "$`+product.DataDirEnv(c)+`" -f 2>&1 | tail -25; `+
			`else `+
			`  echo "no coordinator data dir - skipping gpdeletesystem"; `+
			`fi'`,
		c.AdminUser, c.DataDirs.CoordinatorDir)
	out, _ := coord.MustRun(ctx, delCmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}

	// 4. Wipe data directory CONTENTS (keeps the dirs themselves so volume
	// mounts aren't disturbed).
	log.Info("─── 4/8 wipe data dirs (contents) ─────")
	dataDirs := []string{c.DataDirs.CoordinatorDir}
	dataDirs = append(dataDirs, c.DataDirs.SegmentDirs...)
	dataDirs = append(dataDirs, c.DataDirs.MirrorDirs...)
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		for _, d := range dataDirs {
			if d == "" {
				continue
			}
			wipe := fmt.Sprintf(
				`if [ -d %[1]s ]; then `+
					`  cd %[1]s && shopt -s dotglob nullglob && rm -rf -- * 2>/dev/null; `+
					`fi`, d)
			_, _ = cli.MustRun(ctx, wipe)
		}
		log.Info(fmt.Sprintf("│ [%s] data dirs wiped", h))
	}

	// 5. Wipe PXF_BASE contents.
	pxfBase := "/usr/local/pxf-base"
	for _, e := range c.Extensions {
		if e.Name == "pxf" && e.PXFBase != "" {
			pxfBase = e.PXFBase
		}
	}
	log.Info(fmt.Sprintf("─── 5/8 wipe %s/* on all hosts ─", pxfBase))
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		wipe := fmt.Sprintf(
			`if [ -d %[1]s ]; then `+
				`  cd %[1]s && shopt -s dotglob nullglob && rm -rf -- * 2>/dev/null; `+
				`fi`, pxfBase)
		_, _ = cli.MustRun(ctx, wipe)
		log.Info(fmt.Sprintf("│ [%s] %s wiped", h, pxfBase))
	}

	// 6. Wipe postgres sockets and lock files.
	//
	// We put sockets under /home/<admin>/.pg_sockets via gpinitsystem's
	// UNIX_SOCKET_DIRECTORIES setting, so wiping that dir's contents is
	// the modern path. We also clean legacy /tmp/.s.PGSQL.* + cluster_tmp
	// files for clusters that were originally deployed before the
	// socket-relocation change, so a re-deploy from older state works too.
	log.Info(fmt.Sprintf("─── 6/8 clean stale sockets in %s + legacy /tmp ", socketDir))
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		clean := fmt.Sprintf(
			`if [ -d %[1]s ]; then `+
				`  cd %[1]s && shopt -s dotglob nullglob && rm -rf -- * 2>/dev/null; `+
				`fi; `+
				`rm -f /tmp/.s.PGSQL.* 2>/dev/null; `+
				`rm -f /tmp/cluster_tmp_file.* /tmp/.gp* /tmp/gpinit_lock_* 2>/dev/null; `+
				`true`,
			socketDir)
		_, _ = cli.MustRun(ctx, clean)
	}
	log.Info("│ socket dirs and legacy /tmp lock files cleared")

	// 7. Remove the whpg-deploy block from gpadmin shell rc files plus
	// any older bare-export remnants. Purge gpAdminLogs and leftover
	// hostfiles/configs from prior runs.
	log.Info("─── 7/8 clean gpadmin shell rc + gpAdminLogs ")
	for _, h := range c.AllHostAddresses() {
		cli := pool.Get(h)
		if cli == nil {
			continue
		}
		clean := fmt.Sprintf(
			`for f in /home/%[1]s/.bashrc /home/%[1]s/.bash_profile; do `+
				`  if [ -f "$f" ]; then `+
				`    sed -i '/# >>> whpg-deploy/,/# <<< whpg-deploy/d' "$f"; `+
				`    sed -i '/^export JAVA_HOME=/d; /^export PXF_BASE=/d; /^export `+product.DataDirEnv(c)+`=/d; /^export MASTER_DATA_DIRECTORY=/d; /^export PGHOST=/d' "$f"; `+
				`  fi; `+
				`done; `+
				`rm -rf /home/%[1]s/gpAdminLogs/* 2>/dev/null; `+
				`rm -f /home/%[1]s/hostfile /home/%[1]s/gpinitsystem_config 2>/dev/null; `+
				`rm -f /home/%[1]s/whpg-deploy.gpcheckperf-hosts 2>/dev/null; `+
				`true`, c.AdminUser)
		_, _ = cli.MustRun(ctx, clean)
	}
	log.Info("│ shell rc + gpAdminLogs + leftover hostfiles cleaned")

	// 8. Verify clean state on every host. Retries with backoff to give
	// TCP TIME_WAIT sockets a chance to drain.
	log.Info("─── 8/8 verify clean state on all hosts ")
	if err := verifyClean(ctx, pool, c, ports, log); err != nil {
		return fmt.Errorf("post-reset verification: %w", err)
	}
	log.Info("│ all hosts verified clean")

	log.Info("✓ reset complete — cluster is back to post-osprep state")
	log.Info("  next: ./whpg-deploy from initdb   (skips OS prep, package install, ssh keys)")
	return nil
}

// verifyClean polls every host for residual postgres/pxf processes and
// listening sockets on the cluster ports. Retries up to 6 times with 5s
// between attempts so TCP TIME_WAIT sockets have a chance to drain.
func verifyClean(ctx context.Context, pool *ssh.Pool, c *config.Cluster, ports []int, log logx.Logger) error {
	portsExpr := portsAsGrepExpr(ports)
	const maxAttempts = 6
	const sleepBetween = 5 * time.Second

	var lastErrs []string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		lastErrs = nil
		for _, h := range c.AllHostAddresses() {
			cli := pool.Get(h)
			if cli == nil {
				continue
			}
			check := fmt.Sprintf(
				`PROC=$(pgrep -fc 'postgres|pxf-app|seafowl' 2>/dev/null || echo 0); `+
					`PORTS=$(ss -tln 2>/dev/null | grep -cE %q || echo 0); `+
					`echo "proc=$PROC ports=$PORTS"`,
				portsExpr)
			out, err := cli.MustRun(ctx, check)
			if err != nil {
				lastErrs = append(lastErrs, fmt.Sprintf("[%s] check failed: %v", h, err))
				continue
			}
			line := strings.TrimSpace(out)
			if !strings.Contains(line, "proc=0") || !strings.Contains(line, "ports=0") {
				lastErrs = append(lastErrs, fmt.Sprintf("[%s] %s", h, line))
			}
		}
		if len(lastErrs) == 0 {
			return nil
		}
		if attempt < maxAttempts {
			log.Info(fmt.Sprintf("│ attempt %d/%d: still draining — %d host(s) not clean, waiting %s",
				attempt, maxAttempts, len(lastErrs), sleepBetween))
			time.Sleep(sleepBetween)
		}
	}
	return fmt.Errorf("after %d attempts, hosts not clean:\n  %s",
		maxAttempts, strings.Join(lastErrs, "\n  "))
}

// postgresPorts builds the full list of TCP ports reset cares about:
// coordinator, every primary slot, every mirror slot, and the standby
// (commonly coord+1).
func postgresPorts(c *config.Cluster) []int {
	out := []int{c.InitDB.CoordinatorPort, c.InitDB.CoordinatorPort + 1}
	n := len(c.DataDirs.SegmentDirs)
	if n == 0 {
		n = c.InitDB.PrimariesPerHost
	}
	if n == 0 {
		n = 2
	}
	for i := 0; i < n; i++ {
		out = append(out, c.InitDB.PrimaryPortBase+i)
		out = append(out, c.InitDB.MirrorPortBase+i)
	}
	return out
}

// portsAsGrepExpr renders [5432, 6000, 6001] as ":(5432|6000|6001) "
// (with trailing space so we don't match e.g. 60001 when looking for 6000).
func portsAsGrepExpr(ports []int) string {
	parts := make([]string, len(ports))
	for i, p := range ports {
		parts[i] = fmt.Sprintf("%d", p)
	}
	return ":(" + strings.Join(parts, "|") + ") "
}
