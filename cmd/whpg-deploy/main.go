package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/EnterpriseDB/whpg-deploy/internal/collector"
	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/datadirs"
	"github.com/EnterpriseDB/whpg-deploy/internal/env"
	"github.com/EnterpriseDB/whpg-deploy/internal/extensions"
	"github.com/EnterpriseDB/whpg-deploy/internal/initdb"
	"github.com/EnterpriseDB/whpg-deploy/internal/install"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/loki"
	"github.com/EnterpriseDB/whpg-deploy/internal/osprep"
	"github.com/EnterpriseDB/whpg-deploy/internal/perftest"
	"github.com/EnterpriseDB/whpg-deploy/internal/preflight"
	"github.com/EnterpriseDB/whpg-deploy/internal/prometheus"
	"github.com/EnterpriseDB/whpg-deploy/internal/reset"
	"github.com/EnterpriseDB/whpg-deploy/internal/resgroup"
	"github.com/EnterpriseDB/whpg-deploy/internal/smoketest"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
	"github.com/EnterpriseDB/whpg-deploy/internal/sshkeys"
	"github.com/EnterpriseDB/whpg-deploy/internal/verify"
	"github.com/EnterpriseDB/whpg-deploy/internal/wem"
	"github.com/EnterpriseDB/whpg-deploy/internal/wizard"
)

// stderrLogger writes step progress to standard error for the CLI.
type stderrLogger struct{}

func (stderrLogger) Info(msg string)  { log.Println(msg) }
func (stderrLogger) Warn(msg string)  { log.Println("warn:", msg) }
func (stderrLogger) Error(msg string) { log.Println("error:", msg) }

var _ logx.Logger = stderrLogger{}

var configPath string
var envPath string

func main() {
	root := &cobra.Command{
		Use:   "whpg-deploy",
		Short: "Automated deployer for EDB Postgres AI for WarehousePG 7.4",
		// PersistentPreRunE runs before every subcommand. We use it to load
		// the .env file and tee logs to disk. Doing this in main() instead
		// would run for `whpg-deploy --help` too, which is noisy and creates
		// empty log files.
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			ec, err := env.Load(envPath)
			if err != nil {
				return err
			}
			// `init` and `validate` don't need a writable log dir — skip the
			// log file plumbing for them so they work in unprivileged shells.
			switch cmd.Name() {
			case "init", "validate", "help":
				return nil
			}
			if err := os.MkdirAll(ec.LogDir, 0o755); err == nil {
				if f, ferr := os.OpenFile(ec.AuditLogPath,
					os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); ferr == nil {
					// Tee log output to both stderr and the audit log file.
					log.SetOutput(io.MultiWriter(os.Stderr, f))
					log.Printf("audit log: %s", ec.AuditLogPath)
					if ec.EnvFileLoaded != "" {
						log.Printf("env file:  %s", ec.EnvFileLoaded)
					}
				}
			}
			return nil
		},
	}
	root.PersistentFlags().StringVarP(&configPath, "config", "c", "cluster.yaml", "path to cluster config YAML")
	root.PersistentFlags().StringVarP(&envPath, "env", "e", "", "path to .env file (default: ./.env, then ~/.config/whpg-deploy/env)")

	root.AddCommand(
		cmdPreflight(),
		cmdOSPrep(),
		cmdInstall(),
		cmdSSHKeys(),
		cmdDataDirs(),
		cmdVerify(),
		cmdInitDB(),
		cmdResGroup(),
		cmdExtensions(),
		cmdSmokeTest(),
		cmdPerfTest(),
		cmdPrometheus(),
		cmdLoki(),
		cmdCollector(),
		cmdWEM(),
		cmdAll(),
		cmdFrom(),
		cmdPsql(),
		cmdInit(),
		cmdValidate(),
		cmdReset(),
	)

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func loadAndConnect(ctx context.Context) (*config.Cluster, *ssh.Pool, error) {
	c, err := config.Load(configPath)
	if err != nil {
		return nil, nil, err
	}
	pool := ssh.NewPool()
	// Register a reconnect callback the pool can use after host reboots etc.
	pool.SetDialFn(func(host string) (*ssh.Client, error) {
		return ssh.Dial(host, c.SSH.Port, c.SSH.User, c.SSH.PrivateKeyPath)
	})
	for _, h := range c.AllHosts() {
		cli, err := ssh.Dial(h.Address, c.SSH.Port, c.SSH.User, c.SSH.PrivateKeyPath)
		if err != nil {
			pool.Close()
			return nil, nil, fmt.Errorf("dial %s: %w", h.Address, err)
		}
		pool.Add(h.Address, cli)
	}
	// Log every command issued over SSH, with secret redaction. Same logger as
	// the steps use, so commands and step messages interleave naturally on stderr.
	pool.SetLogger(stderrLogger{})
	return c, pool, nil
}

func withCtx(fn func(ctx context.Context) error) func(*cobra.Command, []string) error {
	return func(*cobra.Command, []string) error {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return fn(ctx)
	}
}

func cmdPreflight() *cobra.Command {
	return &cobra.Command{
		Use:   "preflight",
		Short: "Validate OS, RAM, and XFS filesystem on every host",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			dirs := append([]string{c.DataDirs.CoordinatorDir}, c.DataDirs.SegmentDirs...)
			if err := preflight.Run(ctx, pool, dirs, c.InitDB.AllowRootEBSTest, stderrLogger{}); err != nil {
				return err
			}
			log.Println("preflight OK")
			return nil
		}),
	}
}

// cmdOSPrep runs the OS preparation step in isolation. The same logic also
// runs as the first half of `whpg-deploy install`, but exposing it standalone
// makes the CLI's step list match the UI's pipeline 1-to-1.
func cmdOSPrep() *cobra.Command {
	return &cobra.Command{
		Use:   "osprep",
		Short: "Create gpadmin and apply OS tunables (sysctl, limits, RemoveIPC, sshd MaxStartups)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := osprep.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("osprep OK")
			return nil
		}),
	}
}

func cmdInstall() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "OS prep + install warehouse-pg-7 from the EDB repo (= osprep + install combined)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := osprep.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return fmt.Errorf("os prep: %w", err)
			}
			if err := install.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return fmt.Errorf("install: %w", err)
			}
			log.Println("install OK")
			return nil
		}),
	}
}

func cmdSSHKeys() *cobra.Command {
	return &cobra.Command{
		Use:   "ssh-keys",
		Short: "Set up passwordless SSH for the gpadmin user (1-n then n-n via gpssh-exkeys)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := sshkeys.Setup(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("ssh-keys OK")
			return nil
		}),
	}
}

func cmdVerify() *cobra.Command {
	return &cobra.Command{
		Use:   "verify",
		Short: "Run gpssh-based verification across the cluster",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := verify.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("verify OK")
			return nil
		}),
	}
}

func cmdDataDirs() *cobra.Command {
	return &cobra.Command{
		Use:   "datadirs",
		Short: "Create coordinator and segment data directories on every host",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := datadirs.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("datadirs OK")
			return nil
		}),
	}
}

func cmdInitDB() *cobra.Command {
	return &cobra.Command{
		Use:   "initdb",
		Short: "Generate gpinitsystem_config and run gpinitsystem (and gpinitstandby if applicable)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := initdb.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("initdb OK — cluster is up")
			return nil
		}),
	}
}

// cmdResGroup activates whpg's cgroup-v2 resource manager. Runs after
// initdb (cluster must exist for gpconfig). Requires the kernel-level
// cgroup setup from osprep (os.enable_cgroup_v2: true) — otherwise it's
// a no-op with a clear log message.
func cmdResGroup() *cobra.Command {
	return &cobra.Command{
		Use:   "resgroup",
		Short: "Configure gp_resource_manager = group-v2 (cgroup v2 resource manager) and reload via gpstop -u",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := resgroup.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("resgroup OK — gp_resource_manager set to group-v2")
			return nil
		}),
	}
}

func cmdExtensions() *cobra.Command {
	return &cobra.Command{
		Use:   "extensions",
		Short: "Install extensions on every host (dnf + re-chown) and CREATE EXTENSION in target databases",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := extensions.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("extensions OK")
			return nil
		}),
	}
}

func cmdSmokeTest() *cobra.Command {
	return &cobra.Command{
		Use:   "smoketest",
		Short: "Run psql-based health checks (version, segment count, segment status)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := smoketest.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("smoketest OK")
			return nil
		}),
	}
}

func cmdPerfTest() *cobra.Command {
	return &cobra.Command{
		Use:   "perftest",
		Short: "Run gpcheckperf disk + network performance tests (requires perftest.enabled in YAML)",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := perftest.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("perftest OK")
			return nil
		}),
	}
}

func cmdPrometheus() *cobra.Command {
	return &cobra.Command{
		Use:   "prometheus",
		Short: "Install + run a Prometheus server (before collector/wem) as the metrics backend",
		Long: `Installs and starts a Prometheus server on one cluster host (default: the
coordinator) with the remote-write receiver enabled, so the observability
collector has somewhere to push metrics and WEM has something to query.

Runs before the collector and wem steps. Requires the prometheus block in
cluster.yaml with enabled: true (auto-enabled when wem.enabled is true and
no prometheus block is supplied). Skips silently if disabled.`,
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := prometheus.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("prometheus OK")
			return nil
		}),
	}
}

func cmdLoki() *cobra.Command {
	return &cobra.Command{
		Use:   "loki",
		Short: "Install + run a Grafana Loki server (before collector/wem) as the log backend",
		Long: `Installs and starts a Grafana Loki server (monolithic mode) on one cluster
host (default: the coordinator), so the observability collector has a log
backend to ship to.

Runs before the collector and wem steps. The EDB deploy-observability tool
hard-requires a reachable Loki before it will configure alloy, so this step
prevents the collector from failing with a missing config. Requires the loki
block in cluster.yaml with enabled: true (auto-enabled when wem.enabled is
true and no loki block is supplied). Skips silently if disabled.`,
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := loki.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("loki OK")
			return nil
		}),
	}
}

func cmdCollector() *cobra.Command {
	return &cobra.Command{
		Use:   "collector",
		Short: "Install + configure the WHPG Observability Collector (alloy) on every host",
		Long: `Installs edb-whpg-observability-collector on every cluster host and starts
the alloy systemd service that pushes metrics to Prometheus and logs to Loki.

Requires the wem block in cluster.yaml with prometheus_remote_write_url
and loki_endpoint set. Skips silently if wem.enabled is false.

Run before the wem step.`,
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := collector.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("collector OK")
			return nil
		}),
	}
}

func cmdWEM() *cobra.Command {
	return &cobra.Command{
		Use:   "wem",
		Short: "Install + configure WarehousePG Enterprise Manager on the coordinator",
		Long: `Installs whpg-enterprise-manager, renders /etc/wem/wem.conf from cluster.yaml
and .env, runs wem setup to initialize the WEM database, and starts the wem
systemd service. Verifies with wem doctor at the end.

Requires the wem block in cluster.yaml with prometheus_url and loki_url
set, plus the gpsupp repo configured (the collector step does this).

Skips silently if wem.enabled is false.`,
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()
			if err := wem.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("wem OK")
			return nil
		}),
	}
}

// pipelineStep pairs a step's canonical name with its run function.
type pipelineStep struct {
	name string
	fn   func() error
}

// allSteps returns the full pipeline in execution order, given a config and pool.
// Used by both `all` and `from` so they can't drift apart.
func allSteps(ctx context.Context, c *config.Cluster, pool *ssh.Pool, lg logx.Logger) []pipelineStep {
	dirs := append([]string{c.DataDirs.CoordinatorDir}, c.DataDirs.SegmentDirs...)
	return []pipelineStep{
		{"preflight", func() error { return preflight.Run(ctx, pool, dirs, c.InitDB.AllowRootEBSTest, lg) }},
		{"osprep", func() error { return osprep.Run(ctx, pool, c, lg) }},
		{"install", func() error { return install.Run(ctx, pool, c, lg) }},
		{"ssh-keys", func() error { return sshkeys.Setup(ctx, pool, c, lg) }},
		{"datadirs", func() error { return datadirs.Run(ctx, pool, c, lg) }},
		{"verify", func() error { return verify.Run(ctx, pool, c, lg) }},
		{"initdb", func() error { return initdb.Run(ctx, pool, c, lg) }},
		{"resgroup", func() error { return resgroup.Run(ctx, pool, c, lg) }},
		{"extensions", func() error { return extensions.Run(ctx, pool, c, lg) }},
		{"smoketest", func() error { return smoketest.Run(ctx, pool, c, lg) }},
		{"perftest", func() error { return perftest.Run(ctx, pool, c, lg) }},
		// collector + wem are gated by c.WEM.Enabled inside their Run() —
		// listed here unconditionally so `from collector` works even on
		// configs where wem is initially disabled and gets toggled on later.
		// prometheus + loki install the metrics + log backends BEFORE the
		// collector. The collector's deploy-observability tool requires both
		// to be reachable before it will configure alloy. Gated by
		// c.Prometheus.Enabled / c.Loki.Enabled inside their Run().
		{"prometheus", func() error { return prometheus.Run(ctx, pool, c, lg) }},
		{"loki", func() error { return loki.Run(ctx, pool, c, lg) }},
		{"collector", func() error { return collector.Run(ctx, pool, c, lg) }},
		{"wem", func() error { return wem.Run(ctx, pool, c, lg) }},
	}
}

func cmdAll() *cobra.Command {
	return &cobra.Command{
		Use:   "all",
		Short: "Run the full pipeline: preflight → osprep → install → ssh-keys → datadirs → verify → initdb → smoketest",
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()

			steps := allSteps(ctx, c, pool, stderrLogger{})
			for _, s := range steps {
				log.Printf("==> %s", s.name)
				if err := s.fn(); err != nil {
					return fmt.Errorf("%s: %w", s.name, err)
				}
			}
			log.Println("cluster ready: psql -h " + c.Coordinator.Hostname +
				fmt.Sprintf(" -p %d -d %s", c.InitDB.CoordinatorPort, c.InitDB.DBName))
			return nil
		}),
	}
}

// cmdFrom runs the pipeline starting at a given step. Used to resume after
// a failure: fix the cause of the error, then `whpg-deploy from <step>`.
func cmdFrom() *cobra.Command {
	return &cobra.Command{
		Use:   "from <step>",
		Short: "Resume the pipeline from <step> through the end (preflight|osprep|install|ssh-keys|datadirs|verify|initdb|smoketest)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()

			steps := allSteps(ctx, c, pool, stderrLogger{})
			anchor := args[0]
			startIdx := -1
			for i, s := range steps {
				if s.name == anchor {
					startIdx = i
					break
				}
			}
			if startIdx < 0 {
				names := make([]string, len(steps))
				for i, s := range steps {
					names[i] = s.name
				}
				return fmt.Errorf("unknown step %q (valid: %v)", anchor, names)
			}
			for _, s := range steps[startIdx:] {
				log.Printf("==> %s", s.name)
				if err := s.fn(); err != nil {
					return fmt.Errorf("%s: %w", s.name, err)
				}
			}
			return nil
		},
	}
}

// cmdPsql opens an interactive psql session against the cluster's coordinator.
//
// We don't run psql ourselves — instead we exec an `ssh -t` subprocess that
// (a) connects to the coordinator host using the cluster's SSH config, and
// (b) runs `sudo su - <admin> -c psql -d <db>`. The -t flag forces TTY
// allocation so psql sees a real terminal and gives the operator the prompt
// they expect (with line editing, history, etc.).
//
// Stdin / stdout / stderr are wired straight to the user's terminal — this
// process becomes a passthrough until psql exits.
func cmdPsql() *cobra.Command {
	var dbName string
	cmd := &cobra.Command{
		Use:   "psql",
		Short: "Open an interactive psql session against the cluster coordinator",
		Long: `Spawns 'ssh -t <coord> "sudo su - <admin> -c psql -d <db>"' wired
to the current terminal. Useful for quick interactive checks against a
freshly-deployed cluster without remembering the connection details.

The default database is the one set in initdb.db_name. Override with -d.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := config.Load(configPath)
			if err != nil {
				return err
			}
			if dbName == "" {
				dbName = c.InitDB.DBName
			}
			coordHost := c.Coordinator.Address
			// We do NOT shell out via the deployer's SSH library — that's for
			// non-interactive automation. For an interactive psql we want the
			// real `ssh` binary so the user's local SSH agent, ~/.ssh/config,
			// known_hosts, etc., behave as expected.
			sshArgs := []string{
				"-t", // TTY allocation — required so psql sees a terminal
				"-i", c.SSH.PrivateKeyPath,
				"-p", fmt.Sprintf("%d", c.SSH.Port),
				fmt.Sprintf("%s@%s", c.SSH.User, coordHost),
				fmt.Sprintf(
					`sudo su - %s -c 'source /usr/edb/whpg7/greenplum_path.sh && psql -p %d -d %s'`,
					c.AdminUser, c.InitDB.CoordinatorPort, dbName),
			}
			fmt.Fprintf(os.Stderr, "Connecting to %s as %s, then su - %s, then psql -d %s ...\n",
				coordHost, c.SSH.User, c.AdminUser, dbName)
			child := exec.Command("ssh", sshArgs...)
			child.Stdin = os.Stdin
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
			return child.Run()
		},
	}
	cmd.Flags().StringVarP(&dbName, "database", "d", "",
		"database to connect to (default: initdb.db_name from cluster YAML)")
	return cmd
}

func cmdInit() *cobra.Command {
	var output string
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Generate a cluster.yaml interactively (asks for hosts, extensions, etc.)",
		Long: `Generates a cluster.yaml from interactive prompts.

The wizard asks for hostnames, coordinator/standby roles, primaries per host,
and which optional extensions to include (pgvector + vchord, pgaa + Seafowl,
PXF + S3). Defaults are picked to match a sensible 3-node test layout, so
pressing Enter through the prompts gets you a working file fast.

The generated file uses the same schema as the hand-written examples in
configs/. You can edit it after generation — the wizard does not enforce
ownership of the file.`,
		RunE: func(*cobra.Command, []string) error {
			return wizard.Run(os.Stdin, os.Stdout, wizard.Options{
				OutputPath: output,
				Force:      force,
			})
		},
	}
	cmd.Flags().StringVarP(&output, "output", "o", "cluster.yaml", "path to write the generated YAML")
	cmd.Flags().BoolVarP(&force, "force", "f", false, "overwrite the output path if it exists")
	return cmd
}

func cmdValidate() *cobra.Command {
	return &cobra.Command{
		Use:   "validate",
		Short: "Parse and validate cluster.yaml without contacting any host",
		Long: `Parse the YAML configuration and report any structural problems —
missing required fields, mismatched primaries_per_host vs segment_dirs,
malformed PXF servers, etc. Doesn't contact hosts (use ` + "`preflight`" + ` for that).

Useful in CI to catch config errors before a deploy.`,
		RunE: func(*cobra.Command, []string) error {
			c, err := config.Load(configPath)
			if err != nil {
				fmt.Fprintf(os.Stderr, "✗ failed to parse %s: %v\n", configPath, err)
				return err
			}
			fmt.Fprintf(os.Stdout, "✓ Schema OK (whpg-deploy validate)\n")
			fmt.Fprintf(os.Stdout, "✓ Coordinator host  : %s\n", c.Coordinator.Address)
			if c.Standby != nil {
				fmt.Fprintf(os.Stdout, "✓ Standby host      : %s\n", c.Standby.Address)
			} else {
				fmt.Fprintf(os.Stdout, "ℹ No standby coordinator (single point of failure)\n")
			}
			fmt.Fprintf(os.Stdout, "✓ Segments          : %d host(s)\n", len(c.Segments))
			nPrim := len(c.DataDirs.SegmentDirs)
			total := nPrim * len(c.Segments)
			if c.InitDB.EnableMirroring {
				fmt.Fprintf(os.Stdout, "✓ Mirroring enabled : %d primaries, %d mirrors\n", total, total)
			} else {
				fmt.Fprintf(os.Stdout, "ℹ Mirroring disabled: %d primaries, no mirrors (data loss risk)\n", total)
			}
			if c.InitDB.AllowRootEBSTest {
				fmt.Fprintf(os.Stdout, "⚠ data_dirs on /    : test/dev only — NOT for production\n")
			}
			fmt.Fprintf(os.Stdout, "✓ Extensions        : %d defined", len(c.Extensions))
			if len(c.Extensions) > 0 {
				names := make([]string, 0, len(c.Extensions))
				for _, e := range c.Extensions {
					names = append(names, e.Name)
				}
				fmt.Fprintf(os.Stdout, " (%s)", strings.Join(names, ", "))
			}
			fmt.Fprintln(os.Stdout)
			// PXF detail
			for _, e := range c.Extensions {
				if e.Name == "pxf" && len(e.PXFServers) > 0 {
					for _, srv := range e.PXFServers {
						fmt.Fprintf(os.Stdout, "✓ PXF server %q   : endpoint=%s · secret from $%s\n",
							srv.Name, srv.Endpoint, srv.SecretKeyEnv)
					}
				}
			}
			if c.PerfTest != nil && c.PerfTest.Enabled {
				fmt.Fprintf(os.Stdout, "✓ perftest enabled  : disk=%v · network=%v\n",
					c.PerfTest.DiskTest, c.PerfTest.NetworkTest)
			}
			if c.WEM != nil && c.WEM.Enabled {
				port := c.WEM.Port
				if port == 0 {
					port = 8080
				}
				fmt.Fprintf(os.Stdout, "✓ WEM enabled       : portal http://%s:%d\n",
					c.Coordinator.Address, port)
				if c.WEM.PrometheusURL == "" || c.WEM.LokiURL == "" {
					fmt.Fprintf(os.Stdout, "⚠ WEM warning      : prometheus_url and loki_url are required\n")
				} else {
					fmt.Fprintf(os.Stdout, "  Prometheus       : %s\n", c.WEM.PrometheusURL)
					fmt.Fprintf(os.Stdout, "  Loki             : %s\n", c.WEM.LokiURL)
				}
				if c.WEM.AlertmanagerURL != "" {
					fmt.Fprintf(os.Stdout, "  Alertmanager     : %s\n", c.WEM.AlertmanagerURL)
				}
			}
			fmt.Fprintln(os.Stdout, "")
			fmt.Fprintln(os.Stdout, "Next: ./whpg-deploy --config "+configPath+" preflight")
			return nil
		},
	}
}

func cmdReset() *cobra.Command {
	var assumeYes bool
	cmd := &cobra.Command{
		Use:   "reset",
		Short: "DESTRUCTIVE — tear the cluster down (gpdeletesystem + wipe PXF_BASE + clean rc files)",
		Long: `Reset is the inverse of ` + "`all`" + `. It runs gpdeletesystem -df,
wipes $PXF_BASE/* on every host, wipes data dir contents, and removes the
whpg-deploy bashrc/profile blocks. Useful for re-deploying from a clean
slate during dev/test without re-bootstrapping SSH, OS prep, or packages.

Reset is idempotent — running it twice is a no-op.

After reset, run:
  ./whpg-deploy from initdb           # re-init from a clean slate

To start completely from scratch (re-running OS prep, package install, etc.):
  ./whpg-deploy all`,
		RunE: withCtx(func(ctx context.Context) error {
			c, pool, err := loadAndConnect(ctx)
			if err != nil {
				return err
			}
			defer pool.Close()

			if !assumeYes {
				fmt.Fprintf(os.Stderr, "⚠  This will:\n")
				fmt.Fprintf(os.Stderr, "    - Stop PXF and Seafowl\n")
				fmt.Fprintf(os.Stderr, "    - Run gpdeletesystem on coordinator (deletes ALL postgres data)\n")
				fmt.Fprintf(os.Stderr, "    - Wipe $PXF_BASE/* on every host\n")
				fmt.Fprintf(os.Stderr, "    - Wipe data dir contents on every host\n")
				fmt.Fprintf(os.Stderr, "    - Clean gpadmin's bashrc/profile\n")
				fmt.Fprintf(os.Stderr, "Type \"yes\" to proceed: ")
				var resp string
				fmt.Fscanln(os.Stdin, &resp)
				if strings.ToLower(strings.TrimSpace(resp)) != "yes" {
					fmt.Fprintln(os.Stderr, "aborted")
					return nil
				}
			}

			if err := reset.Run(ctx, pool, c, stderrLogger{}); err != nil {
				return err
			}
			log.Println("reset OK")
			return nil
		}),
	}
	cmd.Flags().BoolVarP(&assumeYes, "yes", "y", false, "skip the confirmation prompt (for scripts/CI)")
	return cmd
}
