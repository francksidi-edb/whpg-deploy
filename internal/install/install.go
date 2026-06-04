package install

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

// Run installs WHPG 7.4 on every host. Three package sources are supported,
// selected by edb.source in cluster.yaml:
//
//   - "online" (default): pulls from downloads.enterprisedb.com via the
//     gpsupp setup.rpm.sh helper. Requires EDB_SUBSCRIPTION_TOKEN.
//
//   - "airgapped_http": renders /etc/yum.repos.d/whpg-airgapped.repo on
//     every host pointing at an internal HTTP/HTTPS mirror, then dnf
//     installs from there. No outbound traffic to the public internet.
//
//   - "airgapped_local": renders a file:///<rpm_dir> repo on every host
//     pointing at a pre-staged directory of RPMs + repodata. Useful for
//     truly air-gapped sites where the RPMs are deployed by a separate
//     tool (Ansible, USB stick, etc).
//
// All three modes converge on the same dnf install command and the same
// post-install chown + verifyVersion. The only branch is in addRepo().
func Run(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	log.Info(fmt.Sprintf("install: package source = %s", c.EDB.Source))
	return pool.FanOut(ctx, 8, func(ctx context.Context, host string, cli *ssh.Client) error {
		log.Info(fmt.Sprintf("[%s] configuring package repository", host))
		if err := addRepo(ctx, cli, c, log); err != nil {
			return fmt.Errorf("[%s] add repo: %w", host, err)
		}
		log.Info(fmt.Sprintf("[%s] %s install %s + %s", host, product.PkgMgr(c), product.ServerPackage(c), product.ClientsPackage(c)))
		if err := installPackages(ctx, cli, c); err != nil {
			return fmt.Errorf("[%s] install packages: %w", host, err)
		}
		if err := chownInstall(ctx, cli, c.AdminUser); err != nil {
			return fmt.Errorf("[%s] chown: %w", host, err)
		}
		log.Info(fmt.Sprintf("[%s] verifying postgres --gp-version contains %s", host, c.Version))
		if err := verifyVersion(ctx, cli, c, c.Version); err != nil {
			return fmt.Errorf("[%s] version mismatch: %w", host, err)
		}
		log.Info(fmt.Sprintf("[%s] install OK", host))
		return nil
	})
}

// addRepo dispatches to the right repo configuration backend based on
// edb.source. The result is always: dnf can find warehouse-pg-7 and
// epel-release packages on this host.
func addRepo(ctx context.Context, cli *ssh.Client, c *config.Cluster, log logx.Logger) error {
	// Source-aware idempotency: each mode has a distinct repo file name,
	// so we check ONLY for the file that matches the current source. If
	// the user just switched modes (e.g. online → airgapped_local), the
	// previous mode's .repo files are stale and must be removed before
	// we render the new one — otherwise dnf will keep using the old
	// (online) repo and silently bypass the airgapped config.
	expectedRepoFile := ""
	switch c.EDB.Source {
	case "online":
		// Online mode uses gpsupp setup.rpm.sh which writes a file
		// like enterprisedb-gpsupp-rhel-9.repo. We check for any
		// enterprisedb*.repo or edb-*.repo (and explicitly NOT our
		// airgapped files).
		out, _ := cli.MustRun(ctx,
			"ls /etc/yum.repos.d/*enterprisedb*.repo /etc/yum.repos.d/edb-*.repo 2>/dev/null | grep -v whpg-airgapped || true")
		if strings.TrimSpace(out) != "" {
			// Online repo present, but maybe an airgapped file is ALSO
			// present from a previous run — clean those up so dnf
			// doesn't get confused with two repos providing the same
			// packages.
			_, _ = cli.MustRun(ctx,
				"rm -f /etc/yum.repos.d/whpg-airgapped.repo /etc/yum.repos.d/whpg-airgapped-local.repo")
			log.Info(fmt.Sprintf("[%s] online repo already configured (skipping addRepo)", hostnameOrEmpty(cli)))
			return nil
		}
	case "airgapped_http":
		expectedRepoFile = "/etc/yum.repos.d/whpg-airgapped.repo"
	case "airgapped_local":
		expectedRepoFile = "/etc/yum.repos.d/whpg-airgapped-local.repo"
	default:
		return fmt.Errorf("unsupported edb.source %q", c.EDB.Source)
	}

	// For airgapped modes, check if THE specific file exists. If so,
	// nothing to do. If not, clean up any stale repos from other modes
	// before we render.
	if expectedRepoFile != "" {
		out, _ := cli.MustRun(ctx,
			fmt.Sprintf("test -f %s && echo present || true", expectedRepoFile))
		if strings.TrimSpace(out) == "present" {
			log.Info(fmt.Sprintf("[%s] %s already present (skipping addRepo)",
				hostnameOrEmpty(cli), expectedRepoFile))
			return nil
		}
		// Clean up any stale repos: previous online repo, previous
		// airgapped repo of the OTHER kind.
		log.Info(fmt.Sprintf("[%s] removing stale .repo files (previous mode or no prior install)",
			hostnameOrEmpty(cli)))
		_, _ = cli.MustRun(ctx,
			"rm -f /etc/yum.repos.d/*enterprisedb*.repo /etc/yum.repos.d/edb-*.repo "+
				"/etc/yum.repos.d/whpg-airgapped.repo /etc/yum.repos.d/whpg-airgapped-local.repo")
	}

	pm := product.PkgMgr(c)
	switch c.EDB.Source {
	case "online":
		return addRepoOnline(ctx, cli, c.EDB.SubscriptionToken)
	case "airgapped_http":
		return addRepoAirgappedHTTP(ctx, cli, c.EDB.AirgappedHTTP, pm)
	case "airgapped_local":
		return addRepoAirgappedLocal(ctx, cli, c.EDB.AirgappedLocal, pm)
	default:
		// Validate() already guards against this, but defense in depth.
		return fmt.Errorf("unsupported edb.source %q", c.EDB.Source)
	}
}

// hostnameOrEmpty returns the SSH client's host name for logging, or
// empty if it can't be determined. We don't error out — this is just
// for log readability.
func hostnameOrEmpty(cli *ssh.Client) string {
	out, err := cli.MustRun(context.Background(), "hostname -s 2>/dev/null || echo ?")
	if err != nil {
		return "?"
	}
	return strings.TrimSpace(out)
}

// addRepoOnline: original behavior. Curls EDB's gpsupp setup.rpm.sh.
// The token is exported only for the duration of this command and never
// lands on disk.
func addRepoOnline(ctx context.Context, cli *ssh.Client, token string) error {
	cmd := fmt.Sprintf(
		`EDB_SUBSCRIPTION_TOKEN=%q bash -c 'curl -1sSLf "https://downloads.enterprisedb.com/$EDB_SUBSCRIPTION_TOKEN/gpsupp/setup.rpm.sh" | bash'`,
		token,
	)
	_, err := cli.MustRun(ctx, cmd)
	return err
}

// addRepoAirgappedHTTP renders /etc/yum.repos.d/whpg-airgapped.repo
// pointing at the operator's internal HTTP/HTTPS mirror. No outbound
// internet traffic from the cluster hosts.
//
// The repo file body is constructed in Go and written via a heredoc. We
// avoid the gpsupp setup script entirely — that script is what tries to
// reach downloads.enterprisedb.com.
//
// If GPGCheck is true, we rpm --import the GPG key (downloaded from the
// internal mirror) before any dnf operation. EPEL is configured the same
// way.
//
// Basic auth (if configured) is encoded into the baseurl: dnf supports
// `https://user:pass@host/path` form natively.
func addRepoAirgappedHTTP(ctx context.Context, cli *ssh.Client, cfg *config.AirgappedHTTPCfg, pm string) error {
	// Resolve basic-auth password from env if configured. We do this
	// here on the deployer side rather than passing the env name and
	// letting the remote shell expand it — keeps the secret out of any
	// remote process listing.
	password := ""
	if cfg.PasswordEnv != "" {
		password = os.Getenv(cfg.PasswordEnv)
	}
	whpgURL := injectBasicAuth(cfg.BaseURL, cfg.Username, password)
	epelURL := injectBasicAuth(cfg.EpelBaseURL, cfg.Username, password)

	sslVerify := "1"
	if cfg.SSLVerify != nil && !*cfg.SSLVerify {
		sslVerify = "0"
	}

	// Build the .repo body.
	var b strings.Builder
	fmt.Fprintln(&b, "# Rendered by whpg-deploy — air-gapped HTTP mirror")
	fmt.Fprintln(&b, "[whpg-airgapped]")
	fmt.Fprintln(&b, "name=WarehousePG (air-gapped mirror)")
	fmt.Fprintf(&b, "baseurl=%s\n", whpgURL)
	fmt.Fprintln(&b, "enabled=1")
	if cfg.GPGCheck {
		fmt.Fprintln(&b, "gpgcheck=1")
		fmt.Fprintf(&b, "gpgkey=%s\n", cfg.GPGKeyURL)
	} else {
		fmt.Fprintln(&b, "gpgcheck=0")
	}
	fmt.Fprintf(&b, "sslverify=%s\n", sslVerify)
	fmt.Fprintln(&b, "")

	if cfg.EpelBaseURL != "" {
		fmt.Fprintln(&b, "[whpg-airgapped-epel]")
		fmt.Fprintln(&b, "name=EPEL (air-gapped mirror)")
		fmt.Fprintf(&b, "baseurl=%s\n", epelURL)
		fmt.Fprintln(&b, "enabled=1")
		if cfg.GPGCheck && cfg.EpelGPGKeyURL != "" {
			fmt.Fprintln(&b, "gpgcheck=1")
			fmt.Fprintf(&b, "gpgkey=%s\n", cfg.EpelGPGKeyURL)
		} else {
			fmt.Fprintln(&b, "gpgcheck=0")
		}
		fmt.Fprintf(&b, "sslverify=%s\n", sslVerify)
	}

	// Write atomically via temp file + mv, so a failed run never leaves
	// a half-written .repo that confuses dnf.
	cmd := fmt.Sprintf(
		`set -e; tmp=$(mktemp /etc/yum.repos.d/.whpg-airgapped.XXXX.repo); `+
			`cat > "$tmp" <<'WHPGREPOEOF'
%sWHPGREPOEOF
chmod 0644 "$tmp"; mv -f "$tmp" /etc/yum.repos.d/whpg-airgapped.repo`,
		b.String())
	if _, err := cli.MustRun(ctx, cmd); err != nil {
		return fmt.Errorf("write whpg-airgapped.repo: %w", err)
	}

	// Import GPG keys ahead of dnf, so the very first install doesn't
	// prompt or fail with "key not imported". `rpm --import` is idempotent.
	if cfg.GPGCheck && cfg.GPGKeyURL != "" {
		if _, err := cli.MustRun(ctx, fmt.Sprintf(`rpm --import %q`, cfg.GPGKeyURL)); err != nil {
			return fmt.Errorf("rpm --import %s: %w", cfg.GPGKeyURL, err)
		}
	}
	if cfg.GPGCheck && cfg.EpelGPGKeyURL != "" {
		if _, err := cli.MustRun(ctx, fmt.Sprintf(`rpm --import %q`, cfg.EpelGPGKeyURL)); err != nil {
			return fmt.Errorf("rpm --import %s: %w", cfg.EpelGPGKeyURL, err)
		}
	}

	// Refresh metadata explicitly so the next install step doesn't have
	// to think about it. dnf clean all + makecache catches stale repodata
	// from a previous failed run.
	if _, err := cli.MustRun(ctx, fmt.Sprintf(`%[1]s -y clean all && %[1]s -y makecache --disablerepo='*' --enablerepo='whpg-airgapped*'`, pm)); err != nil {
		return fmt.Errorf("dnf makecache: %w", err)
	}
	return nil
}

// addRepoAirgappedLocal renders a file:///<rpm_dir> repo on the host.
// The directory must already contain repodata/ (i.e. the operator ran
// createrepo_c on the RPM tree). We verify that explicitly with a clear
// error message — without repodata, dnf would fail with a confusing
// "Cannot find a valid baseurl for repo".
func addRepoAirgappedLocal(ctx context.Context, cli *ssh.Client, cfg *config.AirgappedLocalCfg, pm string) error {
	// Verify the directory + repodata exist before we render anything.
	check := fmt.Sprintf(`test -d %[1]q && test -d %[1]q/repodata && test -f %[1]q/repodata/repomd.xml`,
		cfg.RPMDir)
	if _, err := cli.MustRun(ctx, check); err != nil {
		return fmt.Errorf("airgapped local repo not ready at %s — expected %s/repodata/repomd.xml. "+
			"Did you run `createrepo_c %s` after copying the RPMs? Original error: %w",
			cfg.RPMDir, cfg.RPMDir, cfg.RPMDir, err)
	}

	var b strings.Builder
	fmt.Fprintln(&b, "# Rendered by whpg-deploy — air-gapped local mirror")
	fmt.Fprintln(&b, "[whpg-airgapped-local]")
	fmt.Fprintln(&b, "name=WarehousePG (local file mirror)")
	fmt.Fprintf(&b, "baseurl=file://%s\n", cfg.RPMDir)
	fmt.Fprintln(&b, "enabled=1")
	if cfg.GPGCheck {
		fmt.Fprintln(&b, "gpgcheck=1")
		fmt.Fprintf(&b, "gpgkey=file://%s\n", cfg.GPGKeyPath)
	} else {
		fmt.Fprintln(&b, "gpgcheck=0")
	}

	cmd := fmt.Sprintf(
		`set -e; tmp=$(mktemp /etc/yum.repos.d/.whpg-airgapped-local.XXXX.repo); `+
			`cat > "$tmp" <<'WHPGREPOEOF'
%sWHPGREPOEOF
chmod 0644 "$tmp"; mv -f "$tmp" /etc/yum.repos.d/whpg-airgapped-local.repo`,
		b.String())
	if _, err := cli.MustRun(ctx, cmd); err != nil {
		return fmt.Errorf("write whpg-airgapped-local.repo: %w", err)
	}

	if cfg.GPGCheck && cfg.GPGKeyPath != "" {
		// Import key from local file.
		if _, err := cli.MustRun(ctx, fmt.Sprintf(`rpm --import %q`, cfg.GPGKeyPath)); err != nil {
			return fmt.Errorf("rpm --import %s: %w", cfg.GPGKeyPath, err)
		}
	}

	// makecache against the local repo specifically. Fast — it's just
	// reading repomd.xml off disk.
	if _, err := cli.MustRun(ctx, fmt.Sprintf(`%[1]s -y clean all && %[1]s -y makecache --disablerepo='*' --enablerepo='whpg-airgapped-local'`, pm)); err != nil {
		return fmt.Errorf("dnf makecache: %w", err)
	}
	return nil
}

// injectBasicAuth folds basic auth into a URL. Returns the URL unchanged
// if username is empty. We do this rather than using dnf's `username=` /
// `password=` repo fields because not every dnf version on RHEL 8/9
// honors them consistently — the URL form is universal.
//
// We URL-encode neither the user nor the password — neither field
// supports the kinds of characters that need encoding for a corp-deployed
// repo, and decoding ambiguity bites worse than an explicit bail-out
// would. If your password contains '@', ':', or '/', use a token-style
// password instead.
func injectBasicAuth(url, user, pass string) string {
	if url == "" || user == "" {
		return url
	}
	// Find the scheme-delimiter and inject after it.
	idx := strings.Index(url, "://")
	if idx == -1 {
		// Malformed URL; pass through untouched. Validation should
		// have caught this earlier.
		return url
	}
	scheme := url[:idx+3]
	rest := url[idx+3:]
	return fmt.Sprintf("%s%s:%s@%s", scheme, user, pass, rest)
}

func installPackages(ctx context.Context, cli *ssh.Client, c *config.Cluster) error {
	// EPEL handling depends on the source.
	//
	// In online mode we pull epel-release from dl.fedoraproject.org as
	// before — it provides several runtime deps (libuv, ...) that aren't
	// in the EDB repo itself.
	//
	// In airgapped_http mode the operator's mirror is expected to have
	// EPEL configured via AirgappedHTTP.EpelBaseURL — in that case we
	// don't need a separate `dnf install epel-release` step because the
	// EPEL repo is already enabled by our .repo file.
	//
	// In airgapped_local mode the operator is expected to have included
	// the EPEL deps in their RPM bundle — same outcome.
	//
	// Additionally, for both airgapped modes we SCOPE dnf to use ONLY
	// the airgapped repo (--disablerepo=* --enablerepo=whpg-airgapped*).
	// This is defense-in-depth: even if a stale online repo file slipped
	// past addRepo(), dnf won't be able to use it. We get a hard failure
	// at install time instead of a silent fallback to the public internet.
	steps := []string{}
	repoScope := ""
	pm := product.PkgMgr(c) // "yum" on EL7, "dnf" on EL8/EL9

	switch c.EDB.Source {
	case "online":
		// EPEL provides runtime deps WHPG needs (e.g. libuv). How you add
		// it differs by distro, so try the distro-appropriate options in
		// order rather than assuming the Fedora RPM (which is correct on
		// RHEL/Rocky but NOT on Oracle Linux, where it's
		// oracle-epel-release-el<major>). Skip if EPEL is already present.
		epelURL := fmt.Sprintf("https://dl.fedoraproject.org/pub/epel/epel-release-latest-%d.noarch.rpm", c.EDB.OSMajor)
		epelCmd := fmt.Sprintf(
			"rpm -q epel-release >/dev/null 2>&1 || rpm -qa 'oracle-epel-release*' 2>/dev/null | grep -q . || "+
				"%[1]s -y install oracle-epel-release-el%[2]d || %[1]s -y install epel-release || %[1]s -y install %[3]s",
			pm, c.EDB.OSMajor, epelURL)
		steps = append(steps, epelCmd)
		// online: no scope, the package manager can use any enabled repo.
	case "airgapped_http":
		// Scope to our airgapped repos. EPEL is also configured under
		// the same .repo file so it's covered.
		repoScope = `--disablerepo='*' --enablerepo='whpg-airgapped*'`
	case "airgapped_local":
		repoScope = `--disablerepo='*' --enablerepo='whpg-airgapped-local'`
	}

	steps = append(steps,
		fmt.Sprintf("%s -y %s install %s %s", pm, repoScope,
			product.ServerPackage(c), product.ClientsPackage(c)))

	for _, s := range steps {
		if _, err := cli.MustRun(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func chownInstall(ctx context.Context, cli *ssh.Client, user string) error {
	// /usr/edb/whpg* is the new 7.4 layout. The package also creates backward-compat
	// symlinks at /usr/local/greenplum-db and /usr/local/greenplum-db-clients which
	// we chown via chown -h (don't dereference the symlink target — that's already
	// covered by the recursive chown above).
	//
	// We separate the two operations so a missing symlink doesn't mask a real
	// error in the primary chown.
	cmd := fmt.Sprintf(
		`set -e; `+
			`chown -R %[1]s:%[1]s /usr/edb/whpg*; `+
			`for l in /usr/local/greenplum-db /usr/local/greenplum-db-clients; do `+
			`  [ -L "$l" ] && chown -h %[1]s:%[1]s "$l" || true; `+
			`done`,
		user)
	_, err := cli.MustRun(ctx, cmd)
	return err
}

func verifyVersion(ctx context.Context, cli *ssh.Client, c *config.Cluster, want string) error {
	cmd := ". " + product.PathSh(c) + " && " + product.Bin(c) + "/postgres --gp-version"
	out, err := cli.MustRun(ctx, cmd)
	if err != nil {
		return err
	}
	if !strings.Contains(out, want) {
		return fmt.Errorf("expected version containing %q, got %q", want, strings.TrimSpace(out))
	}
	return nil
}
