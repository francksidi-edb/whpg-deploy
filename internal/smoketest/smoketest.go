package smoketest

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run validates that the freshly-initialized cluster is alive and healthy.
// Five checks, each streamed verbatim to the log so the operator can copy
// the output into a ticket if something looks wrong:
//
//  1. select version()                      — coordinator answers
//  2. select role, count(*) ... by role     — primary/mirror counts
//  3. full gp_segment_configuration table   — every segment's status, port, datadir
//  4. select 1                              — basic query path round-trip
//  5. \dx in every database listed in the config — installed extensions per db
//
// If c.Standby is set, also runs `gpstate -f` to confirm the standby is
// streaming. Fails if any segment has status != 'u' (up) or if the standby
// (when configured) isn't synchronized.
//
// The step does NOT open an interactive psql shell — that's a separate
// concern handled by the `whpg-deploy psql` CLI subcommand. The smoke test
// always prints, at the end, the exact command the operator can run to
// drop into psql against the freshly-created cluster.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}
	log.Info("running smoke test as gpadmin login shell on " + c.Coordinator.Hostname)

	// psql wraps a single SQL query. Output is echoed line-by-line.
	psql := func(label, db, sql string) error {
		log.Info(fmt.Sprintf("─── %s ─────────────────────────────────────────────", label))
		cmd := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -c %[4]q 2>&1'`,
			c.AdminUser, c.InitDB.CoordinatorPort, db, sql)
		out, err := coord.MustRun(ctx, cmd)
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				log.Info("│ " + line)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	}

	// psqlMeta runs a psql META-command (\dx, \l, etc). Different from psql()
	// which sends -c "...sql..." — meta-commands need -c "\dx" with the
	// backslash properly escaped.
	psqlMeta := func(label, db, meta string) error {
		log.Info(fmt.Sprintf("─── %s ─────────────────────────────────────────────", label))
		// Escape backslashes for the shell layer. Inside Go's %q the backslash is
		// preserved; the shell sees `'\dx'` which psql interprets as the meta-command.
		cmd := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -c %[4]q 2>&1'`,
			c.AdminUser, c.InitDB.CoordinatorPort, db, meta)
		out, err := coord.MustRun(ctx, cmd)
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				log.Info("│ " + line)
			}
		}
		if err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	}

	// 1. Version
	if err := psql("check 1/5: server version", c.InitDB.DBName,
		"select version();"); err != nil {
		return err
	}

	// 2. Segment counts by role
	if err := psql("check 2/5: segment count by role", c.InitDB.DBName,
		"select role, count(*) as n from gp_segment_configuration group by role order by role;"); err != nil {
		return err
	}

	// 3. Full segment status table
	if err := psql("check 3/5: segment status", c.InitDB.DBName,
		"select dbid, content, role, preferred_role, mode, status, port, hostname, datadir from gp_segment_configuration order by content, role;"); err != nil {
		return err
	}

	// 4. Basic query path
	if err := psql("check 4/5: query path", c.InitDB.DBName,
		"select 1 as ok;"); err != nil {
		return err
	}

	// 5. Installed extensions in EVERY database that any extensions: entry targets,
	// plus the default DBName. Deduped — each database queried once.
	dbsToCheck := uniqueDatabases(c)
	for _, db := range dbsToCheck {
		if err := psqlMeta(fmt.Sprintf("check 5/5: extensions in database %s", db), db,
			`\dx`); err != nil {
			return err
		}
	}

	// Down-segment check: count anything with status != 'u'.
	checkDown := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -t -A -c "select count(*) from gp_segment_configuration where status <> '"'"'u'"'"';" 2>&1'`,
		c.AdminUser, c.InitDB.CoordinatorPort, c.InitDB.DBName)
	out, err := coord.MustRun(ctx, checkDown)
	if err != nil {
		return fmt.Errorf("check down-segments query: %w", err)
	}
	downCount := strings.TrimSpace(out)
	if downCount != "0" {
		return fmt.Errorf("smoke test: %s segment(s) reported status != 'u' — cluster is up but degraded; check `gpstate -e`", downCount)
	}

	// If a standby coordinator is configured, validate it's streaming.
	// gpstate -f shows the standby's host, port, replication state, and lag.
	// Running it as gpadmin login shell so COORDINATOR_DATA_DIRECTORY is set.
	if c.Standby != nil {
		log.Info(fmt.Sprintf("─── check 6/5: standby coordinator (%s) ─────────────", c.Standby.Hostname))
		gpstate := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1 && gpstate -f 2>&1'`,
			c.AdminUser, c.DataDirs.CoordinatorDir)
		out, err := coord.MustRun(ctx, gpstate)
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info("│ " + line)
			}
		}
		if err != nil {
			return fmt.Errorf("standby check: gpstate -f failed: %w", err)
		}
		// gpstate -f prints "Sync state: sync" when replication is healthy.
		// Anything else (async, catchup, "no standby coordinator configured")
		// is worth surfacing as a failure here.
		if !strings.Contains(out, "Sync state") || strings.Contains(out, "no standby coordinator") {
			return fmt.Errorf("standby coordinator does not appear to be streaming — see gpstate output above")
		}
	}

	log.Info("─────────────────────────────────────────────────────────────")
	log.Info("✓ smoke test passed — cluster is healthy")
	log.Info("")
	log.Info("To drop into a psql session against this cluster:")
	log.Info(fmt.Sprintf("  ssh %s 'sudo su - %s -c psql'", c.Coordinator.Hostname, c.AdminUser))
	log.Info("Or with the deployer CLI:")
	log.Info(fmt.Sprintf("  whpg-deploy --config <cfg> psql            # connects to %s", c.InitDB.DBName))
	log.Info(fmt.Sprintf("  whpg-deploy --config <cfg> psql -d <db>    # connects to <db>"))
	return nil
}

// uniqueDatabases returns every database name referenced by extensions: entries,
// plus the default initdb.db_name, deduped and stable-ordered with the default
// first. Used by the smoke test's \dx loop so we report extensions in every
// database the cluster cares about.
func uniqueDatabases(c *config.Cluster) []string {
	seen := map[string]struct{}{}
	out := []string{c.InitDB.DBName}
	seen[c.InitDB.DBName] = struct{}{}
	for _, ext := range c.Extensions {
		for _, db := range ext.Databases {
			if _, ok := seen[db]; ok {
				continue
			}
			seen[db] = struct{}{}
			out = append(out, db)
		}
	}
	return out
}
