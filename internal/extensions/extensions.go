package extensions

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run installs the cluster's add-on packages and extensions.
//
// Two YAML inputs feed this step:
//
//   - addon_packages: []string  — dnf packages with no SQL component (gpbackup,
//     gprestore, gpcopy, etc.). Installed on every host, then /usr/edb/whpg7
//     is recursively chowned back to gpadmin.
//
//   - extensions: []Extension   — postgres extensions. For each entry: dnf
//     install (if a package is named) on every host, recursive chown, optional
//     shared_preload_libraries+restart for extensions with requires_restart:
//     true, then CREATE EXTENSION IF NOT EXISTS in each target database.
//
// Order of operations:
//
//  1. Install ALL dnf packages (addon + extensions), each followed by chown.
//     This is done up-front so a single restart at step 3 covers everything.
//  2. If any extension has requires_restart: true, merge its name into
//     shared_preload_libraries via gpconfig and do a rolling restart with
//     gpstop -ar. Done at most ONCE per Run, even if many extensions need it.
//  3. CREATE EXTENSION IF NOT EXISTS for every extensions: entry in every
//     listed database.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if len(c.AddonPackages) == 0 && len(c.Extensions) == 0 {
		log.Info("no addon_packages or extensions declared — nothing to do")
		return nil
	}

	// 1a. Add-on packages: dnf install on every host, no SQL.
	if len(c.AddonPackages) > 0 {
		log.Info(fmt.Sprintf("─── addon_packages (%d) ───────────────────────────────", len(c.AddonPackages)))
		// One dnf call with all packages is faster (single transaction) than
		// one call per package, and dnf reports per-package status anyway.
		pkgList := strings.Join(c.AddonPackages, " ")
		if err := installOnEveryHost(ctx, pool, c, log, pkgList); err != nil {
			return err
		}
		if err := chownInstallTree(ctx, pool, c, log, c.AdminUser); err != nil {
			return err
		}
	}

	// 1b. Extension packages: dnf install for each entry that has package: set.
	for _, ext := range c.Extensions {
		if ext.Package == "" {
			continue
		}
		log.Info(fmt.Sprintf("─── extension package: %s (%s) ───────────────", ext.Name, ext.Package))
		// 1b.i. Install JRE first, if the extension needs one (PXF, etc.).
		// Done BEFORE the extension's own package because some RPMs check
		// for `java -version` in postinstall scripts.
		if ext.JavaPackage != "" {
			log.Info(fmt.Sprintf("installing %s on every host (Java runtime for %s)",
				ext.JavaPackage, ext.Name))
			if err := installOnEveryHost(ctx, pool, c, log, ext.JavaPackage); err != nil {
				return err
			}
		}
		if err := installOnEveryHost(ctx, pool, c, log, ext.Package); err != nil {
			return err
		}
		if err := chownInstallTree(ctx, pool, c, log, c.AdminUser); err != nil {
			return err
		}
		// If the RPM ships a systemd service unit (e.g. seafowl for pgaa),
		// enable + start it on every host now. Doing this BEFORE the rolling
		// restart and CREATE EXTENSION matters because some extensions need
		// the helper service to be reachable when their .so initializes.
		if ext.SystemdService != "" {
			if err := enableSystemdServiceEverywhere(ctx, pool, log, ext.SystemdService); err != nil {
				return err
			}
		}
		// PXF init: prepare → sync → register → start. Driven by gpadmin on
		// the coordinator with PXF_BASE set in env. The PXF cluster utilities
		// internally fan out via SSH (using gpadmin's existing n-to-n SSH set
		// up by the ssh-keys step), so we don't have to fan out ourselves.
		if ext.PXFInit {
			if err := initPXFCluster(ctx, pool, c, ext, log); err != nil {
				return err
			}
		}
	}

	// 1c. Pre-create singleton databases for extensions that need one
	// (e.g. diskquota uses a config DB named after itself, opened by the
	// shared library at startup). MUST happen before the SPL update + restart
	// — otherwise gpstart would fail to load the .so.
	//
	// Done from the coordinator using `createdb`. Idempotent: createdb
	// exits 1 with "already exists" which we tolerate.
	for _, ext := range c.Extensions {
		if !ext.CreateDatabase {
			continue
		}
		if err := createDatabaseFromCoord(ctx, pool, c, ext.Name, log); err != nil {
			return fmt.Errorf("create database %q for extension %q: %w",
				ext.Name, ext.Name, err)
		}
	}

	// 2. shared_preload_libraries + rolling restart, if any extension needs it.
	//
	// Library name resolution + validation happens here. We protect against
	// the most common foot-gun: shipping a stale library_name (e.g.
	// 'diskquota-2.2' when the package now installs 2.3) — the rolling
	// restart would then fail with "could not access file ... No such file
	// or directory" and leave the cluster down. Hard to recover from once
	// gpstart can't even read postgresql.conf cleanly.
	//
	// Strategy:
	//   1. If LibraryName is empty, default to ext.Name.
	//   2. If LibraryName looks versioned (contains '-' followed by digits,
	//      e.g. 'diskquota-2.2'), verify the .so exists on the coordinator.
	//      If not, try to auto-correct by reading the extension's .control
	//      file (default_version field) and substituting.
	//   3. Append to the list; updatePreloadAndRestart writes them all in
	//      one rolling restart.
	var preloadAdds []string
	for _, ext := range c.Extensions {
		if !ext.RequiresRestart {
			continue
		}
		lib, err := resolveLibraryName(ctx, pool, c, ext, log)
		if err != nil {
			return fmt.Errorf("library name resolution for %s: %w", ext.Name, err)
		}
		preloadAdds = append(preloadAdds, lib)
	}
	if len(preloadAdds) > 0 {
		if err := updatePreloadAndRestart(ctx, pool, c, preloadAdds, log); err != nil {
			return err
		}
	}

	// 3. CREATE EXTENSION for every extension entry.
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}
	for _, ext := range c.Extensions {
		dbs := ext.Databases
		if len(dbs) == 0 {
			dbs = []string{c.InitDB.DBName}
		}
		for _, db := range dbs {
			label := "CREATE EXTENSION IF NOT EXISTS " + ext.Name
			if ext.Cascade {
				label += " CASCADE"
			}
			log.Info(fmt.Sprintf("%s in database %s", label, db))
			// Extension name is interpolated raw because postgres extension names
			// are unquoted SQL identifiers. config.Validate enforces a strict
			// [a-zA-Z_][a-zA-Z0-9_]* regex on Name to keep this safe.
			// CASCADE auto-creates dependency extensions (e.g. pgaa needs pgfs).
			sql := fmt.Sprintf("CREATE EXTENSION IF NOT EXISTS %s", ext.Name)
			if ext.Cascade {
				sql += " CASCADE"
			}
			sql += ";"
			cmd := fmt.Sprintf(
				`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -c %[4]q 2>&1'`,
				c.AdminUser, c.InitDB.CoordinatorPort, db, sql)
			out, err := coord.MustRun(ctx, cmd)
			for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
				if strings.TrimSpace(line) != "" {
					log.Info("│ " + line)
				}
			}
			if err != nil {
				return fmt.Errorf("CREATE EXTENSION %s in %s: %w", ext.Name, db, err)
			}

			// 4. Post-CREATE-EXTENSION init UDF. Some extensions (notably
			// diskquota) require a one-time SELECT <init_function>() in
			// every database where the extension is enabled. The function
			// builds internal state (e.g. table-size catalogs), and the
			// extension is documented as non-functional until the call
			// completes.
			//
			// Validate() restricts InitFunction to `name` or `schema.name`
			// patterns so it's safe to interpolate raw. Quoting it as
			// `'%s()'` would defeat the schema-qualified form.
			if ext.InitFunction != "" {
				log.Info(fmt.Sprintf("running init_function %s() in database %s",
					ext.InitFunction, db))
				initSQL := fmt.Sprintf("SELECT %s();", ext.InitFunction)
				initCmd := fmt.Sprintf(
					`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -c %[4]q 2>&1'`,
					c.AdminUser, c.InitDB.CoordinatorPort, db, initSQL)
				out, err := coord.MustRun(ctx, initCmd)
				for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
					if strings.TrimSpace(line) != "" {
						log.Info("│ " + line)
					}
				}
				if err != nil {
					return fmt.Errorf("init_function %s in %s: %w", ext.InitFunction, db, err)
				}
			}
		}
	}

	log.Info(fmt.Sprintf("✓ %d add-on package(s), %d extension(s) processed",
		len(c.AddonPackages), len(c.Extensions)))
	return nil
}

// installOnEveryHost runs `dnf -y install <pkgs>` on every host in the pool,
// in parallel. pkgs may be a space-separated list of package names — dnf
// accepts that form natively.
//
// In airgapped modes, dnf is scoped to ONLY the airgapped repo via
// --disablerepo='*' --enablerepo='whpg-airgapped*'. This guarantees that
// extension packages come from the local bundle, not from any leftover
// online repo file. If a package is missing from the bundle, the install
// fails with a clear error instead of silently fetching from the public
// internet.
func installOnEveryHost(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger, pkgs string) error {
	repoScope := repoScopeFor(c)
	pm := product.PkgMgr(c)
	log.Info(fmt.Sprintf("%s install %s on every host", pm, pkgs))
	return pool.FanOut(ctx, 8, func(ctx context.Context, host string, cli *ssh.Client) error {
		cmd := fmt.Sprintf("%s -y %s install %s", pm, repoScope, pkgs)
		out, err := cli.MustRun(ctx, cmd)
		if err != nil {
			return fmt.Errorf("[%s] %s install %s failed: %w", host, pm, pkgs, err)
		}
		// Echo the last few non-empty lines (typically Installed: or Nothing to do.)
		// so the per-host outcome is visible in the log.
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		tail := 4
		if len(lines) < tail {
			tail = len(lines)
		}
		for _, l := range lines[len(lines)-tail:] {
			if strings.TrimSpace(l) != "" {
				log.Info(fmt.Sprintf("[%s] %s", host, l))
			}
		}
		return nil
	})
}

// repoScopeFor returns the dnf scoping flags for the configured source.
// For online mode it returns "" (dnf can use any enabled repo).
// For airgapped modes, dnf is restricted to the matching whpg-airgapped*
// repo so package resolution can NEVER fall back to the public internet.
func repoScopeFor(c *config.Cluster) string {
	switch c.EDB.Source {
	case "airgapped_http":
		return `--disablerepo='*' --enablerepo='whpg-airgapped*'`
	case "airgapped_local":
		return `--disablerepo='*' --enablerepo='whpg-airgapped-local'`
	default:
		return ""
	}
}

// chownInstallTree recursively chowns the WHPG install tree back to the admin
// user on every host. RPM postinstall scripts run as root and can leave new
// files (.so libraries, helper binaries) with root ownership. Without this
// fix-up, segments may fail to load the new files as gpadmin.
func chownInstallTree(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger, user string) error {
	home := product.Home(c)
	log.Info(fmt.Sprintf("re-chowning %s to %s on every host", home, user))
	return pool.FanOut(ctx, 8, func(ctx context.Context, host string, cli *ssh.Client) error {
		cmd := fmt.Sprintf("chown -R %[1]s:%[1]s "+home, user)
		if _, err := cli.MustRun(ctx, cmd); err != nil {
			return fmt.Errorf("[%s] chown %s: %w", host, home, err)
		}
		return nil
	})
}

// updatePreloadAndRestart merges the given libraries into the cluster's
// shared_preload_libraries setting and does a rolling restart so the new
// libraries are loaded by every postgres process.
//
// The merge step matters: if pg_stat_statements is already in the list from
// a previous run, we must preserve it. We also de-dupe so re-running the
// step doesn't bloat the list.
//
// gpconfig writes to postgresql.conf on every segment. gpstop -ar does a
// rolling restart that takes ~30 seconds on a small cluster — enough that
// the operator should expect a brief unavailability window.
func updatePreloadAndRestart(ctx context.Context, pool *ssh.Pool, c *config.Cluster, adds []string, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}

	log.Info(fmt.Sprintf("─── shared_preload_libraries update + rolling restart ──"))
	log.Info(fmt.Sprintf("adding to shared_preload_libraries: %v", adds))

	// 1. Read current value.
	getCmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1 && gpconfig -s shared_preload_libraries 2>&1' || true`,
		c.AdminUser, c.DataDirs.CoordinatorDir)
	out, err := coord.MustRun(ctx, getCmd)
	if err != nil {
		return fmt.Errorf("gpconfig -s shared_preload_libraries: %w", err)
	}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line != "" {
			log.Info("│ " + line)
		}
	}

	// gpconfig -s output looks like:
	//   Values on all segments are consistent
	//   GUC          : shared_preload_libraries
	//   Coordinator value: 'pg_stat_statements'
	//   Segment     value: 'pg_stat_statements'
	// We extract the coordinator value (or fall back to empty).
	current := parseGpconfigValue(out)
	merged := mergeUnique(current, adds)
	if equalSet(current, merged) {
		log.Info("shared_preload_libraries already contains all required entries — skipping restart")
		return nil
	}
	log.Info(fmt.Sprintf("merged shared_preload_libraries: %s", strings.Join(merged, ",")))

	// 2. Write new value. gpconfig -c writes to postgresql.conf on every segment.
	setCmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1 && gpconfig -c shared_preload_libraries -v '"'"'%[3]s'"'"' 2>&1'`,
		c.AdminUser, c.DataDirs.CoordinatorDir, strings.Join(merged, ","))
	out, err = coord.MustRun(ctx, setCmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line != "" {
			log.Info("│ " + line)
		}
	}
	if err != nil {
		return fmt.Errorf("gpconfig -c shared_preload_libraries: %w", err)
	}

	// 3. Rolling restart. -a skips prompts, -r restarts (rather than just
	// stopping). This takes ~30s on a 2-node cluster.
	log.Info("restarting cluster (gpstop -ar) — this takes ~30 seconds...")
	restartCmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1 && gpstop -ar 2>&1'`,
		c.AdminUser, c.DataDirs.CoordinatorDir)
	out, err = coord.MustRun(ctx, restartCmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line != "" {
			log.Info("│ " + line)
		}
	}
	if err != nil {
		return fmt.Errorf("gpstop -ar: %w", err)
	}
	log.Info("✓ cluster restarted with new shared_preload_libraries")
	return nil
}

// parseGpconfigValue scans gpconfig -s output for the coordinator value line
// and returns its content as a comma-separated list. Returns empty slice when
// the GUC is unset or the output can't be parsed.
//
// Example input:
//
//	Values on all segments are consistent
//	GUC              : shared_preload_libraries
//	Coordinator value: 'pg_stat_statements,auto_explain'
//	Segment     value: 'pg_stat_statements,auto_explain'
//
// Returns ["pg_stat_statements", "auto_explain"].
func parseGpconfigValue(out string) []string {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		// Match both "Coordinator value:" and the legacy "Master value:".
		if !strings.HasPrefix(line, "Coordinator value:") && !strings.HasPrefix(line, "Master value:") {
			continue
		}
		// Strip the prefix, then strip quotes around the value.
		_, val, _ := strings.Cut(line, ":")
		val = strings.TrimSpace(val)
		val = strings.Trim(val, "'\"")
		if val == "" {
			return nil
		}
		// Split on comma, trim whitespace from each piece.
		parts := strings.Split(val, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

func mergeUnique(existing, adds []string) []string {
	seen := make(map[string]struct{}, len(existing)+len(adds))
	out := make([]string, 0, len(existing)+len(adds))
	for _, e := range existing {
		if _, ok := seen[e]; !ok {
			seen[e] = struct{}{}
			out = append(out, e)
		}
	}
	for _, a := range adds {
		if _, ok := seen[a]; !ok {
			seen[a] = struct{}{}
			out = append(out, a)
		}
	}
	return out
}

func equalSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]struct{}, len(a))
	for _, v := range a {
		seen[v] = struct{}{}
	}
	for _, v := range b {
		if _, ok := seen[v]; !ok {
			return false
		}
	}
	return true
}

// enableSystemdServiceEverywhere enables and starts a systemd service on every
// host in the cluster, in parallel. Used by extensions that ship with a helper
// daemon (e.g. seafowl for pgaa). Idempotent — `enable --now` is a no-op if
// the service is already enabled and running.
//
// If the service exists in the unit catalog but fails to start, the step
// fails with the per-host status output so the operator can diagnose. Common
// reasons for start failure:
//   - port conflict (e.g. seafowl wants 9090 but Prometheus is already there)
//   - missing config file the unit references
//   - SELinux deny (relevant if SELinux is left enforcing)
//
// We deliberately do NOT mask failures behind `|| true` — if the daemon
// can't start, the matching CREATE EXTENSION will fail later anyway, and
// surfacing the error here makes the cause obvious.
func enableSystemdServiceEverywhere(ctx context.Context, pool *ssh.Pool, log logx.Logger, service string) error {
	log.Info(fmt.Sprintf("enabling systemd service %q on every host", service))
	return pool.FanOut(ctx, 8, func(ctx context.Context, host string, cli *ssh.Client) error {
		// Use --now to combine enable + start in one call.
		// `is-active` afterward gives us a clean success/failure check that
		// doesn't depend on parsing systemctl status output.
		cmd := fmt.Sprintf(
			`systemctl enable --now %[1]s 2>&1 && `+
				`systemctl is-active %[1]s 2>&1`,
			service)
		out, err := cli.MustRun(ctx, cmd)
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info(fmt.Sprintf("[%s] %s", host, line))
			}
		}
		if err != nil {
			return fmt.Errorf("[%s] systemctl enable --now %s: %w", host, service, err)
		}
		// Final line of `is-active` should be exactly "active". If not, fail.
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		last := strings.TrimSpace(lines[len(lines)-1])
		if last != "active" {
			return fmt.Errorf("[%s] systemd service %q is %q (expected \"active\") — check `journalctl -u %s -n 50`",
				host, service, last, service)
		}
		return nil
	})
}

// initPXFCluster runs the PXF bring-up sequence as documented:
//
//	PXF_BASE=<path> pxf cluster prepare    # creates conf/, servers/, etc.
//	pxf cluster sync                        # propagate to standby + segments
//	PXF_BASE=<path> pxf cluster register    # register with WHPG
//	PXF_BASE=<path> pxf cluster start       # start service on all hosts
//
// Plus the operational glue:
//   - Append `export PXF_BASE=<path>` to gpadmin's .bashrc and .bash_profile
//     on every host, so `pxf` invocations in interactive shells later don't
//     need to set PXF_BASE manually.
//   - For each entry in ext.PXFServers, generate
//     $PXF_BASE/servers/<name>/s3-site.xml from the YAML config plus the
//     SecretKeyEnv environment variable, BEFORE the `pxf cluster sync` so
//     the propagated tree has the right config.
//
// All pxf cluster commands are run as gpadmin on the coordinator. The pxf
// CLI itself fans out via SSH to standby and segment hosts using gpadmin's
// already-set-up n-to-n SSH (the ssh-keys step). We do NOT fan out ourselves.
func initPXFCluster(ctx context.Context, pool *ssh.Pool, c *config.Cluster, ext config.Extension, log logx.Logger) error {
	if ext.PXFBase == "" {
		return fmt.Errorf("extension %q: pxf_init: true requires pxf_base to be set", ext.Name)
	}
	pxfBase := ext.PXFBase
	log.Info(fmt.Sprintf("─── PXF cluster init (PXF_BASE=%s) ─────────────────", pxfBase))

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}

	// 1. Append PXF_BASE export to gpadmin's shell rc files on every host.
	// Done via a managed marker block so re-runs replace prior content
	// instead of stacking duplicate exports. mkdir -p on PXF_BASE so
	// `pxf cluster prepare` doesn't trip on a missing parent.
	log.Info(fmt.Sprintf("setting PXF_BASE in gpadmin shell rc files and creating %s on every host", pxfBase))
	if err := pool.FanOut(ctx, 8, func(ctx context.Context, host string, cli *ssh.Client) error {
		// The block uses heredoc-friendly markers we can sed-delete on re-run.
		// We auto-detect the PXF install directory rather than hard-coding it,
		// because the RPM path can differ across WHPG/Greenplum versions:
		//   warehouse-pg-7-pxf → /usr/local/warehouse-pg-7-pxf
		//   edb-whpg7-pxf      → /usr/local/edb-whpg7-pxf
		// The shell snippet finds whichever exists and prepends its bin to PATH.
		script := fmt.Sprintf(`
home=/home/%[1]s
for f in "$home/.bashrc" "$home/.bash_profile"; do
  touch "$f"
  chown %[1]s:%[1]s "$f"
  sed -i '/# >>> whpg-deploy pxf >>>/,/# <<< whpg-deploy pxf <<</d' "$f"
  cat >> "$f" <<EOT
# >>> whpg-deploy pxf >>>
export PXF_BASE=%[2]s
for _pxfdir in %[3]s; do
  if [ -x "\$_pxfdir/bin/pxf" ]; then
    export PATH="\$_pxfdir/bin:\$PATH"
    break
  fi
done
unset _pxfdir
# <<< whpg-deploy pxf <<<
EOT
done
install -d -o %[1]s -g %[1]s -m 0755 %[2]s
`, c.AdminUser, pxfBase, strings.Join(product.PXFDirs(c), " "))
		if _, err := cli.MustRun(ctx, script); err != nil {
			return fmt.Errorf("[%s] PXF_BASE setup: %w", host, err)
		}
		return nil
	}); err != nil {
		return err
	}

	// 2. pxf cluster prepare — creates the directory structure inside PXF_BASE.
	// We don't rely on the rc-file PATH update having taken effect for `su -`
	// — instead we set PATH inline so the prepare call works regardless of
	// shell startup quirks. pxfBinPath() returns the first existing pxf bin
	// directory, falling back to a literal path so the error message is clean
	// if neither exists yet.
	pxfPath := pxfBinPath(c)
	// Build a command prefix that sets up JAVA_HOME, PATH, and PXF_BASE inline
	// rather than relying on gpadmin's shell rc files. This is robust against
	// non-interactive SSH shells that don't source ~/.bashrc, and against the
	// case where the rc file's auto-detect block hasn't been written yet.
	//
	// JAVA_HOME is computed at runtime by resolving whichever `java` is in
	// PATH (typically /usr/bin/java -> /usr/lib/jvm/java-XX-openjdk-...).
	// The single-quote-and-escape ballet keeps the heredoc readable: the
	// outer su -c '...' takes a single-quoted string, so we use $() and "" inside.
	javaHomeExpr := `JAVA_HOME=$(dirname $(dirname $(readlink -f "$(command -v java)")))`
	pxfPrefix := fmt.Sprintf(
		`%s PATH=%s:$PATH PXF_BASE=%s`,
		javaHomeExpr, pxfPath, pxfBase)
	log.Info("running `pxf cluster prepare` on the coordinator")
	prep := fmt.Sprintf(
		`su - %[1]s -c 'export %[2]s && pxf cluster prepare 2>&1'`,
		c.AdminUser, pxfPrefix)
	if err := runAndStream(ctx, coord, prep, log); err != nil {
		return fmt.Errorf("pxf cluster prepare: %w", err)
	}

	// 3. For each pxf_servers entry, render $PXF_BASE/servers/<name>/s3-site.xml
	// — after `prepare` has created the directory tree but BEFORE `sync`, so
	// the propagated tree includes the right credentials. SQL queries select
	// the server via &SERVER=<name> in the LOCATION URL.
	for _, srv := range ext.PXFServers {
		if err := writePXFServerS3(ctx, coord, c.AdminUser, pxfBase, srv, log); err != nil {
			return fmt.Errorf("write S3 server %q: %w", srv.Name, err)
		}
	}

	// 3b. Patch JAVA_HOME into pxf-env.sh.
	// PXF launches its JVM via gpssh on every segment host, and those non-
	// interactive shells do NOT source the gpadmin shell rc files. Setting
	// JAVA_HOME in the deployer's su -c command only fixes the coordinator.
	// The reliable fix is to write JAVA_HOME into $PXF_BASE/conf/pxf-env.sh,
	// which `pxf cluster sync` then propagates to every host. PXF sources this
	// file on every JVM startup, on every host, regardless of shell type.
	if err := patchPXFEnvJavaHome(ctx, coord, c.AdminUser, pxfBase, log); err != nil {
		return fmt.Errorf("patch JAVA_HOME in pxf-env.sh: %w", err)
	}

	// 4. pxf cluster sync — push PXF_BASE tree to all hosts (standby + segments).
	log.Info("running `pxf cluster sync` to propagate PXF_BASE to all hosts")
	sync := fmt.Sprintf(
		`su - %[1]s -c 'export %[2]s && pxf cluster sync 2>&1'`,
		c.AdminUser, pxfPrefix)
	if err := runAndStream(ctx, coord, sync, log); err != nil {
		return fmt.Errorf("pxf cluster sync: %w", err)
	}

	// 5. pxf cluster register — registers PXF with the running cluster.
	log.Info("running `pxf cluster register`")
	register := fmt.Sprintf(
		`su - %[1]s -c 'export %[2]s && pxf cluster register 2>&1'`,
		c.AdminUser, pxfPrefix)
	if err := runAndStream(ctx, coord, register, log); err != nil {
		return fmt.Errorf("pxf cluster register: %w", err)
	}

	// 6. pxf cluster start — bring up the PXF JVM service on each host.
	log.Info("running `pxf cluster start` (JVM service on every host)")
	start := fmt.Sprintf(
		`su - %[1]s -c 'export %[2]s && pxf cluster start 2>&1'`,
		c.AdminUser, pxfPrefix)
	if err := runAndStream(ctx, coord, start, log); err != nil {
		return fmt.Errorf("pxf cluster start: %w", err)
	}

	log.Info("✓ PXF cluster initialized and running")
	return nil
}

// writePXFServerS3 renders the s3a credentials for one named PXF server into
// $PXF_BASE/servers/<name>/s3-site.xml on the coordinator. It does NOT
// distribute the file — that's done by `pxf cluster sync` later.
//
// SQL queries select this server via &SERVER=<name> in the LOCATION URL:
//
//	LOCATION ('pxf://bucket/path?PROFILE=s3:text&SERVER=<name>')
//
// Multiple PXF server entries can coexist (e.g. one for MinIO, one for AWS),
// each with its own subdirectory under $PXF_BASE/servers/. Server name must
// be a simple identifier — no slashes, no whitespace.
//
// The S3 secret is read from the deployer's host environment (the variable
// named in cfg.SecretKeyEnv) rather than from the YAML, so cluster.yaml
// stays free of credentials and can be safely committed.
func writePXFServerS3(ctx context.Context, coord *ssh.Client, admin, pxfBase string, cfg config.PXFS3Server, log logx.Logger) error {
	if cfg.Name == "" {
		return fmt.Errorf("pxf_servers entry requires a name")
	}
	// Reject anything that could escape the servers/<name>/ subtree.
	if strings.ContainsAny(cfg.Name, "/\\ \t\r\n") {
		return fmt.Errorf("pxf_servers[%q].name must not contain slashes or whitespace", cfg.Name)
	}
	if cfg.SecretKeyEnv == "" {
		return fmt.Errorf("pxf_servers[%q].secret_key_env is required", cfg.Name)
	}
	secret := os.Getenv(cfg.SecretKeyEnv)
	if secret == "" {
		return fmt.Errorf("environment variable %q is empty (set it before running the deployer)", cfg.SecretKeyEnv)
	}
	if cfg.Endpoint == "" || cfg.AccessKey == "" {
		return fmt.Errorf("pxf_servers[%q] requires endpoint and access_key", cfg.Name)
	}

	pathStyle := "false"
	if cfg.PathStyleAccess {
		pathStyle = "true"
	}
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!-- Managed by whpg-deploy. Do not edit by hand. Server: %s -->
<configuration>
  <property>
    <name>fs.s3a.access.key</name>
    <value>%s</value>
  </property>
  <property>
    <name>fs.s3a.secret.key</name>
    <value>%s</value>
  </property>
  <property>
    <name>fs.s3a.endpoint</name>
    <value>%s</value>
  </property>
  <property>
    <name>fs.s3a.path.style.access</name>
    <value>%s</value>
  </property>
  <property>
    <name>fs.s3a.impl</name>
    <value>org.apache.hadoop.fs.s3a.S3AFileSystem</value>
  </property>
</configuration>
`, xmlEscape(cfg.Name), xmlEscape(cfg.AccessKey), xmlEscape(secret), xmlEscape(cfg.Endpoint), pathStyle)

	serverDir := fmt.Sprintf("%s/servers/%s", pxfBase, cfg.Name)
	dst := fmt.Sprintf("%s/s3-site.xml", serverDir)
	log.Info(fmt.Sprintf("writing PXF server %q config to %s", cfg.Name, dst))

	// Make sure the server directory exists, owned by gpadmin. `pxf cluster
	// prepare` creates servers/ but not servers/<name>/ — that's the user's
	// (or our) job. install -d is idempotent.
	mkdir := fmt.Sprintf("install -d -o %[1]s -g %[1]s -m 0755 %[2]s", admin, serverDir)
	if _, err := coord.MustRun(ctx, mkdir); err != nil {
		return err
	}

	// Upload to a tempfile in /tmp first (we connect as root), then install
	// into place as gpadmin so ownership is right.
	tmp := fmt.Sprintf("/tmp/whpg-pxf-s3-%s.%d.xml", cfg.Name, os.Getpid())
	if err := coord.Put(ctx, []byte(xml), tmp, "0600"); err != nil {
		return err
	}
	mv := fmt.Sprintf(
		`install -m 0644 -o %[1]s -g %[1]s %[2]s %[3]s && rm -f %[2]s`,
		admin, tmp, dst)
	if _, err := coord.MustRun(ctx, mv); err != nil {
		return err
	}
	return nil
}

// xmlEscape replaces the five XML special characters so credentials with
// & or < etc. don't break the config file. Hadoop XML doesn't support CDATA
// for these properties.
func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// pxfBinPath returns the path under which the PXF CLI (`pxf`) is most likely
// installed on the host. The package name varies by version:
//
//	warehouse-pg-7-pxf → /usr/local/warehouse-pg-7-pxf
//	edb-whpg7-pxf      → /usr/local/edb-whpg7-pxf  (current as of WHPG 7.4)
//
// We can't probe the host filesystem from here without an SSH round-trip per
// host, so we hardcode the colon-joined list of both candidate paths and
// rely on PATH lookup to pick the one that exists. Both directories living in
// PATH simultaneously is harmless — only one will have the binary.
//
// If a future RPM moves the binary again, add the new path here and to the
// rc-file PATH update in initPXFCluster.
func pxfBinPath(c *config.Cluster) string {
	dirs := product.PXFDirs(c)
	bins := make([]string, 0, len(dirs))
	for _, d := range dirs {
		bins = append(bins, d+"/bin")
	}
	return strings.Join(bins, ":")
}

// runAndStream runs a command on the given client and streams every output
// line into the logger with a prefix bar. Returns any error from MustRun.
func runAndStream(ctx context.Context, cli *ssh.Client, cmd string, log logx.Logger) error {
	out, err := cli.MustRun(ctx, cmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	return err
}

// patchPXFEnvJavaHome rewrites JAVA_HOME in $PXF_BASE/conf/pxf-env.sh on the
// coordinator. The file ships from the RPM with `JAVA_HOME=/usr/java/default`,
// which doesn't exist on RHEL/Rocky/Oracle Linux — those distros put OpenJDK
// under /usr/lib/jvm/java-XX-openjdk-... instead.
//
// We resolve the live JDK location on the coordinator and write a hard value.
// `pxf cluster sync` (which runs immediately after) propagates the file to
// every host. PXF sources pxf-env.sh on every JVM startup on every host, so
// segment hosts will pick up the right JAVA_HOME without needing their own
// shell rc to be set up.
//
// The function is idempotent — re-running it just re-resolves and re-writes,
// which is fine even if the path hasn't changed.
//
// Implementation note: we upload the patch script as a file rather than
// inlining it in `su -c "..."`. Heavy quoting of $(...), single-quotes, and
// regex escapes through the layers of bash/su/SSH gets unwieldy fast — file
// upload sidesteps all of that.
func patchPXFEnvJavaHome(ctx context.Context, coord *ssh.Client, admin, pxfBase string, log logx.Logger) error {
	envFile := pxfBase + "/conf/pxf-env.sh"
	script := fmt.Sprintf(`#!/bin/bash
set -e
ENV_FILE=%q
# Resolve the running JDK's home from `+"`command -v java`"+`. /usr/bin/java is
# a symlink → /etc/alternatives/java → real path under /usr/lib/jvm/...; we
# strip the trailing /bin/java to get the JAVA_HOME directory.
JBIN=$(command -v java || true)
if [ -z "$JBIN" ]; then
    echo "ERROR: no 'java' in PATH" >&2
    exit 1
fi
JREAL=$(readlink -f "$JBIN")
JH=$(dirname "$(dirname "$JREAL")")
if [ ! -d "$JH" ]; then
    echo "ERROR: resolved JAVA_HOME=$JH does not exist" >&2
    exit 1
fi
echo "Resolved JAVA_HOME=$JH (from $JBIN -> $JREAL)"

# Replace any existing JAVA_HOME line (commented or not) with the resolved one,
# or append one if no such line exists at all. The shipped pxf-env.sh has a
# commented '# export JAVA_HOME=/usr/java/default' that we want to overwrite.
if grep -qE '^[[:space:]]*#?[[:space:]]*export[[:space:]]+JAVA_HOME=' "$ENV_FILE"; then
    sed -i "s|^[[:space:]]*#\?[[:space:]]*export[[:space:]]\+JAVA_HOME=.*|export JAVA_HOME=$JH|" "$ENV_FILE"
    echo "Patched JAVA_HOME in existing line"
else
    echo "export JAVA_HOME=$JH" >> "$ENV_FILE"
    echo "Appended JAVA_HOME"
fi

# Show the final state.
grep -E '^export[[:space:]]+JAVA_HOME=' "$ENV_FILE" || { echo "ERROR: JAVA_HOME not present after patch" >&2; exit 1; }
`, envFile)

	// Upload the script as gpadmin via /tmp + install (same pattern as core-site.xml).
	tmp := fmt.Sprintf("/tmp/whpg-pxf-envpatch.%d.sh", os.Getpid())
	if err := coord.Put(ctx, []byte(script), tmp, "0700"); err != nil {
		return err
	}
	// chown to gpadmin so su - admin -c "<script>" can read+execute it.
	chown := fmt.Sprintf("chown %[1]s:%[1]s %[2]s", admin, tmp)
	if _, err := coord.MustRun(ctx, chown); err != nil {
		return err
	}

	log.Info(fmt.Sprintf("patching JAVA_HOME in %s on coordinator", envFile))
	cmd := fmt.Sprintf(`su - %s -c 'bash %s'`, admin, tmp)
	out, runErr := coord.MustRun(ctx, cmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	// Clean up the tempfile regardless.
	_, _ = coord.MustRun(ctx, fmt.Sprintf("rm -f %s", tmp))
	return runErr
}

// createDatabaseFromCoord creates a database from the coordinator using
// `createdb -p <port> <name>`. Idempotent — if the database already exists,
// createdb prints "database \"<name>\" already exists" and exits 1; we
// detect that case and treat it as success.
//
// Used for extensions that need a singleton config DB pre-created BEFORE
// the rolling restart (e.g. diskquota). Without that DB, the extension's
// shared library fails to load when clickhouse-server / postgres restart.
func createDatabaseFromCoord(ctx context.Context, pool *ssh.Pool, c *config.Cluster, dbName string, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}
	log.Info(fmt.Sprintf("─── createdb %s (singleton config db for an extension) ───", dbName))

	// Use psql with `CREATE DATABASE` and IF NOT EXISTS-style detection.
	// We can't use raw `IF NOT EXISTS` because Greenplum 7 parses it but
	// some older variants don't, so we test first then create.
	checkCmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d postgres -tAX -c "SELECT 1 FROM pg_database WHERE datname='\''%[3]s'\''" 2>&1'`,
		c.AdminUser, c.InitDB.CoordinatorPort, dbName)
	out, err := coord.MustRun(ctx, checkCmd)
	if err != nil {
		return fmt.Errorf("check existence of database %s: %w (out=%q)", dbName, err, strings.TrimSpace(out))
	}
	if strings.TrimSpace(out) == "1" {
		log.Info(fmt.Sprintf("│ database %q already exists — skipping createdb", dbName))
		return nil
	}

	// Doesn't exist. Create it with the dedicated `createdb` utility.
	cmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && createdb -p %[2]d %[3]s 2>&1'`,
		c.AdminUser, c.InitDB.CoordinatorPort, dbName)
	out, err = coord.MustRun(ctx, cmd)
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Info("│ " + line)
		}
	}
	if err != nil {
		return fmt.Errorf("createdb %s: %w", dbName, err)
	}
	log.Info(fmt.Sprintf("✓ database %q created", dbName))
	return nil
}

// resolveLibraryName figures out the shared_preload_libraries entry to use
// for an extension that requires_restart. Protects against a stale
// version-suffixed library_name in cluster.yaml (the #1 way to brick a
// fresh deploy: diskquota-2.2 in YAML but 2.3 installed → gpstart fails).
//
// Resolution order:
//  1. If ext.LibraryName is empty, use ext.Name. No verification — most
//     .so libraries match their extension name and have no version suffix.
//  2. If ext.LibraryName has no version suffix, use it as-is.
//  3. If ext.LibraryName has a version suffix (looks like 'name-X.Y'),
//     check whether the .so exists on the coordinator under
//     /usr/edb/whpg7/lib/postgresql/. If yes, use it. If not, try to
//     auto-correct from the .control file.
//
// We only check on the coordinator — if the package is on coord, it's
// expected to be on every other host (install step uses the same dnf
// commands across hosts).
func resolveLibraryName(ctx context.Context, pool *ssh.Pool, c *config.Cluster, ext config.Extension, log logx.Logger) (string, error) {
	lib := ext.LibraryName
	if lib == "" {
		return ext.Name, nil
	}

	// Has a version suffix? Pattern: <name>-<digits>.<digits>...
	hyphenIdx := strings.LastIndex(lib, "-")
	if hyphenIdx == -1 {
		return lib, nil
	}
	suffix := lib[hyphenIdx+1:]
	hasVersionSuffix := false
	if len(suffix) > 0 && suffix[0] >= '0' && suffix[0] <= '9' {
		hasVersionSuffix = true
	}
	if !hasVersionSuffix {
		return lib, nil
	}
	baseName := lib[:hyphenIdx]

	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return "", fmt.Errorf("no SSH to coordinator")
	}

	// Check whether the requested .so file exists.
	checkCmd := fmt.Sprintf(
		`test -f `+product.Home(c)+`/lib/postgresql/%s.so && echo OK || echo MISSING`,
		shellQuoteFilename(lib))
	out, err := coord.MustRun(ctx, checkCmd)
	if err == nil && strings.TrimSpace(out) == "OK" {
		log.Info(fmt.Sprintf("✓ %s.so found in "+product.Home(c)+"/lib/postgresql/", lib))
		return lib, nil
	}

	// Requested library missing. Try to auto-correct from .control file.
	log.Warn(fmt.Sprintf("⚠ %s.so NOT found on coordinator — trying to auto-correct from %s.control",
		lib, baseName))
	controlCmd := fmt.Sprintf(
		`grep -E '^[[:space:]]*default_version[[:space:]]*=' `+product.Home(c)+`/share/postgresql/extension/%s.control 2>/dev/null | head -1`,
		shellQuoteFilename(baseName))
	out, err = coord.MustRun(ctx, controlCmd)
	if err != nil || strings.TrimSpace(out) == "" {
		return "", fmt.Errorf("library %s.so not found and could not read %s.control to auto-correct (is the package installed?)",
			lib, baseName)
	}
	// default_version = '2.3'
	parts := strings.SplitN(strings.TrimSpace(out), "=", 2)
	if len(parts) != 2 {
		return "", fmt.Errorf("unexpected format in %s.control: %q", baseName, out)
	}
	detected := strings.Trim(strings.TrimSpace(parts[1]), `'"`)
	if detected == "" {
		return "", fmt.Errorf("default_version is empty in %s.control", baseName)
	}
	corrected := baseName + "-" + detected

	// Verify the corrected version's .so exists.
	checkCmd2 := fmt.Sprintf(
		`test -f `+product.Home(c)+`/lib/postgresql/%s.so && echo OK || echo MISSING`,
		shellQuoteFilename(corrected))
	out, err = coord.MustRun(ctx, checkCmd2)
	if err != nil || strings.TrimSpace(out) != "OK" {
		return "", fmt.Errorf("auto-correction failed: %s.so also missing (suggested by %s.control). Check 'ls "+product.Home(c)+"/lib/postgresql/' for the right version",
			corrected, baseName)
	}

	log.Warn(fmt.Sprintf("→ auto-corrected library_name: %s → %s (per %s.control: default_version=%s)",
		lib, corrected, baseName, detected))
	log.Warn(fmt.Sprintf("  please update cluster.yaml extensions[].library_name to %q", corrected))
	return corrected, nil
}

// shellQuoteFilename is a simple shell-safe filename escaper. Filenames
// in /usr/edb/whpg7/ are alphanumeric + dot + dash, so we just reject
// anything else to avoid a shell-injection vector.
func shellQuoteFilename(s string) string {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') &&
			!(r >= '0' && r <= '9') && r != '.' && r != '-' && r != '_' {
			// Refuse — return a clearly-broken value so the test fails
			// gracefully instead of being interpolated into shell.
			return "INVALID_FILENAME_REJECTED"
		}
	}
	return s
}
