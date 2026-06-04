// Package product centralizes everything that varies between WarehousePG
// major versions (6 vs 7) and between target OS majors (EL7 vs EL8/EL9).
//
// Before this package existed, the WHPG 7 install prefix (/usr/edb/whpg7),
// the package names (warehouse-pg-7, edb-whpg7-*), and the package manager
// (dnf) were hardcoded in ~70 places across 13 packages. Supporting WHPG 6
// on RHEL/Oracle Linux 7.9 — where the prefix is /usr/edb/whpg6, the addon
// RPMs are edb-whpg6-*, and the package manager is yum, not dnf — would have
// meant editing every one of those call sites by hand and keeping them in
// sync forever.
//
// Instead, every version- or OS-specific value is derived here from the
// cluster config, so the rest of the codebase asks `product.Home(c)` /
// `product.PkgMgr(c)` and never embeds a literal "7" or "dnf" again.
//
// Sources for the values below (EDB "Installing EDB Postgres AI support for
// Greenplum workloads", warehouse-pg.io install guide):
//
//   - WHPG 7: RHEL/CentOS 8 or 9, `dnf install warehouse-pg-7 warehouse-pg-clients whpg-backup`
//   - WHPG 6: RHEL/CentOS 7 (yum) or 8 (dnf), `... warehouse-pg-6 warehouse-pg-clients whpg-backup`
//   - The EDB RPM installs to /usr/edb/whpg<major> and also creates the
//     backward-compat symlink /usr/local/greenplum-db -> that directory.
package product

import (
	"strconv"
	"strings"

	"github.com/EnterpriseDB/whpg-deploy/internal/config"
)

// Major returns the WarehousePG major version (6 or 7) for this cluster.
//
// Precedence:
//  1. edb.whpg_major in the YAML, if set (explicit wins).
//  2. otherwise, the leading integer of cluster.version ("7.4.0" -> 7,
//     "6.27.0" -> 6).
//  3. otherwise 7, to preserve the original tool's behavior for any
//     config that predates this field.
func Major(c *config.Cluster) int {
	if c.EDB.WHPGMajor != 0 {
		return c.EDB.WHPGMajor
	}
	if m := leadingInt(c.Version); m != 0 {
		return m
	}
	return 7
}

// leadingInt parses the integer prefix of a dotted version string.
// "6.27.0" -> 6, "7" -> 7, "" -> 0, "x.y" -> 0.
func leadingInt(v string) int {
	v = strings.TrimSpace(v)
	dot := strings.IndexByte(v, '.')
	if dot >= 0 {
		v = v[:dot]
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

// Home is the WHPG install prefix, e.g. /usr/edb/whpg6 or /usr/edb/whpg7.
//
// Overridable via edb.install_home for non-default RPM --prefix installs.
func Home(c *config.Cluster) string {
	if h := strings.TrimRight(strings.TrimSpace(c.EDB.InstallHome), "/"); h != "" {
		return h
	}
	return "/usr/edb/whpg" + strconv.Itoa(Major(c))
}

// PathSh is the greenplum_path.sh to source for the server environment.
func PathSh(c *config.Cluster) string { return Home(c) + "/greenplum_path.sh" }

// ClientsPathSh is the greenplum_clients_path.sh for the clients package.
func ClientsPathSh(c *config.Cluster) string { return Home(c) + "/greenplum_clients_path.sh" }

// Bin is the WHPG bin directory.
func Bin(c *config.Cluster) string { return Home(c) + "/bin" }

// ServerPackage is the main server RPM, e.g. warehouse-pg-6 / warehouse-pg-7.
// Overridable via edb.server_package.
func ServerPackage(c *config.Cluster) string {
	if p := strings.TrimSpace(c.EDB.ServerPackage); p != "" {
		return p
	}
	return "warehouse-pg-" + strconv.Itoa(Major(c))
}

// ClientsPackage is the clients RPM. EDB documents this as the unversioned
// `warehouse-pg-clients` for BOTH WHPG 6 and 7. Overridable via
// edb.clients_package for sites whose repo ships a versioned name
// (e.g. warehouse-pg-7-clients).
func ClientsPackage(c *config.Cluster) string {
	if p := strings.TrimSpace(c.EDB.ClientsPackage); p != "" {
		return p
	}
	return "warehouse-pg-clients"
}

// PkgPrefix is the addon/extension RPM prefix, e.g. edb-whpg6 / edb-whpg7.
// Used to build names like edb-whpg6-pgvector, edb-whpg6-pxf.
func PkgPrefix(c *config.Cluster) string {
	return "edb-whpg" + strconv.Itoa(Major(c))
}

// FlowServerPackage is the FlowServer addon RPM: whpg6-flow-server /
// whpg7-flow-server (EDB doc: "whpg<major>-flow-server").
func FlowServerPackage(c *config.Cluster) string {
	return "whpg" + strconv.Itoa(Major(c)) + "-flow-server"
}

// PXFDirs returns the candidate PXF install directories to probe in the
// gpadmin shell rc files. The RPM name (and therefore the dir) differs by
// major: edb-whpg<major>-pxf -> /usr/local/edb-whpg<major>-pxf, and the
// open-source-style warehouse-pg-<major>-pxf -> /usr/local/warehouse-pg-<major>-pxf.
func PXFDirs(c *config.Cluster) []string {
	m := strconv.Itoa(Major(c))
	return []string{
		"/usr/local/edb-whpg" + m + "-pxf",
		"/usr/local/warehouse-pg-" + m + "-pxf",
	}
}

// PkgMgr returns the package-manager binary for the target OS major:
// "yum" on RHEL/Oracle Linux 7, "dnf" on 8 and 9.
func PkgMgr(c *config.Cluster) string {
	if c.EDB.OSMajor <= 7 {
		return "yum"
	}
	return "dnf"
}

// PkgDownloader returns the command that downloads (without installing) an
// RPM plus its filename, for the staging-then-fan-out pattern the collector
// uses. dnf has a built-in `dnf download`; el7's yum needs `yumdownloader`
// from yum-utils.
func PkgDownloader(c *config.Cluster) string {
	if c.EDB.OSMajor <= 7 {
		return "yumdownloader"
	}
	return "dnf download"
}

// SupportsCgroupV2 reports whether the target OS major can run the WHPG
// cgroup-v2 resource manager (gp_resource_manager = group-v2). RHEL 7's
// 3.10 kernel has no usable cgroup v2 hierarchy, so WHPG 6 on EL7 uses the
// legacy cgroup-v1 resource group model ("group") instead.
func SupportsCgroupV2(c *config.Cluster) bool {
	return c.EDB.OSMajor >= 8
}

// ResourceManager is the value for gp_resource_manager appropriate to the
// target OS: "group-v2" (cgroup v2) on EL8/EL9, "group" (cgroup v1) on EL7.
func ResourceManager(c *config.Cluster) string {
	if SupportsCgroupV2(c) {
		return "group-v2"
	}
	return "group"
}

// NodeKeyword is the term WarehousePG uses for the primary coordinating
// node, which changed between major versions:
//
//   - WHPG 6 (Greenplum 6): "MASTER"  -> MASTER_HOSTNAME / MASTER_DIRECTORY /
//     MASTER_PORT in gpinitsystem_config, and the MASTER_DATA_DIRECTORY
//     runtime environment variable read by gpstop/gpconfig/etc.
//   - WHPG 7 (Greenplum 7): "COORDINATOR" -> COORDINATOR_HOSTNAME / … and
//     COORDINATOR_DATA_DIRECTORY.
//
// GP6 predates the rename and does NOT accept the COORDINATOR_* spellings,
// so every gpinitsystem keyword and every `export <…>_DATA_DIRECTORY` must
// use the value returned here.
func NodeKeyword(c *config.Cluster) string {
	if Major(c) == 6 {
		return "MASTER"
	}
	return "COORDINATOR"
}

// DataDirEnv is the runtime environment variable name for the coordinator/
// master data directory: MASTER_DATA_DIRECTORY on WHPG 6,
// COORDINATOR_DATA_DIRECTORY on WHPG 7.
func DataDirEnv(c *config.Cluster) string {
	return NodeKeyword(c) + "_DATA_DIRECTORY"
}
