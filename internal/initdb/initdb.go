package initdb

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/product"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

// Run generates a gpinitsystem_config + hostfile on the coordinator,
// then runs `gpinitsystem` as gpadmin. If a standby is configured, it also runs
// `gpinitstandby` after the primary cluster comes up.
//
// This stage is idempotent in the sense that if the cluster is already initialized
// (data dirs contain a postgresql.conf), gpinitsystem will refuse and we surface
// that error instead of pretending we succeeded. The user can then run `gpdeletesystem`
// manually if they want to redo bring-up.
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}

	// Sanity: the coordinator data dir must exist (datadirs stage creates it).
	if _, err := coord.MustRun(ctx, fmt.Sprintf("test -d %s", c.DataDirs.CoordinatorDir)); err != nil {
		return fmt.Errorf("coordinator dir %s missing — run datadirs stage first", c.DataDirs.CoordinatorDir)
	}

	cfgPath := fmt.Sprintf("/home/%s/gpinitsystem_config", c.AdminUser)
	hostPath := fmt.Sprintf("/home/%s/hostfile", c.AdminUser)

	cfgFile, err := buildInitConfig(c, hostPath)
	if err != nil {
		return fmt.Errorf("invalid gpinitsystem config: %w", err)
	}
	hostFile := buildSegmentHostfile(c)

	log.Info("writing gpinitsystem_config to coordinator")
	if err := coord.Put(ctx, []byte(cfgFile), cfgPath, "0644"); err != nil {
		return fmt.Errorf("write gpinitsystem_config: %w", err)
	}
	if _, err := coord.MustRun(ctx, fmt.Sprintf("chown %[1]s:%[1]s %s", c.AdminUser, cfgPath)); err != nil {
		return err
	}

	// Echo the generated config to the streaming log so the operator can review
	// the parameters that gpinitsystem will see, without ssh'ing in to cat the file.
	log.Info("─── BEGIN gpinitsystem_config ───────────────────────────────")
	for _, line := range strings.Split(strings.TrimRight(cfgFile, "\n"), "\n") {
		log.Info("│ " + line)
	}
	log.Info("─── END gpinitsystem_config ─────────────────────────────────")

	log.Info(fmt.Sprintf("writing hostfile with %d segment hosts", len(c.Segments)))
	if err := coord.Put(ctx, []byte(hostFile), hostPath, "0644"); err != nil {
		return fmt.Errorf("write hostfile: %w", err)
	}
	if _, err := coord.MustRun(ctx, fmt.Sprintf("chown %[1]s:%[1]s %s", c.AdminUser, hostPath)); err != nil {
		return err
	}

	// Echo the segment hostfile too — small but worth showing.
	log.Info("─── BEGIN hostfile ─────────────────────────────")
	for _, line := range strings.Split(strings.TrimRight(hostFile, "\n"), "\n") {
		log.Info("│ " + line)
	}
	log.Info("─── END hostfile ───────────────────────────────")

	// Persist gpadmin env BEFORE running gpinitsystem.
	// Two reasons: (1) if gpinitsystem fails partway, the operator still has a
	// usable shell next time they `su - gpadmin`, (2) gpinitsystem itself sources
	// the gpadmin shell rcs when it ssh-fans-out.
	//
	// CRITICAL: we write the block to BOTH .bashrc AND .bash_profile.
	//   - .bashrc is read by interactive non-login shells (e.g. `bash` from another shell)
	//   - .bash_profile is read by login shells (e.g. `su - gpadmin`, `ssh gpadmin@host`)
	// On a fresh useradd-ed gpadmin account on RHEL, .bash_profile may not exist or
	// may not source .bashrc — so writing to .bashrc alone leaves login shells
	// without the env. Writing to both is the only reliable way.
	bashrcBlock := fmt.Sprintf(
		`# >>> whpg-deploy >>>
source %[1]s/greenplum_path.sh
source %[1]s/greenplum_clients_path.sh
export %[9]s=%[2]s/gpseg-1
export PGPORT=%[3]d
export PGUSER=%[4]s
export PGDATABASE=%[5]s
# Auto-detect PXF install (RPM may be %[6]s-pxf or warehouse-pg-%[7]d-pxf);
# the script is harmless if PXF isn't installed yet.
for _pxfdir in %[8]s; do
  if [ -x "$_pxfdir/bin/pxf" ]; then
    export PATH="$_pxfdir/bin:$PATH"
    export PXF_BASE=/usr/local/pxf-base
    break
  fi
done
unset _pxfdir
# Auto-detect JAVA_HOME from whichever JDK is installed. PXF requires it set
# explicitly because its bundled default (/usr/java/default) doesn't exist on
# RHEL/Rocky. We resolve from $(which java) → strip trailing /bin/java.
if command -v java >/dev/null 2>&1; then
  _javabin=$(readlink -f "$(command -v java)" 2>/dev/null)
  [ -n "$_javabin" ] && export JAVA_HOME="${_javabin%%/bin/java}"
  unset _javabin
fi
# <<< whpg-deploy <<<`,
		product.Home(c), c.DataDirs.CoordinatorDir, c.InitDB.CoordinatorPort, c.AdminUser, c.InitDB.DBName,
		product.PkgPrefix(c), product.Major(c), strings.Join(product.PXFDirs(c), " "), product.DataDirEnv(c))

	// If force_reinit is set, wipe any existing cluster BEFORE writing the env
	// block. The teardown strips the # >>> whpg-deploy >>> block from gpadmin's
	// rc files (step 5 of wipeExistingCluster) — if we wrote the env block first,
	// the teardown would immediately undo it.
	if c.InitDB.ForceReinit {
		log.Info("force_reinit: tearing down any existing cluster before re-initialization")
		if err := wipeExistingCluster(ctx, pool, c, log); err != nil {
			return fmt.Errorf("force_reinit teardown: %w", err)
		}
	}

	log.Info("writing whpg-deploy block to ~gpadmin/.bashrc and ~gpadmin/.bash_profile")
	// Strategy: SCP-upload the block as a standalone file (~/.whpg-env), then for
	// each shell rc file, REMOVE any existing whpg-deploy block and APPEND a fresh
	// copy. This is true idempotency — the final state is identical regardless of
	// what was there before, and a previously-broken block (from earlier deployer
	// versions where `\n` ended up as literal characters) gets cleaned up automatically.
	envSnippetPath := fmt.Sprintf("/home/%s/.whpg-env", c.AdminUser)
	// Add a leading newline so when cat'd at end-of-file the block doesn't
	// concatenate with whatever was last on the previous line.
	snippet := "\n" + bashrcBlock + "\n"
	if err := coord.Put(ctx, []byte(snippet), envSnippetPath, "0644"); err != nil {
		return fmt.Errorf("stage env snippet: %w", err)
	}
	if _, err := coord.MustRun(ctx, fmt.Sprintf("chown %[1]s:%[1]s %s", c.AdminUser, envSnippetPath)); err != nil {
		return fmt.Errorf("chown env snippet: %w", err)
	}
	// For each rc file:
	//   1. touch it (in case it doesn't exist yet on a fresh useradd)
	//   2. sed -i to delete any existing whpg-deploy block (between the markers)
	//   3. cat the new snippet onto the end
	// All as gpadmin so file ownership stays correct. The sed range deletes
	// inclusive of both marker lines.
	rewriteCmd := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'for f in ~/.bashrc ~/.bash_profile; do `+
			`touch "$f" && `+
			`sed -i "/# >>> whpg-deploy >>>/,/# <<< whpg-deploy <<</d" "$f" && `+
			`cat %s >> "$f"; `+
			`done'`,
		c.AdminUser, envSnippetPath)
	if _, err := coord.MustRun(ctx, rewriteCmd); err != nil {
		return fmt.Errorf("rewrite gpadmin shell rc files: %w", err)
	}
	log.Info("✓ whpg-deploy env block installed in ~gpadmin/.bashrc and ~gpadmin/.bash_profile")

	// Idempotency guard: if a cluster is already initialized at the coordinator
	// data directory and the operator hasn't asked for a wipe (force_reinit),
	// skip gpinitsystem. gpinitsystem refuses to run against populated data dirs
	// and exits >=2, so without this guard a re-run of the initdb step against a
	// healthy, already-created cluster would fail. Note the env block above was
	// (re)written first, so a re-run also repairs gpadmin's shell env (e.g. an
	// older MASTER/COORDINATOR_DATA_DIRECTORY mismatch) without touching the data.
	if !c.InitDB.ForceReinit {
		probe := fmt.Sprintf(`test -d %s/gpseg-1 && echo __WHPG_EXISTS__ || true`, c.DataDirs.CoordinatorDir)
		if probeOut, _ := coord.MustRun(ctx, probe); strings.Contains(probeOut, "__WHPG_EXISTS__") {
			log.Info(fmt.Sprintf("coordinator data directory %s/gpseg-1 already exists — cluster is already initialized; skipping gpinitsystem.", c.DataDirs.CoordinatorDir))
			log.Info("(set initdb.force_reinit: true to tear down and re-create from scratch)")
			return nil
		}
	}

	// gpinitsystem flags:
	//   -a       run non-interactively (no y/n prompt; -a alone is sufficient)
	//   -c FILE  config file
	//
	// Everything else lives IN the config file:
	//   - MACHINE_LIST_FILE replaces the -h flag
	//   - MIRROR_DATA_DIRECTORY (when set) enables mirroring with default placement
	//   - mirror placement: group is default; spread is no longer a -S flag in WHPG 7
	//
	// We previously added -h, -S, -s flags but gpinitsystem rejected the combo
	// (printed help, exited fast, broke the `yes` pipe with SIGPIPE → status 141).
	// The config-only approach is what the WHPG 7 docs show in their reference.
	flags := []string{"-a", "-c", cfgPath}
	if c.Standby != nil {
		// Standby still needs -s on the command line — it's not a config-file param.
		flags = append(flags, "-s", c.Standby.Hostname)
	}

	// Run gpinitsystem as gpadmin login shell — the exact equivalent of:
	//   sudo su - gpadmin
	//   source <home>/greenplum_path.sh
	//   gpinitsystem -a -c /home/gpadmin/gpinitsystem_config
	//
	// gpinitsystem's exit codes: 0 = clean, 1 = created WITH non-fatal warnings
	// (its SCAN_LOG step flags any WARN lines in the log — often just leftovers
	// from an earlier run the same day), 2 = real failure. We must treat exit 1
	// as success: the instance IS created. Only exit >=2 is a genuine failure.
	cmd := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && { gpinitsystem %s 2>&1; rc=$?; [ "$rc" -le 1 ] && exit 0 || exit "$rc"; }'`,
		c.AdminUser, strings.Join(flags, " "))

	log.Info(fmt.Sprintf("running (as gpadmin login shell): gpinitsystem %s", strings.Join(flags, " ")))
	log.Info("(this can take several minutes; gpinitsystem output streams below)")
	var out string
	out, err = coord.MustRun(ctx, cmd)
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		log.Info(line)
	}
	if err != nil {
		// On failure (exit >=2), dump the most recent gpinitsystem log file to
		// make diagnosis possible without ssh'ing in. Lives in ~gpadmin/gpAdminLogs/.
		log.Error(fmt.Sprintf("gpinitsystem failed: %v", err))
		dumpAdminLog(ctx, coord, c.AdminUser, log)
		return fmt.Errorf("gpinitsystem failed: %w", err)
	}

	// gpinitsystem exited 0 or 1. If its log-scanner flagged warnings (exit 1),
	// say so plainly so the green result isn't mistaken for a problem — the
	// instance was created either way.
	if strings.Contains(out, "warnings or errors") || strings.Contains(out, "[WARN]") {
		log.Info("note: gpinitsystem reported non-fatal warnings (exit 1) — typically log-scan artifacts from an earlier attempt the same day. The instance was created successfully; review ~gpadmin/gpAdminLogs if you want the detail.")
	}
	log.Info("✓ gpinitsystem completed — Greenplum/WHPG instance created")

	// Post-run summary. gpinitsystem prints two reminders at the end of a successful
	// run ("source greenplum_path.sh", "export COORDINATOR_DATA_DIRECTORY=..."). The
	// deployer has already done both — they're in gpadmin's .bashrc from the block
	// we wrote earlier in this stage. Show the operator what's now in place so they
	// know they don't need to do anything manually.

	// Read back the deploy block we wrote, to prove it landed and let the operator
	// see exactly what variables are now active for gpadmin shells. We use grep
	// with -A100 (after-context up to closing marker) rather than awk's range
	// expression, because awk's `/>>>/,/<<</` syntax has nasty quoting issues
	// when run through `sudo -u ... bash -c "..."` — the `>>>` and `<<<` inside
	// the awk pattern can be misinterpreted as shell redirections.
	//
	// We check .bash_profile FIRST because that's what `su - gpadmin` reads.
	// If the operator does `bash` (non-login) or sources .bashrc directly, we
	// fall back to .bashrc.
	readBlock := fmt.Sprintf(
		`sudo -u %[1]s bash -c '
for f in ~/.bash_profile ~/.bashrc; do
  if [ -f "$f" ] && grep -q "whpg-deploy >>>" "$f"; then
    echo "# from $f:"
    sed -n "/whpg-deploy >>>/,/whpg-deploy <<</p" "$f"
    exit 0
  fi
done
exit 1
'`, c.AdminUser)
	bashrcContent, readErr := coord.MustRun(ctx, readBlock)

	// Create additional databases listed in initdb.databases_to_create.
	// These are needed before the extensions step runs CREATE EXTENSION
	// against any database other than db_name.
	if err := createExtraDatabases(ctx, coord, c, log); err != nil {
		return fmt.Errorf("create extra databases: %w", err)
	}

	log.Info("─── ✓ cluster initialized successfully ──────────────────────")
	log.Info("│")
	log.Info("│  gpinitsystem normally reminds you to:")
	log.Info("│    1. source " + product.Home(c) + "/greenplum_path.sh")
	log.Info(fmt.Sprintf("│    2. export "+product.DataDirEnv(c)+"=%s/gpseg-1", c.DataDirs.CoordinatorDir))
	log.Info("│")
	log.Info("│  Both are already configured for the gpadmin user via")
	log.Info("│  ~gpadmin/.bashrc + ~gpadmin/.bash_profile. Current block:")
	log.Info("│")
	if readErr != nil || strings.TrimSpace(bashrcContent) == "" {
		log.Warn("│    (could not find whpg-deploy block in either .bashrc or .bash_profile)")
		log.Warn("│    Fix manually:")
		log.Warn(fmt.Sprintf("│      sudo su - %s", c.AdminUser))
		log.Warn("│      cat ~/.whpg-env >> ~/.bash_profile")
	} else {
		for _, line := range strings.Split(strings.TrimRight(bashrcContent, "\n"), "\n") {
			log.Info("│    " + line)
		}
	}
	log.Info("│")
	log.Info("│  To use the cluster:")
	log.Info(fmt.Sprintf("│    sudo su - %s    # picks up the env automatically", c.AdminUser))
	log.Info("│    gpstate -s          # check segment status")
	log.Info(fmt.Sprintf("│    psql -h %s -p %d -d %s",
		c.Coordinator.Hostname, c.InitDB.CoordinatorPort, c.InitDB.DBName))
	log.Info("│")
	log.Info("─────────────────────────────────────────────────────────────")
	return nil
}

// dumpAdminLog tails the most recent gpinitsystem log on the coordinator into
// the streaming UI log so the operator can diagnose without ssh'ing in.
func dumpAdminLog(ctx context.Context, coord *ssh.Client, adminUser string, log logx.Logger) {
	cmd := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'ls -1t ~/gpAdminLogs/gpinitsystem_*.log 2>/dev/null | head -1 | xargs -r tail -120'`,
		adminUser)
	out, err := coord.MustRun(ctx, cmd)
	if err != nil {
		log.Warn(fmt.Sprintf("could not fetch gpinitsystem log: %v", err))
		return
	}
	if strings.TrimSpace(out) == "" {
		log.Warn("no gpinitsystem log file found in ~gpadmin/gpAdminLogs/")
		return
	}
	log.Error("─── tail of most recent gpinitsystem log ──────────────────")
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		log.Error("│ " + line)
	}
	log.Error("─── end of log ─────────────────────────────────────────────")
}

// wipeExistingCluster tears down any prior gpinitsystem state so that a fresh
// gpinitsystem can succeed. The sequence is:
//  1. Best-effort `gpstop -a -M immediate` on the coordinator (in case a
//     running cluster needs graceful shutdown).
//  2. pkill any lingering postgres processes owned by gpadmin on every host.
//  3. rm -rf the CONTENTS of every data dir on every host (but keep the
//     dir itself, with gpadmin ownership and 0700 perms).
//
// All steps are best-effort except the final rm — if we can't clear the data
// dirs, we fail loudly because gpinitsystem will reject a non-empty target.
func wipeExistingCluster(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	coord := pool.Get(c.Coordinator.Address)
	if coord == nil {
		return fmt.Errorf("no SSH to coordinator")
	}

	// Step 1: gentle gpstop. Ignore errors — there may be no running cluster.
	log.Info("attempting graceful gpstop -a -M immediate (ignoring errors)")
	gpstop := fmt.Sprintf(
		`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && export `+product.DataDirEnv(c)+`=%[2]s/gpseg-1 && gpstop -a -M immediate 2>&1' || true`,
		c.AdminUser, c.DataDirs.CoordinatorDir)
	if out, _ := coord.MustRun(ctx, gpstop); strings.TrimSpace(out) != "" {
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if line != "" {
				log.Info("│ " + line)
			}
		}
	}

	// Step 2: pkill stragglers on every host. -9 because we're going to wipe
	// their data dirs anyway. `|| true` so missing-process exit code doesn't fail.
	log.Info("killing any postgres processes owned by " + c.AdminUser + " on every host")
	if err := pool.FanOut(ctx, 16, func(ctx context.Context, host string, cli *ssh.Client) error {
		_, err := cli.MustRun(ctx, fmt.Sprintf("pkill -9 -u %s postgres 2>/dev/null; pkill -9 -u %s -f gpsync 2>/dev/null; true", c.AdminUser, c.AdminUser))
		if err != nil {
			log.Warn(fmt.Sprintf("[%s] pkill non-fatal: %v", host, err))
		}
		return nil
	}); err != nil {
		log.Warn(fmt.Sprintf("pkill fan-out had issues (continuing): %v", err))
	}

	// Step 3: clear data directory contents. We rm -rf the contents (using a glob
	// inside the dir) rather than removing the dir itself, because the dir already
	// has the right owner/perms from the datadirs step.
	log.Info("clearing data directory contents on every host")

	// Coordinator: clear coordinator dir
	clearCoord := fmt.Sprintf(
		`bash -c 'shopt -s dotglob nullglob; rm -rf %s/*'`,
		c.DataDirs.CoordinatorDir)
	if _, err := coord.MustRun(ctx, clearCoord); err != nil {
		return fmt.Errorf("[%s] clear coordinator dir: %w", c.Coordinator.Hostname, err)
	}
	log.Info(fmt.Sprintf("[%s] cleared %s", c.Coordinator.Hostname, c.DataDirs.CoordinatorDir))

	// Every segment host: clear primary + mirror dirs
	dirsToWipe := append([]string{}, c.DataDirs.SegmentDirs...)
	if c.InitDB.EnableMirroring {
		mirrors := c.DataDirs.MirrorDirs
		if len(mirrors) == 0 {
			for _, d := range c.DataDirs.SegmentDirs {
				mirrors = append(mirrors, d+"_mirror")
			}
		}
		dirsToWipe = append(dirsToWipe, mirrors...)
	}

	for _, seg := range c.Segments {
		seg := seg
		cli := pool.Get(seg.Address)
		if cli == nil {
			return fmt.Errorf("no SSH to segment host %s", seg.Address)
		}
		for _, d := range dirsToWipe {
			clearCmd := fmt.Sprintf(
				`bash -c 'shopt -s dotglob nullglob; rm -rf %s/*'`, d)
			if _, err := cli.MustRun(ctx, clearCmd); err != nil {
				return fmt.Errorf("[%s] clear %s: %w", seg.Hostname, d, err)
			}
			log.Info(fmt.Sprintf("[%s] cleared %s", seg.Hostname, d))
		}
	}

	// Step 4: also wipe gpadmin's gpAdminLogs from prior runs so the dump-on-fail
	// helper doesn't surface stale logs from yesterday's failed attempt.
	log.Info("rotating ~gpadmin/gpAdminLogs (preserving directory)")
	rotate := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'mkdir -p ~/gpAdminLogs.old; mv ~/gpAdminLogs/gpinitsystem_*.log ~/gpAdminLogs.old/ 2>/dev/null; true'`,
		c.AdminUser)
	if _, err := coord.MustRun(ctx, rotate); err != nil {
		log.Warn(fmt.Sprintf("could not rotate gpAdminLogs (non-fatal): %v", err))
	}

	// Step 5: also remove any prior whpg-deploy block from gpadmin's rc files so
	// re-running the deployer adds a fresh, correct block instead of skipping
	// because the marker is already there from a (possibly broken) prior run.
	log.Info("clearing prior whpg-deploy block from gpadmin shell rc files")
	clearRc := fmt.Sprintf(
		`sudo -u %[1]s bash -c 'for f in ~/.bashrc ~/.bash_profile; do [ -f "$f" ] && sed -i "/# >>> whpg-deploy >>>/,/# <<< whpg-deploy <<</d" "$f"; true; done'`,
		c.AdminUser)
	if _, err := coord.MustRun(ctx, clearRc); err != nil {
		log.Warn(fmt.Sprintf("could not clear prior rc block (non-fatal): %v", err))
	}

	log.Info("teardown complete — proceeding with gpinitsystem")
	return nil
}

// buildInitConfig produces a gpinitsystem_config file. WHPG 7 renamed the
// MASTER_* keys to COORDINATOR_*; WHPG 6 (Greenplum 6) predates that and only
// accepts MASTER_*. The keyword is therefore derived from the cluster version
// via product.NodeKeyword(c) rather than hardcoded.
//
// Constraint: MIRROR_DATA_DIRECTORY must list exactly as many paths as
// DATA_DIRECTORY (one mirror per primary). gpinitsystem refuses to run otherwise.
// We derive mirrors from primaries when the user didn't list them, and validate
// the lengths match when they did.
func buildInitConfig(c *config.Cluster, hostPath string) (string, error) {
	primaryDirs := c.DataDirs.SegmentDirs
	if len(primaryDirs) == 0 {
		return "", fmt.Errorf("data_dirs.segment_dirs is empty — at least one primary path is required")
	}
	// Trim to PrimariesPerHost ONLY if the user listed extra paths and explicitly
	// set PrimariesPerHost. Otherwise PrimariesPerHost == len(primaryDirs) implicitly.
	if c.InitDB.PrimariesPerHost > 0 && len(primaryDirs) > c.InitDB.PrimariesPerHost {
		primaryDirs = primaryDirs[:c.InitDB.PrimariesPerHost]
	}

	var mirrorDirs []string
	if c.InitDB.EnableMirroring {
		mirrorDirs = c.DataDirs.MirrorDirs
		if len(mirrorDirs) == 0 {
			// Auto-derive mirror dirs from primaries by appending "_mirror".
			for _, d := range primaryDirs {
				mirrorDirs = append(mirrorDirs, d+"_mirror")
			}
		}
		if len(mirrorDirs) != len(primaryDirs) {
			return "", fmt.Errorf(
				"mirror count mismatch: %d primary dir(s) but %d mirror dir(s) — gpinitsystem requires exactly one mirror per primary",
				len(primaryDirs), len(mirrorDirs))
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# gpinitsystem config generated by whpg-deploy\n")
	fmt.Fprintf(&b, "ARRAY_NAME=\"WHPG %s\"\n", c.Version)
	fmt.Fprintf(&b, "SEG_PREFIX=gpseg\n")
	fmt.Fprintf(&b, "PORT_BASE=%d\n", c.InitDB.PrimaryPortBase)
	fmt.Fprintf(&b, "declare -a DATA_DIRECTORY=(%s)\n", strings.Join(primaryDirs, " "))
	// WHPG 6 uses MASTER_*; WHPG 7 uses COORDINATOR_*. GP6 does not accept
	// the COORDINATOR_* spellings, so derive the keyword from the version.
	kw := product.NodeKeyword(c)
	fmt.Fprintf(&b, "%s_HOSTNAME=%s\n", kw, c.Coordinator.Hostname)
	fmt.Fprintf(&b, "%s_DIRECTORY=%s\n", kw, c.DataDirs.CoordinatorDir)
	fmt.Fprintf(&b, "%s_PORT=%d\n", kw, c.InitDB.CoordinatorPort)
	fmt.Fprintf(&b, "TRUSTED_SHELL=ssh\n")
	fmt.Fprintf(&b, "ENCODING=%s\n", c.InitDB.Encoding)
	fmt.Fprintf(&b, "DATABASE_NAME=%s\n", c.InitDB.DBName)
	// MACHINE_LIST_FILE replaces the -h flag — gpinitsystem reads the segment
	// hosts from this file and we don't pass -h on the command line.
	fmt.Fprintf(&b, "MACHINE_LIST_FILE=%s\n", hostPath)
	if c.InitDB.EnableMirroring {
		fmt.Fprintf(&b, "MIRROR_PORT_BASE=%d\n", c.InitDB.MirrorPortBase)
		fmt.Fprintf(&b, "declare -a MIRROR_DATA_DIRECTORY=(%s)\n", strings.Join(mirrorDirs, " "))
	}
	return b.String(), nil
}

func buildSegmentHostfile(c *config.Cluster) string {
	var lines []string
	for _, s := range c.Segments {
		lines = append(lines, s.Hostname)
	}
	return strings.Join(lines, "\n") + "\n"
}

// createExtraDatabases runs `CREATE DATABASE ... IF NOT EXISTS` (well,
// the postgres equivalent — there's no IF NOT EXISTS for CREATE DATABASE
// before postgres 9.x, so we check first). Used to set up databases that
// extensions: entries reference, since CREATE EXTENSION needs the database
// to already exist.
//
// Database names are validated by the same identifier regex as extension
// names (config.Validate enforces it via the same path). They're owned by
// the admin user.
func createExtraDatabases(ctx context.Context, coord *ssh.Client, c *config.Cluster, log logx.Logger) error {
	if len(c.InitDB.DatabasesToCreate) == 0 {
		return nil
	}
	log.Info(fmt.Sprintf("creating %d additional database(s) listed in databases_to_create",
		len(c.InitDB.DatabasesToCreate)))
	for _, db := range c.InitDB.DatabasesToCreate {
		// Skip if it's the default database — that one is already created by gpinitsystem.
		if db == c.InitDB.DBName {
			continue
		}
		// Two-step: check existence, then CREATE if missing. Single-step alternative
		// (CREATE DATABASE in a DO block) doesn't work because CREATE DATABASE
		// can't be executed inside a transaction or a function body.
		check := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -t -A -c "select 1 from pg_database where datname = '"'"'%[4]s'"'"';" 2>&1'`,
			c.AdminUser, c.InitDB.CoordinatorPort, c.InitDB.DBName, db)
		out, err := coord.MustRun(ctx, check)
		if err != nil {
			return fmt.Errorf("check existence of database %q: %w", db, err)
		}
		if strings.TrimSpace(out) == "1" {
			log.Info(fmt.Sprintf("│ database %q already exists — skipping", db))
			continue
		}
		create := fmt.Sprintf(
			`su - %[1]s -c 'source `+product.Home(c)+`/greenplum_path.sh && psql -p %[2]d -d %[3]s -X -c "CREATE DATABASE %[4]s OWNER %[1]s;" 2>&1'`,
			c.AdminUser, c.InitDB.CoordinatorPort, c.InitDB.DBName, db)
		out, err = coord.MustRun(ctx, create)
		for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
			if strings.TrimSpace(line) != "" {
				log.Info("│ " + line)
			}
		}
		if err != nil {
			return fmt.Errorf("CREATE DATABASE %q: %w", db, err)
		}
		log.Info(fmt.Sprintf("│ created database %q owned by %s", db, c.AdminUser))
	}
	return nil
}
