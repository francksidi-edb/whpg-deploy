// /etc/hosts management — fan out a deployer-managed block to every host.
//
// The whpg install guide recommends every node be able to resolve every
// other node by hostname (gpinitsystem and gpssh-exkeys both rely on it),
// and the most reliable way without a managed DNS is `/etc/hosts`.
//
// We write the entries inside a marker block:
//
//	# BEGIN whpg-deploy managed block — do not edit between markers
//	<address>  <hostname>
//	...
//	# END whpg-deploy managed block
//
// On re-run we ONLY replace what's between the markers; everything else
// in /etc/hosts is preserved (including manual entries the operator added
// outside the block, and the standard 127.0.0.1 / ::1 boilerplate).

package osprep

import (
	"context"
	"fmt"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
	"github.com/EnterpriseDB/whpg-deploy/internal/logx"
	"github.com/EnterpriseDB/whpg-deploy/internal/ssh"
)

const (
	hostsBlockBegin = "# BEGIN whpg-deploy managed block — do not edit between markers"
	hostsBlockEnd   = "# END whpg-deploy managed block"
)

// applyEtcHosts pushes a /etc/hosts block listing every cluster member.
// One identical block per host (so any node can resolve any other).
//
// Idempotent: re-running replaces only the marker block, leaving any
// manual entries the operator may have added outside it (e.g. for
// non-cluster machines on the same network).
func applyEtcHosts(ctx context.Context, pool *ssh.Pool, c *config.Cluster, log logx.Logger) error {
	if !c.OS.ConfigureEtcHosts {
		return nil
	}

	block := buildHostsBlock(c)
	log.Info(fmt.Sprintf("[/etc/hosts] managed block (%d entries) will be applied to all hosts:",
		strings.Count(block, "\n")-2)) // -2 for the marker lines themselves

	for _, line := range strings.Split(block, "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			log.Info("    " + line)
		}
	}

	// Fan out: each host writes its own /etc/hosts. We don't try to be
	// clever (e.g. one host writes and rsync to others) because every
	// node already has SSH access and the file is tiny.
	return pool.FanOut(ctx, 16, func(ctx context.Context, host string, cli *ssh.Client) error {
		// Use awk to find + replace the block atomically. Falls back to
		// appending if no block exists yet. The script is small + fits
		// in a heredoc.
		//
		// Why not Put() the whole file? Because we want to preserve any
		// existing entries (like 127.0.0.1 + ::1, plus manual additions
		// outside the block).
		script := buildHostsScript(block)
		if _, err := cli.MustRun(ctx, script); err != nil {
			return fmt.Errorf("[%s] update /etc/hosts: %w", host, err)
		}
		return nil
	})
}

// buildHostsBlock renders the marker-delimited entries that go into
// /etc/hosts. Address comes first (matches /etc/hosts format), then
// hostname, then any extra interface aliases declared in the YAML.
func buildHostsBlock(c *config.Cluster) string {
	var b strings.Builder
	b.WriteString(hostsBlockBegin + "\n")
	for _, h := range c.AllHosts() {
		// Standard format: <ip>  <hostname>  [<aliases>...]
		fmt.Fprintf(&b, "%s  %s", h.Address, h.Hostname)
		for _, iface := range h.Interfaces {
			b.WriteString("  " + iface)
		}
		b.WriteString("\n")
	}
	b.WriteString(hostsBlockEnd + "\n")
	return b.String()
}

// buildHostsScript emits a bash one-liner that replaces (or appends)
// the marker block in /etc/hosts. Implementation notes:
//
//   - We write the new block to a temp file, then use sed to delete the
//     old block (between markers, inclusive) and append the new one.
//   - Atomic-ish: write tmp file, mv into place. If the script is killed
//     mid-write, /etc/hosts isn't truncated.
//   - The heredoc ('EOH' single-quoted) prevents shell expansion of any
//     '$' that might appear in hostnames (rare, but safer).
func buildHostsScript(block string) string {
	return fmt.Sprintf(`set -e
# Write the new block to a temp file
NEW_BLOCK=$(mktemp)
cat > "$NEW_BLOCK" <<'EOH'
%sEOH

# Make a working copy of /etc/hosts without our managed block
WORK=$(mktemp)
awk -v B='%s' -v E='%s' '
  $0 == B { skip = 1; next }
  $0 == E { skip = 0; next }
  !skip   { print }
' /etc/hosts > "$WORK"

# Append the new block
cat "$NEW_BLOCK" >> "$WORK"

# Move into place atomically
chmod 0644 "$WORK"
mv -f "$WORK" /etc/hosts
rm -f "$NEW_BLOCK"

echo "[$(hostname)] /etc/hosts updated"
`, block, hostsBlockBegin, hostsBlockEnd)
}
