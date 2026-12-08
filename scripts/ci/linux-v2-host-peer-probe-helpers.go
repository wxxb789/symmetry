//go:build linux

// Embedded Python helpers and root-mediated host preparation for linux-v2-host-peer-probe.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

const namespaceGateScript = `
import os, sys
def fail(stage, error):
    os.write(1, ("namespace-gate-failure=%s detail=%r\n" % (stage, str(error))).encode())
    raise SystemExit(1)
def supplementary_groups():
    with open("/proc/self/status", encoding="ascii") as stream:
        for line in stream:
            if line.startswith("Groups:"):
                return line.partition(":")[2].split()
    raise RuntimeError("Groups missing from process status")
if len(sys.argv) != 4:
    fail("arguments", "expected probe binary, delegated leaf, and A namespace")
groups = supplementary_groups()
if groups:
    fail("supplementary-groups-not-empty", "namespace probe cannot sanitize A groups without the production root launcher; count=%d" % len(groups))
try:
    os.write(3, b"E")
except OSError as error:
    fail("uid-map-ready", error)
if os.read(0, 1) != b"U":
    fail("uid-map-release", "parent did not authorize UID map")
try:
    os.write(3, b"G")
except OSError as error:
    fail("gid-map-ready", error)
if os.read(0, 1) != b"G":
    fail("gid-map-release", "parent did not authorize GID map")
os.close(3)
try:
    os.execv(sys.argv[1], [sys.argv[1], "--namespace-worker", sys.argv[2], sys.argv[3]])
except OSError as error:
    fail("worker-exec", error)
`

// Called through sudo only inside the delegated service; writes fixed B maps to an authenticated direct child.
const rootMapScript = `
import os, sys
BUID = 65534
BGID = 65534
def fail(stage, error):
    os.write(1, ("mapping-failure=%s detail=%r\n" % (stage, str(error))).encode())
    raise SystemExit(1)
def read_at(procfd, name):
    fd = os.open(name, os.O_RDONLY, dir_fd=procfd)
    try:
        return os.read(fd, 65536).decode().strip()
    finally:
        os.close(fd)
def write_at(procfd, name, value):
    fd = os.open(name, os.O_WRONLY, dir_fd=procfd)
    try:
        os.write(fd, value.encode())
    finally:
        os.close(fd)
def status(pid):
    values = {}
    with open("/proc/%d/status" % pid, encoding="ascii") as stream:
        for line in stream:
            key, separator, value = line.partition(":")
            if separator and key in ("Uid", "Gid", "PPid", "Groups"):
                values[key] = [int(item) for item in value.split()]
    if "Uid" not in values or "Gid" not in values or "PPid" not in values or "Groups" not in values:
        raise RuntimeError("incomplete process status")
    return values
def cgroup(pid):
    with open("/proc/%d/cgroup" % pid, encoding="ascii") as stream:
        for line in stream:
            fields = line.rstrip("\n").split(":", 2)
            if len(fields) == 3 and fields[0] == "0" and fields[1] == "":
                return fields[2]
    raise RuntimeError("unified cgroup membership missing")
def starttime(procfd):
    value = read_at(procfd, "stat")
    end = value.rfind(")")
    fields = value[end + 1:].split()
    if end < 0 or len(fields) <= 19:
        raise RuntimeError("invalid process stat")
    return int(fields[19])
def map_ids(fields):
    return fields == ["1", "65534", "1"]
try:
    if os.geteuid() != 0 or len(sys.argv) != 9:
        fail("arguments", "expected root and fixed mapping arguments")
    mode = sys.argv[1]
    a_pid, child_pid, ns_dev, ns_ino, child_start = [int(value) for value in sys.argv[2:7]]
    a_cgroup, leaf_cgroup = sys.argv[7:9]
    owner = int(os.environ["SUDO_UID"])
    if mode not in ("uid", "gid") or a_pid <= 1 or child_pid <= 1 or owner == BUID:
        fail("arguments", "invalid mode, PID, or fixed-B identity")
    sudo_parent_pid = os.getppid()
    if sudo_parent_pid != a_pid and status(sudo_parent_pid)["PPid"] != [a_pid]:
        fail("caller-process", "mapping helper was not invoked by A")
    procfd = os.open("/proc/%d" % child_pid, os.O_RDONLY | os.O_DIRECTORY)
    try:
        a = status(a_pid)
        child = status(child_pid)
        helper_cgroup = cgroup(os.getpid())
        if a["Uid"] != [owner] * 4 or child["Uid"] != [owner] * 4 or child["Gid"] != a["Gid"]:
            fail("caller-identity", "A and its exact child must retain their host credentials")
        if child["Groups"]:
            fail("supplementary-groups", "A must clear supplementary groups before either ID map")
        if child["PPid"] != [a_pid] or cgroup(a_pid) != a_cgroup or helper_cgroup != a_cgroup:
            fail("delegated-service-identity", "mapping helper and A must share the transient service cgroup")
        if not os.path.isabs(a_cgroup) or os.path.normpath(a_cgroup) != a_cgroup or not os.path.isabs(leaf_cgroup) or os.path.normpath(leaf_cgroup) != leaf_cgroup:
            fail("delegated-cgroup-path", "cgroup paths must be normalized absolute paths")
        if cgroup(child_pid) != leaf_cgroup or os.path.dirname(leaf_cgroup) != a_cgroup:
            fail("delegated-leaf-identity", "target must be A's direct cgroup leaf")
        if not os.path.basename(leaf_cgroup).startswith("symmetry-cgroup-probe-"):
            fail("delegated-leaf-name", "unexpected probe leaf")
        owner_namespace = os.stat("/proc/%d/ns/user" % a_pid)
        if owner_namespace.st_dev == ns_dev and owner_namespace.st_ino == ns_ino:
            fail("userns-owner", "target namespace must be a child of A's user namespace")
        namespace = os.stat("/proc/%d/ns/user" % child_pid)
        if namespace.st_dev != ns_dev or namespace.st_ino != ns_ino:
            fail("userns-identity", "target namespace identity changed")
        if starttime(procfd) != child_start:
            fail("pid-identity", "target PID was reused")
        uid_map = read_at(procfd, "uid_map").split()
        gid_map = read_at(procfd, "gid_map").split()
        setgroups = read_at(procfd, "setgroups")
        if mode == "uid":
            if uid_map or gid_map or setgroups != "allow":
                fail("uid-map-precondition", "child maps or setgroups policy changed")
            write_at(procfd, "uid_map", "1 65534 1\n")
            if not map_ids(read_at(procfd, "uid_map").split()) or read_at(procfd, "gid_map").strip():
                fail("uid-map-verification", "only fixed B UID must be mapped")
        else:
            if not map_ids(uid_map) or gid_map or setgroups != "allow":
                fail("gid-map-precondition", "B UID map or setgroups allow state missing")
            write_at(procfd, "setgroups", "deny\n")
            if read_at(procfd, "setgroups") != "deny":
                fail("setgroups-policy", "setgroups denial was not installed")
            write_at(procfd, "gid_map", "1 65534 1\n")
            if not map_ids(read_at(procfd, "gid_map").split()):
                fail("gid-map-verification", "only fixed B GID must be mapped")
        if starttime(procfd) != child_start or status(child_pid)["PPid"] != [a_pid]:
            fail("pid-identity", "target process identity changed while mapping")
        final_namespace = os.stat("/proc/%d/ns/user" % child_pid)
        if final_namespace.st_dev != ns_dev or final_namespace.st_ino != ns_ino:
            fail("userns-identity", "target namespace changed while mapping")
        print("mapping=%s-passed groups=empty" % mode, flush=True)
    finally:
        os.close(procfd)
except SystemExit:
    raise
except Exception as error:
    fail("helper-error", error)
`

// Clear A's inherited supplementary groups before it creates the child user namespace.
const rootGroupPrepScript = `
import os, stat, sys
def fail(stage, error):
    os.write(2, ("group-preparation-failure=%s detail=%r\n" % (stage, str(error))).encode())
    raise SystemExit(1)
def status(pid):
    values = {}
    with open("/proc/%d/status" % pid, encoding="ascii") as stream:
        for line in stream:
            key, separator, value = line.partition(":")
            if separator and key in ("Uid", "Gid", "PPid", "Groups"):
                values[key] = [int(item) for item in value.split()]
    if any(key not in values for key in ("Uid", "Gid", "PPid", "Groups")):
        raise RuntimeError("incomplete process status")
    return values
def capability_mask(name):
    with open("/proc/self/status", encoding="ascii") as stream:
        for line in stream:
            if line.startswith(name + ":"):
                return int(line.partition(":")[2].strip(), 16)
    raise RuntimeError(name + " missing from process status")
def cgroup(pid):
    with open("/proc/%d/cgroup" % pid, encoding="ascii") as stream:
        for line in stream:
            fields = line.rstrip("\n").split(":", 2)
            if len(fields) == 3 and fields[0] == "0" and fields[1] == "":
                return fields[2]
    raise RuntimeError("unified cgroup membership missing")
try:
    os.chdir("/")
    if os.geteuid() != 0 or len(sys.argv) != 5:
        fail("arguments", "expected root, A PID/UID/GID, and exact probe binary path")
    a_pid, a_uid, a_gid, binary_path = int(sys.argv[1]), int(sys.argv[2]), int(sys.argv[3]), sys.argv[4]
    owner = int(os.environ["SUDO_UID"])
    sudo_gid = int(os.environ["SUDO_GID"])
    sudo_pid = os.getppid()
    a = status(a_pid)
    if owner != a_uid or sudo_gid != a_gid or a["Uid"] != [a_uid] * 4 or a["Gid"] != [a_gid] * 4:
        fail("caller-identity", "A credentials do not match the authenticated sudo caller")
    if sudo_pid != a_pid:
        sudo = status(sudo_pid)
        if sudo["PPid"] != [a_pid]:
            fail("sudo-parent-identity", "root helper was not launched by A through sudo")
    service_cgroup = cgroup(a_pid)
    if cgroup(sudo_pid) != service_cgroup or cgroup(os.getpid()) != service_cgroup:
        fail("service-cgroup", "A, sudo, and root prep helper must share the transient service cgroup")
    if not os.path.isabs(binary_path) or os.path.normpath(binary_path) != binary_path or os.path.basename(binary_path) != "cgroup-v2-delegation-probe":
        fail("probe-path", "unexpected probe executable path")
    if os.readlink("/proc/%d/exe" % a_pid) != binary_path:
        fail("probe-executable-identity", "A is not running the exact probe binary path")
    binary_fd = os.open(binary_path, os.O_RDONLY | os.O_CLOEXEC | os.O_NOFOLLOW)
    try:
        binary = os.fstat(binary_fd)
        process_binary = os.stat("/proc/%d/exe" % a_pid)
        if not stat.S_ISREG(binary.st_mode) or binary.st_ino != process_binary.st_ino or binary.st_dev != process_binary.st_dev:
            fail("probe-executable-identity", "probe path does not name A's exact executable")
        if binary.st_uid != a_uid or binary.st_mode & 0o022 or binary.st_mode & 0o6000 or not binary.st_mode & 0o111:
            fail("probe-executable-ownership", "probe must be A-owned, executable, non-setid, and not group/world writable")
        groups_before = a["Groups"]
        os.setgroups([])
        if os.getgroups():
            fail("supplementary-groups", "root could not clear A's inherited groups (count=%d)" % len(groups_before))
        os.setresgid(a_gid, a_gid, a_gid)
        os.setresuid(a_uid, a_uid, a_uid)
        dropped = status(os.getpid())
        if (dropped["Uid"] != [a_uid] * 4 or dropped["Gid"] != [a_gid] * 4 or
            dropped["Groups"] or os.getgroups() or
            any(capability_mask(name) != 0 for name in ("CapEff", "CapPrm", "CapInh", "CapAmb"))):
            fail("credential-drop", "root prep did not fully drop to group-free A")
        print("group-preparation=passed initial_supplementary_group_count=%d" % len(groups_before), flush=True)
        if cgroup(os.getpid()) != service_cgroup:
            fail("service-cgroup-after-drop", "prepared probe left the transient service cgroup")
        os.execve(binary_fd, [binary_path, "--prepared"], {"PATH": "/usr/bin:/bin", "LANG": "C", "LC_ALL": "C"})
    finally:
        os.close(binary_fd)
except SystemExit:
    raise
except Exception as error:
    fail("helper-error", error)
`

type boundedOutput struct {
	bytes.Buffer
	limit     int
	truncated bool
}

func (output *boundedOutput) Write(value []byte) (int, error) {
	length := len(value)
	available := output.limit - output.Len()
	if available <= 0 {
		output.truncated = length != 0 || output.truncated
		return length, nil
	}
	if length > available {
		output.truncated = true
		value = value[:available]
	}
	_, err := output.Buffer.Write(value)
	return length, err
}

func hasPreparedSuccessMarkers(output string) bool {
	expected := map[string]string{
		"group-preparation":    "passed",
		"capability":           "clone3-cgroupfd-pidfd",
		"cross_uid_capability": "fixed-b-child-userns-fdinfo-pidfd-getfd",
		"host_a_pidfd_getfd":   "passed",
		"status":               "passed",
	}
	counts := make(map[string]int, len(expected))
	matched := make(map[string]int, len(expected))
	for _, line := range strings.Split(output, "\n") {
		for _, field := range strings.Fields(line) {
			key, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			if want, required := expected[key]; required {
				counts[key]++
				if value == want {
					matched[key]++
				}
			}
		}
	}
	for key := range expected {
		if counts[key] != 1 || matched[key] != 1 {
			return false
		}
	}
	return true
}

func runRootMapping(mode string, aPID int, childPID int, nsDev uint64, nsIno uint64,
	childStart uint64, aCgroup string, leafCgroup string) error {
	for _, path := range []string{"/usr/bin/sudo", "/usr/bin/python3"} {
		if err := trustedRootExecutable(path); err != nil {
			return err
		}
	}
	args := []string{
		"-n", "--", "/usr/bin/python3", "-I", "-S", "-c", rootMapScript,
		mode, strconv.Itoa(aPID), strconv.Itoa(childPID), strconv.FormatUint(nsDev, 10),
		strconv.FormatUint(nsIno, 10), strconv.FormatUint(childStart, 10), aCgroup, leafCgroup,
	}
	command := exec.Command("/usr/bin/sudo", args...)
	command.Dir = "/"
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("transient %s map helper failed: %w: %s %s", mode, err,
			strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()))
	}
	if !strings.Contains(stdout.String(), "mapping="+mode+"-passed") {
		return fmt.Errorf("transient %s map helper did not confirm the fixed B map: %s", mode, strings.TrimSpace(stdout.String()))
	}
	fmt.Println(strings.TrimSpace(stdout.String()))
	return nil
}

func runWithRootPreparedGroups() int {
	binaryPath, err := os.Executable()
	if err != nil {
		fmt.Printf("status=failed stage=group-preparation-path detail=%q\n", err.Error())
		return 1
	}
	for _, path := range []string{"/usr/bin/sudo", "/usr/bin/python3"} {
		if err := trustedRootExecutable(path); err != nil {
			fmt.Printf("status=failed stage=group-preparation-prerequisite detail=%q\n", err.Error())
			return 1
		}
	}
	args := []string{
		"-n", "--", "/usr/bin/python3", "-I", "-S", "-c", rootGroupPrepScript,
		strconv.Itoa(os.Getpid()), strconv.Itoa(os.Getuid()), strconv.Itoa(os.Getgid()), binaryPath,
	}
	command := exec.Command("/usr/bin/sudo", args...)
	command.Dir = "/"
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	stdout := boundedOutput{limit: 64 * 1024}
	stderr := boundedOutput{limit: 64 * 1024}
	command.Stdout = &stdout
	command.Stderr = &stderr
	err = command.Run()
	_, _ = os.Stdout.Write(stdout.Bytes())
	_, _ = os.Stderr.Write(stderr.Bytes())
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) && exitError.ExitCode() >= 0 {
			return exitError.ExitCode()
		}
		return 1
	}
	if stdout.truncated || stderr.truncated || !hasPreparedSuccessMarkers(stdout.String()) {
		fmt.Println("status=failed stage=prepared-probe-success-markers")
		return 1
	}
	return 0
}
