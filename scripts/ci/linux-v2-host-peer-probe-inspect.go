//go:build linux

// Linux /proc, cgroup v2, user-namespace, and socket-duplication inspection helpers for linux-v2-host-peer-probe.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func membership() (string, error) {
	return membershipFromPath("/proc/self/cgroup")
}

func membershipFor(pid int) (string, error) {
	return membershipFromPath(fmt.Sprintf("/proc/%d/cgroup", pid))
}

func membershipFromPath(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.SplitN(scanner.Text(), ":", 3)
		if len(fields) == 3 && fields[0] == "0" && fields[1] == "" &&
			strings.HasPrefix(fields[2], "/") && filepath.Clean(fields[2]) == fields[2] {
			return fields[2], nil
		}
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("unified cgroup membership missing")
}

func unescapeMountField(value string) (string, error) {
	var result strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] != '\\' {
			result.WriteByte(value[i])
			continue
		}
		if i+3 >= len(value) {
			return "", fmt.Errorf("invalid mountinfo escape")
		}
		code, err := strconv.ParseUint(value[i+1:i+4], 8, 8)
		if err != nil {
			return "", err
		}
		result.WriteByte(byte(code))
		i += 3
	}
	return result.String(), nil
}

func cgroupDirectory(cgroup string) (string, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return "", err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 4096), 1024*1024)
	bestRoot := ""
	bestDirectory := ""
	for scanner.Scan() {
		line := scanner.Text()
		separator := strings.Index(line, " - ")
		if separator < 0 {
			continue
		}
		before := strings.Fields(line[:separator])
		after := strings.Fields(line[separator+3:])
		if len(before) < 5 || len(after) < 1 || after[0] != "cgroup2" {
			continue
		}
		root, err := unescapeMountField(before[3])
		if err != nil {
			return "", err
		}
		mountpoint, err := unescapeMountField(before[4])
		if err != nil {
			return "", err
		}
		matches := cgroup == root || root == "/" ||
			(strings.HasPrefix(cgroup, strings.TrimSuffix(root, "/")) &&
				strings.HasPrefix(strings.TrimPrefix(cgroup, strings.TrimSuffix(root, "/")), "/"))
		if !matches || len(root) < len(bestRoot) {
			continue
		}
		relative := strings.TrimPrefix(strings.TrimPrefix(cgroup, root), "/")
		bestRoot = root
		bestDirectory = filepath.Join(mountpoint, filepath.FromSlash(relative))
	}
	if err := scanner.Err(); err != nil {
		return "", err
	}
	if bestDirectory == "" {
		return "", fmt.Errorf("cgroup2 mount not found")
	}
	return bestDirectory, nil
}

func statusValue(pid int, name string) (string, error) {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		return "", err
	}
	prefix := name + ":"
	for _, line := range strings.Split(string(contents), "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix)), nil
		}
	}
	return "", fmt.Errorf("%s missing from process status", name)
}

func statusIDs(pid int, name string) ([]int, error) {
	value, err := statusValue(pid, name)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(value)
	if len(fields) != 4 {
		return nil, fmt.Errorf("%s did not contain four IDs", name)
	}
	ids := make([]int, len(fields))
	for i, field := range fields {
		ids[i], err = strconv.Atoi(field)
		if err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func permissionDenied(err error) bool {
	return err != nil && (errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM))
}

func recordCleanupFailure(failure *string, detail *string, stage string, err error) {
	message := stage + ": " + err.Error()
	if *failure == "" {
		*failure = stage
		*detail = err.Error()
		return
	}
	if *detail == "" {
		*detail = message
	} else {
		*detail += "; " + message
	}
}

func usernsCheckChild() int {
	namespace, err := os.Readlink("/proc/self/ns/user")
	if err != nil {
		fmt.Printf("userns-check-failure=%q\n", err.Error())
		return 1
	}
	fmt.Printf("userns=%s\n", namespace)
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		fmt.Printf("userns-check-failure=%q\n", err.Error())
		return 1
	}
	return 0
}

func checkUsernsCreate() error {
	parentNamespace, err := os.Readlink("/proc/self/ns/user")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/proc/self/exe", "--userns-check")
	command.Stderr = io.Discard
	command.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER}
	output, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	input, err := command.StdinPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	waited := false
	defer func() {
		_ = input.Close()
		if !waited {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	line, err := bufio.NewReader(output).ReadString('\n')
	if err != nil {
		return err
	}
	values := parseValues(line)
	childNamespace := values["userns"]
	if childNamespace == "" || childNamespace == parentNamespace {
		return fmt.Errorf("child did not enter a distinct user namespace: %s", strings.TrimSpace(line))
	}
	if _, err := input.Write([]byte{'x'}); err != nil {
		return err
	}
	if err := input.Close(); err != nil {
		return err
	}
	if err := command.Wait(); err != nil {
		waited = true
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	waited = true
	return nil
}

func checkHostPrerequisites(result *report) string {
	dumpable, err := os.ReadFile("/proc/sys/fs/suid_dumpable")
	if err != nil {
		result.suidDumpable = "unavailable"
	} else {
		result.suidDumpable = strings.TrimSpace(string(dumpable))
	}

	maxNamespaces, err := os.ReadFile("/proc/sys/user/max_user_namespaces")
	if err != nil {
		result.failureDetail = err.Error()
		return "read-user-max-user-namespaces"
	}
	maxCount, err := strconv.ParseUint(strings.TrimSpace(string(maxNamespaces)), 10, 64)
	if err != nil || maxCount == 0 {
		result.failureDetail = "user.max_user_namespaces must be positive"
		return "user-namespaces-disabled"
	}
	if unprivilegedClone, err := os.ReadFile("/proc/sys/kernel/unprivileged_userns_clone"); err == nil {
		if strings.TrimSpace(string(unprivilegedClone)) != "1" {
			result.failureDetail = "kernel.unprivileged_userns_clone must be 1"
			return "unprivileged-user-namespaces-disabled"
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		result.failureDetail = err.Error()
		return "read-unprivileged-user-namespaces"
	}
	result.usernsEnabled = true

	// Ubuntu's userns restriction transitions an unconfined creator into the capability-denying
	// unprivileged_userns profile; the exact probe binary must carry the per-program userns exception.
	if restriction, err := os.ReadFile("/proc/sys/kernel/apparmor_restrict_unprivileged_userns"); err == nil &&
		strings.TrimSpace(string(restriction)) == "1" {
		if err := usernsExceptionAttached(); err != nil {
			result.failureDetail = err.Error()
			return "apparmor-unprivileged-userns-restricted"
		}
	}

	capEff, err := statusValue(os.Getpid(), "CapEff")
	if err != nil {
		result.failureDetail = err.Error()
		return "read-host-cap-eff"
	}
	result.hostCapEff = capEff
	capMask, err := strconv.ParseUint(capEff, 16, 64)
	if err != nil || capMask != 0 {
		result.failureDetail = "the host runner process must have CapEff=0"
		return "host-capabilities-nonzero"
	}
	hostUIDs, uidErr := statusIDs(os.Getpid(), "Uid")
	hostGIDs, gidErr := statusIDs(os.Getpid(), "Gid")
	if uidErr != nil || gidErr != nil || len(hostUIDs) != 4 || len(hostGIDs) != 4 {
		result.failureDetail = "could not verify A's host UID/GID tuple"
		return "host-id-tuple"
	}
	for i := range hostUIDs {
		if hostUIDs[i] == probeBUID || hostGIDs[i] == probeBGID {
			result.failureDetail = "fixed B UID/GID must differ from every A UID/GID"
			return "fixed-b-not-distinct"
		}
	}
	groups, err := statusValue(os.Getpid(), "Groups")
	if err != nil {
		result.failureDetail = err.Error()
		return "read-host-supplementary-groups"
	}
	groupCount := len(strings.Fields(groups))
	if groupCount != 0 {
		result.failureDetail = fmt.Sprintf("A has %d supplementary groups; this probe cannot sanitize them without the production root launcher", groupCount)
		return "host-supplementary-groups-not-empty"
	}
	if err := checkUsernsCreate(); err != nil {
		result.failureDetail = err.Error()
		return "user-namespace-create-denied"
	}
	result.usernsCreated = true
	return ""
}

func usernsExceptionAttached() error {
	for _, label := range []string{"/proc/self/attr/current", "/proc/self/attr/apparmor/current"} {
		contents, err := os.ReadFile(label)
		if err != nil {
			continue
		}
		value := strings.TrimSpace(string(contents))
		if value == "" || value == "unconfined" {
			return fmt.Errorf("AppArmor userns restriction is active and the process label is %q; attach a per-program userns exception to the probe binary", value)
		}
		return nil
	}
	return fmt.Errorf("AppArmor userns restriction is active but no AppArmor process label was readable")
}

func exactIDMap(pid int, name string, expectedID int) error {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", pid, name))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(contents))
	expected := []string{"1", strconv.Itoa(expectedID), "1"}
	if len(fields) != len(expected) {
		return fmt.Errorf("%s was not a single-ID B-only mapping", name)
	}
	for i := range expected {
		if fields[i] != expected[i] {
			return fmt.Errorf("%s was not the required B-only mapping", name)
		}
	}
	return nil
}

func namespaceIdentity(pid int) (uint64, uint64, error) {
	info, err := os.Stat(fmt.Sprintf("/proc/%d/ns/user", pid))
	if err != nil {
		return 0, 0, err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("user namespace stat unavailable")
	}
	return uint64(stat.Dev), stat.Ino, nil
}

func processStartTime(pid int) (uint64, error) {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	end := strings.LastIndex(string(contents), ")")
	if end < 0 {
		return 0, fmt.Errorf("process stat command field malformed")
	}
	fields := strings.Fields(string(contents)[end+1:])
	if len(fields) <= 19 {
		return 0, fmt.Errorf("process start time missing")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

func trustedRootExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 || !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not a trusted root-owned executable", path)
	}
	return nil
}

func parseValues(line string) map[string]string {
	values := make(map[string]string)
	for _, field := range strings.Fields(line) {
		key, value, ok := strings.Cut(field, "=")
		if ok {
			values[key] = value
		}
	}
	return values
}

func procSocketInode(pid int, fd int) (uint64, error) {
	contents, err := os.ReadFile(fmt.Sprintf("/proc/%d/fdinfo/%d", pid, fd))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(contents), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "ino:" {
			infoInode, err := strconv.ParseUint(fields[1], 10, 64)
			if err != nil {
				return 0, err
			}
			return infoInode, nil
		}
	}
	return 0, fmt.Errorf("inode missing from fdinfo")
}

func tcpFD(conn *net.TCPConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd := -1
	if err := raw.Control(func(value uintptr) { fd = int(value) }); err != nil {
		return -1, err
	}
	if fd < 0 {
		return -1, fmt.Errorf("TCP socket descriptor missing")
	}
	return fd, nil
}

func socketNetnsCookie(fd int) (uint64, error) {
	var cookie uint64
	length := uint32(8)
	_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT,
		uintptr(fd), uintptr(syscall.SOL_SOCKET), uintptr(soNetNSCookie),
		uintptr(unsafe.Pointer(&cookie)), uintptr(unsafe.Pointer(&length)), 0)
	runtime.KeepAlive(&cookie)
	runtime.KeepAlive(&length)
	if errno != 0 {
		return 0, errno
	}
	if length != 8 {
		return 0, fmt.Errorf("SO_NETNS_COOKIE returned %d bytes", length)
	}
	return cookie, nil
}

func sameTCPAddr(left net.Addr, right net.Addr) bool {
	a, okA := left.(*net.TCPAddr)
	b, okB := right.(*net.TCPAddr)
	return okA && okB && a.Port == b.Port && bytes.Equal(a.IP.To4(), b.IP.To4())
}

func verifySocketDuplicate(fd int, inode uint64, expectedLocal net.Addr,
	expectedRemote net.Addr, expectedNetnsCookie uint64) (uint64, error) {
	duplicateFile := os.NewFile(uintptr(fd), "pidfd-getfd-socket")
	if duplicateFile == nil {
		_ = syscall.Close(fd)
		return 0, fmt.Errorf("duplicated descriptor was invalid")
	}
	defer duplicateFile.Close()
	var duplicateStat syscall.Stat_t
	if err := syscall.Fstat(fd, &duplicateStat); err != nil || uint64(duplicateStat.Ino) != inode {
		return 0, fmt.Errorf("pidfd duplicate did not match fdinfo inode %d: %v", inode, err)
	}
	socketType, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || socketType != unix.SOCK_STREAM {
		return 0, fmt.Errorf("expected SOCK_STREAM: %v", err)
	}
	tcpInfo, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	if err != nil || tcpInfo.State != 1 {
		return 0, fmt.Errorf("expected TCP_ESTABLISHED: %v", err)
	}
	connection, err := net.FileConn(duplicateFile)
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	local, okLocal := connection.LocalAddr().(*net.TCPAddr)
	remote, okRemote := connection.RemoteAddr().(*net.TCPAddr)
	if !okLocal || !okRemote || !local.IP.IsLoopback() || !remote.IP.IsLoopback() ||
		local.Port == 0 || remote.Port == 0 || !sameTCPAddr(local, expectedLocal) ||
		!sameTCPAddr(remote, expectedRemote) {
		return 0, fmt.Errorf("duplicated B socket tuple did not match the live loopback connection")
	}
	netnsCookie, err := socketNetnsCookie(fd)
	if err != nil || netnsCookie == 0 || netnsCookie != expectedNetnsCookie {
		return 0, fmt.Errorf("duplicated B socket network namespace cookie mismatch: %v", err)
	}
	return netnsCookie, nil
}

func probeLeafWriteDenied(leafDirectory string) error {
	file, err := os.OpenFile(filepath.Join(leafDirectory, "cgroup.procs"), os.O_WRONLY, 0)
	if err != nil {
		if permissionDenied(err) {
			return nil
		}
		return fmt.Errorf("opening A's cgroup.procs did not return EACCES/EPERM: %w", err)
	}
	defer file.Close()
	_, err = file.Write([]byte("not-a-pid\n"))
	if permissionDenied(err) {
		return nil
	}
	if err == nil {
		return fmt.Errorf("B could write A's cgroup.procs")
	}
	return fmt.Errorf("writing A's cgroup.procs returned %v, not EACCES/EPERM", err)
}

var errPopulatedEntryMissing = errors.New("populated entry missing from cgroup.events")

func leafIsEmpty(leafDirectory string) (bool, error) {
	events, err := os.ReadFile(filepath.Join(leafDirectory, "cgroup.events"))
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(events))
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i] == "populated" {
			return fields[i+1] == "0", nil
		}
	}
	return false, errPopulatedEntryMissing
}

func waitForLeafEmpty(leafDirectory string) error {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		empty, err := leafIsEmpty(leafDirectory)
		if err != nil {
			return err
		}
		if empty {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("delegated leaf remained populated after cross-UID cleanup")
}
