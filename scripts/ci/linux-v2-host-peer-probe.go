//go:build linux

// Credential-free Linux user-namespace/fdinfo/pidfd_getfd prerequisite probe.
// This reports host prerequisites only, not production A/B installation or native support.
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

	"golang.org/x/sys/unix"
)

const (
	probeBUID     = 65534
	probeBGID     = 65534
	capSysSetgid  = 6
	capSysSetuid  = 7
	capSysPtrace  = 19
	soNetNSCookie = 71
)

type report struct {
	uid                int
	childUID           int
	bUID               int
	kernel             string
	cgroup             string
	leafCgroup         string
	capability         string
	crossUIDCapability string
	suidDumpable       string
	usernsEnabled      bool
	usernsCreated      bool
	hostCapEff         string
	failureDetail      string
}

func child() int {
	cgroup, err := membership()
	if err != nil {
		return 1
	}
	fmt.Printf("uid=%d\ncgroup_path=%s\n", os.Geteuid(), cgroup)
	return 0
}

func peerFailure(stage string, err error) int {
	fmt.Printf("peer-failure=%s detail=%q\n", stage, err.Error())
	return 1
}

func socketPeer() int {
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return peerFailure("set-nondumpable", err)
	}
	if os.Getuid() != 1 || os.Getgid() != 1 {
		return peerFailure("fixed-b-namespace-credentials", fmt.Errorf("expected namespace uid/gid 1"))
	}
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return peerFailure("loopback-listen", err)
	}
	defer listener.Close()
	fmt.Printf("port=%d\n", listener.Addr().(*net.TCPAddr).Port)
	connection, err := listener.AcceptTCP()
	if err != nil {
		return peerFailure("loopback-accept", err)
	}
	defer connection.Close()
	fd, err := tcpFD(connection)
	if err != nil {
		return peerFailure("socket-fd", err)
	}
	if err := probeLeafWriteDenied(os.Args[2]); err != nil {
		return peerFailure("b-cgroup-write-permission", err)
	}
	fmt.Printf("socket-ready fd=%d uid=%d gid=%d leaf_write=denied\n", fd, os.Getuid(), os.Getgid())
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		return peerFailure("socket-peer-wait", err)
	}
	return 0
}

func namespaceLaunchCapabilities() string {
	fields := []string{"CapEff", "CapPrm", "CapAmb", "NoNewPrivs", "Seccomp"}
	var values []string
	for _, field := range fields {
		value, err := statusValue(os.Getpid(), field)
		if err != nil {
			values = append(values, field+"=unavailable")
			continue
		}
		values = append(values, field+"="+strings.ReplaceAll(value, " ", "_"))
		if field == "CapEff" || field == "CapPrm" || field == "CapAmb" {
			mask, err := strconv.ParseUint(value, 16, 64)
			if err != nil {
				values = append(values, field+"_parse=failed")
				continue
			}
			for _, capability := range []struct {
				name string
				bit  uint
			}{{"setgid", 6}, {"setuid", 7}, {"ptrace", 19}} {
				values = append(values, field+"_"+capability.name+"="+strconv.FormatBool(mask&(1<<capability.bit) != 0))
			}
		}
	}
	return strings.Join(values, " ")
}

// B's exec preserves the inheritable set (capabilities(7) P'(inheritable)=P(inheritable)), so the worker
// clears it alongside the ambient set before B starts.
func clearInheritableCapabilities() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var sets [2]unix.CapUserData
	if err := unix.Capget(&header, &sets[0]); err != nil {
		return err
	}
	sets[0].Inheritable = 0
	sets[1].Inheritable = 0
	return unix.Capset(&header, &sets[0])
}

func namespaceWorker(leafDirectory string, parentUserNS string, input *bufio.Reader) int {
	currentUserNS, err := os.Readlink("/proc/self/ns/user")
	if err != nil {
		return peerFailure("read-worker-userns", err)
	}
	if currentUserNS == parentUserNS {
		return peerFailure("worker-userns-not-child", fmt.Errorf("worker remained in A's parent user namespace"))
	}

	// The B-only uid map leaves in-namespace 0 unmapped, so cap_emulate_setxuid never fires for B and
	// its exec keeps the ambient and inheritable sets (capabilities(7)); sets are per-thread, hence the lock.
	runtime.LockOSThread()
	if err := unix.Prctl(unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL, 0, 0, 0); err != nil {
		return peerFailure("worker-ambient-caps-clear", err)
	}
	if err := clearInheritableCapabilities(); err != nil {
		return peerFailure("worker-inheritable-caps-clear", err)
	}

	peer := exec.Command("/proc/self/exe", "--socket-peer", leafDirectory)
	peer.Dir = "/"
	peer.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	peerPIDFD := -1
	peer.SysProcAttr = &syscall.SysProcAttr{
		Credential: &syscall.Credential{Uid: 1, Gid: 1, NoSetGroups: true},
		Pdeathsig:  syscall.SIGKILL,
		PidFD:      &peerPIDFD,
	}
	peerOutput, err := peer.StdoutPipe()
	if err != nil {
		return peerFailure("peer-stdout", err)
	}
	peerInput, err := peer.StdinPipe()
	if err != nil {
		return peerFailure("peer-stdin", err)
	}
	peer.Stderr = io.Discard
	if err := peer.Start(); err != nil {
		fmt.Printf("peer-start-diagnostic error=%q %s\n", err.Error(), namespaceLaunchCapabilities())
		if peerPIDFD >= 0 {
			_ = syscall.Close(peerPIDFD)
		}
		return peerFailure("cross-uid-b-launch", err)
	}
	if peerPIDFD < 0 {
		_ = peer.Process.Kill()
		_ = peer.Wait()
		return peerFailure("cross-uid-b-pidfd", fmt.Errorf("B launch did not return a pidfd"))
	}
	defer unix.Close(peerPIDFD)
	defer func() {
		_ = peerInput.Close()
		_ = peer.Process.Kill()
		_ = peer.Wait()
	}()

	peerReader := bufio.NewReader(peerOutput)
	portLine, err := peerReader.ReadString('\n')
	if err != nil {
		return peerFailure("loopback-listener-ready", err)
	}
	portValues := parseValues(portLine)
	port, err := strconv.Atoi(portValues["port"])
	if err != nil || port < 1 || port > 65535 {
		return peerFailure("loopback-listener-port", fmt.Errorf("invalid listener port"))
	}
	connection, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 5*time.Second)
	if err != nil {
		return peerFailure("loopback-connect", err)
	}
	defer connection.Close()
	client, ok := connection.(*net.TCPConn)
	if !ok {
		return peerFailure("loopback-client-type", fmt.Errorf("connection was not TCP"))
	}

	peerLine, err := peerReader.ReadString('\n')
	if err != nil {
		return peerFailure("b-socket-ready", err)
	}
	peerValues := parseValues(peerLine)
	if peerValues["leaf_write"] != "denied" || peerValues["uid"] != "1" || peerValues["gid"] != "1" {
		return peerFailure("b-cgroup-write-permission", fmt.Errorf("B identity or denied leaf write was not proved"))
	}
	fd, err := strconv.Atoi(peerValues["fd"])
	if err != nil || fd < 0 {
		return peerFailure("b-socket-fd", fmt.Errorf("invalid B socket descriptor"))
	}
	clientLocal := client.LocalAddr().(*net.TCPAddr)
	clientRemote := client.RemoteAddr().(*net.TCPAddr)
	if !clientLocal.IP.IsLoopback() || !clientRemote.IP.IsLoopback() ||
		clientLocal.Port == 0 || clientRemote.Port == 0 {
		return peerFailure("loopback-client-tuple", fmt.Errorf("client was not an established loopback TCP connection"))
	}
	clientFD, err := tcpFD(client)
	if err != nil {
		return peerFailure("client-socket-fd", err)
	}
	clientNetnsCookie, err := socketNetnsCookie(clientFD)
	if err != nil || clientNetnsCookie == 0 {
		return peerFailure("client-socket-netns-cookie", fmt.Errorf("loopback client lacked a network namespace cookie: %v", err))
	}
	peerStart, err := processStartTime(peer.Process.Pid)
	if err != nil {
		return peerFailure("b-process-start-time", err)
	}
	fmt.Printf("peer pid=%d start=%d fd=%d leaf_write=denied client_local_ip=%s client_local_port=%d client_remote_ip=%s client_remote_port=%d client_netns_cookie=%d\n",
		peer.Process.Pid, peerStart, fd, clientLocal.IP.String(), clientLocal.Port,
		clientRemote.IP.String(), clientRemote.Port, clientNetnsCookie)

	signal, err := input.ReadByte()
	if err != nil || signal != 'P' {
		return peerFailure("host-a-cross-uid-check", fmt.Errorf("host A did not authorize namespace proof"))
	}

	inode, err := procSocketInode(peer.Process.Pid, fd)
	if err != nil {
		return peerFailure("namespace-fdinfo-permission", err)
	}
	duplicateFD, err := unix.PidfdGetfd(peerPIDFD, fd, 0)
	if err != nil {
		return peerFailure("namespace-pidfd-getfd-permission", err)
	}
	netnsCookie, err := verifySocketDuplicate(duplicateFD, inode, clientRemote, clientLocal, clientNetnsCookie)
	if err != nil {
		return peerFailure("namespace-duplicated-socket", err)
	}
	fmt.Printf("namespace-proof=passed fdinfo_inode=%d tuple=%s:%d<->%s:%d tcp_state=ESTABLISHED netns_cookie=%d pidfd_getfd=passed\n",
		inode, clientRemote.IP.String(), clientRemote.Port, clientLocal.IP.String(), clientLocal.Port, netnsCookie)
	return 0
}

func runCrossUIDProbe(result *report, leafFD *os.File, leafDirectory string) (failure string, detail string) {
	leafInfo, err := os.Stat(leafDirectory)
	if err != nil {
		return "cross-uid-leaf-stat", err.Error()
	}
	leafStat, ok := leafInfo.Sys().(*syscall.Stat_t)
	if !ok || int(leafStat.Uid) != result.uid {
		return "cross-uid-leaf-not-owned-by-a", "delegated probe leaf must be owned by A"
	}
	procsInfo, err := os.Stat(filepath.Join(leafDirectory, "cgroup.procs"))
	if err != nil {
		return "cross-uid-leaf-procs-stat", err.Error()
	}
	procsStat, ok := procsInfo.Sys().(*syscall.Stat_t)
	if !ok || int(procsStat.Uid) != result.uid {
		return "cross-uid-leaf-procs-not-owned-by-a", "delegated cgroup.procs must be owned by A"
	}
	parentUserNS, err := os.Readlink("/proc/self/ns/user")
	if err != nil {
		return "parent-userns-read", err.Error()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		return "cross-uid-executable-path", err.Error()
	}
	if err := trustedRootExecutable("/usr/bin/python3"); err != nil {
		return "cross-uid-python-prerequisite", err.Error()
	}
	command := exec.CommandContext(ctx, "/usr/bin/python3", "-I", "-S", "-c",
		namespaceGateScript, executable, leafDirectory, parentUserNS)
	command.Dir = "/"
	command.Env = []string{"PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C"}
	command.Stderr = io.Discard
	pidFD := -1
	command.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags:  syscall.CLONE_NEWUSER,
		UseCgroupFD: true,
		CgroupFD:    int(leafFD.Fd()),
		PidFD:       &pidFD,
		AmbientCaps: []uintptr{capSysSetgid, capSysSetuid, capSysPtrace},
	}
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		return "userns-ready-pipe", err.Error()
	}
	defer readyRead.Close()
	command.ExtraFiles = []*os.File{readyWrite}
	input, err := command.StdinPipe()
	if err != nil {
		_ = readyWrite.Close()
		return "userns-stdin", err.Error()
	}
	output, err := command.StdoutPipe()
	if err != nil {
		_ = readyWrite.Close()
		_ = input.Close()
		return "userns-stdout", err.Error()
	}
	if err := command.Start(); err != nil {
		_ = readyWrite.Close()
		_ = input.Close()
		return "cross-uid-userns-create", err.Error()
	}
	waited := false
	defer func() {
		_ = input.Close()
		_ = readyWrite.Close()
		if !waited {
			_ = command.Process.Kill()
			_ = command.Wait()
			waited = true
		}
		if err := waitForLeafEmpty(leafDirectory); err != nil {
			recordCleanupFailure(&failure, &detail, "cross-uid-child-cleanup", err)
		}
	}()
	_ = readyWrite.Close()
	pid := command.Process.Pid
	if pidFD < 0 {
		return "cross-uid-userns-pidfd", "clone3 did not return a pidfd"
	}
	defer syscall.Close(pidFD)
	ready := make([]byte, 1)
	if _, err := io.ReadFull(readyRead, ready); err != nil || ready[0] != 'E' {
		diagnostic, _ := io.ReadAll(output)
		return "cross-uid-userns-create", fmt.Sprintf("child user namespace unavailable: %v: %s", err, strings.TrimSpace(string(diagnostic)))
	}
	fmt.Println("namespace_gate_groups=empty")
	nsDev, nsIno, err := namespaceIdentity(pid)
	if err != nil {
		return "cross-uid-userns-identity", err.Error()
	}
	childStart, err := processStartTime(pid)
	if err != nil {
		return "cross-uid-child-identity", err.Error()
	}
	if err := runRootMapping("uid", os.Getpid(), pid, nsDev, nsIno, childStart,
		result.cgroup, result.leafCgroup); err != nil {
		return "cross-uid-fixed-b-uid-map", err.Error()
	}
	if err := exactIDMap(pid, "uid_map", probeBUID); err != nil {
		return "cross-uid-fixed-b-uid-map", err.Error()
	}
	if _, err := input.Write([]byte{'U'}); err != nil {
		return "cross-uid-clear-groups", err.Error()
	}
	if _, err := io.ReadFull(readyRead, ready); err != nil || ready[0] != 'G' {
		diagnostic, _ := io.ReadAll(output)
		return "cross-uid-gid-map-ready", fmt.Sprintf("namespace gate did not reach the GID map boundary: %v: %s", err, strings.TrimSpace(string(diagnostic)))
	}
	if err := runRootMapping("gid", os.Getpid(), pid, nsDev, nsIno, childStart,
		result.cgroup, result.leafCgroup); err != nil {
		return "cross-uid-fixed-b-gid-map", err.Error()
	}
	if err := exactIDMap(pid, "gid_map", probeBGID); err != nil {
		return "cross-uid-fixed-b-gid-map", err.Error()
	}
	setgroups, err := os.ReadFile(fmt.Sprintf("/proc/%d/setgroups", pid))
	if err != nil || strings.TrimSpace(string(setgroups)) != "deny" {
		return "cross-uid-setgroups-policy", "setgroups policy was not deny after the B-only GID map"
	}
	fmt.Println("userns_uid_map=1,65534,1")
	fmt.Println("userns_gid_map=1,65534,1")
	fmt.Println("userns_setgroups=deny")
	fmt.Println("root_mapping=transient-helper-in-delegated-unit")
	if _, err := input.Write([]byte{'G'}); err != nil {
		return "cross-uid-userns-release", err.Error()
	}

	parentNamespace, err := os.Readlink("/proc/self/ns/user")
	if err != nil {
		return "parent-userns-read", err.Error()
	}
	childNamespace, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/user", pid))
	if err != nil || childNamespace == parentNamespace {
		return "cross-uid-userns-not-child", "A-owned child user namespace was not observed"
	}
	ownerIDs, err := statusIDs(pid, "Uid")
	if err != nil || len(ownerIDs) != 4 || ownerIDs[0] != result.uid || ownerIDs[1] != result.uid ||
		ownerIDs[2] != result.uid || ownerIDs[3] != result.uid {
		return "cross-uid-userns-owner", "user namespace worker did not retain A's host UID"
	}
	parentGIDs, err := statusIDs(os.Getpid(), "Gid")
	workerGIDs, workerGIDErr := statusIDs(pid, "Gid")
	if err != nil || workerGIDErr != nil || len(parentGIDs) != 4 || len(workerGIDs) != 4 {
		return "cross-uid-userns-owner-gid", "could not verify A's host GID in the namespace worker"
	}
	for i := range parentGIDs {
		if workerGIDs[i] != parentGIDs[i] {
			return "cross-uid-userns-owner-gid", "user namespace worker did not retain A's host GID"
		}
	}
	groups, err := statusValue(pid, "Groups")
	if err != nil || strings.TrimSpace(groups) != "" {
		return "cross-uid-groups-not-cleared", "A-owned namespace worker retained supplementary groups"
	}
	workerCaps, err := statusValue(pid, "CapEff")
	workerCapMask, capErr := strconv.ParseUint(workerCaps, 16, 64)
	if err != nil || capErr != nil || workerCapMask&(1<<capSysPtrace) == 0 {
		return "namespace-cap-sys-ptrace-unavailable", "A-owned child namespace lacks CAP_SYS_PTRACE"
	}
	if result.hostCapEff != "0000000000000000" {
		return "host-capabilities-changed", "A must retain host CapEff=0"
	}
	hostCapEff, err := statusValue(os.Getpid(), "CapEff")
	if err != nil || strings.TrimSpace(hostCapEff) != "0000000000000000" {
		return "host-capabilities-changed", "A must retain host CapEff=0"
	}

	reader := bufio.NewReader(output)
	line, err := reader.ReadString('\n')
	if err != nil {
		return "cross-uid-b-launch", fmt.Sprintf("B socket peer did not become ready: %v", err)
	}
	values := parseValues(line)
	if !strings.HasPrefix(line, "peer ") {
		return "cross-uid-b-launch", strings.TrimSpace(line)
	}
	peerPID, err := strconv.Atoi(values["pid"])
	if err != nil || peerPID <= 0 {
		return "cross-uid-b-launch", "invalid B PID"
	}
	peerStart, err := strconv.ParseUint(values["start"], 10, 64)
	if err != nil || peerStart == 0 {
		return "cross-uid-b-start-time", "invalid B start time"
	}
	peerFD, err := strconv.Atoi(values["fd"])
	if err != nil || peerFD < 0 {
		return "cross-uid-b-socket-fd", "invalid B socket FD"
	}
	clientLocalIP := net.ParseIP(values["client_local_ip"])
	clientLocalPort, localPortErr := strconv.Atoi(values["client_local_port"])
	clientRemoteIP := net.ParseIP(values["client_remote_ip"])
	clientRemotePort, remotePortErr := strconv.Atoi(values["client_remote_port"])
	clientNetnsCookie, cookieErr := strconv.ParseUint(values["client_netns_cookie"], 10, 64)
	if localPortErr != nil || remotePortErr != nil || cookieErr != nil ||
		clientLocalIP == nil || clientRemoteIP == nil || !clientLocalIP.IsLoopback() ||
		!clientRemoteIP.IsLoopback() || clientLocalPort < 1 || clientRemotePort < 1 || clientNetnsCookie == 0 {
		return "cross-uid-loopback-metadata", "B peer did not forward a valid live loopback tuple and network namespace cookie"
	}
	expectedLocal := &net.TCPAddr{IP: clientRemoteIP, Port: clientRemotePort}
	expectedRemote := &net.TCPAddr{IP: clientLocalIP, Port: clientLocalPort}
	hostPeerFD, err := unix.PidfdOpen(peerPID, 0)
	if err != nil {
		return "host-a-pidfd-open", err.Error()
	}
	defer unix.Close(hostPeerFD)
	currentStart, err := processStartTime(peerPID)
	if err != nil || currentStart != peerStart {
		return "host-a-b-pid-identity", "B PID/start-time changed before host-A pidfd acquisition"
	}
	peerParent, err := statusValue(peerPID, "PPid")
	parentPID, parentErr := strconv.Atoi(peerParent)
	if err != nil || parentErr != nil || parentPID != pid {
		return "host-a-b-parent-identity", "B was not the exact child of A's namespace worker"
	}
	if values["leaf_write"] != "denied" {
		return "cross-uid-b-cgroup-write", "B did not prove denial on A's cgroup.procs"
	}
	peerUIDs, err := statusIDs(peerPID, "Uid")
	if err != nil || len(peerUIDs) != 4 || peerUIDs[0] != probeBUID || peerUIDs[1] != probeBUID ||
		peerUIDs[2] != probeBUID || peerUIDs[3] != probeBUID {
		return "cross-uid-b-host-uid", "B process did not run with the fixed host UID"
	}
	peerGIDs, err := statusIDs(peerPID, "Gid")
	if err != nil || len(peerGIDs) != 4 || peerGIDs[0] != probeBGID || peerGIDs[1] != probeBGID ||
		peerGIDs[2] != probeBGID || peerGIDs[3] != probeBGID {
		return "cross-uid-b-host-gid", "B process did not run with the fixed host GID"
	}
	peerGroups, err := statusValue(peerPID, "Groups")
	if err != nil || strings.TrimSpace(peerGroups) != "" {
		return "cross-uid-b-groups-not-empty", "B retained supplementary groups"
	}
	for _, field := range []string{"CapEff", "CapPrm", "CapInh", "CapAmb"} {
		value, err := statusValue(peerPID, field)
		if err != nil || strings.TrimSpace(value) != "0000000000000000" {
			return "cross-uid-b-capabilities-nonzero", fmt.Sprintf("B must have %s=0", field)
		}
	}
	peerUserNS, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/user", peerPID))
	if err != nil || peerUserNS != childNamespace {
		return "cross-uid-b-userns", "B was not launched in A's child user namespace"
	}
	peerCgroup, err := membershipFor(peerPID)
	if err != nil || peerCgroup != result.leafCgroup {
		return "cross-uid-b-cgroup", "B was not launched in A's exact delegated leaf"
	}

	hostCapEff, err = statusValue(os.Getpid(), "CapEff")
	if err != nil || strings.TrimSpace(hostCapEff) != "0000000000000000" {
		return "host-a-capabilities-nonzero", "host A must retain CapEff=0 for its positive B socket proof"
	}
	inode, err := procSocketInode(peerPID, peerFD)
	if err != nil {
		return "host-a-fdinfo-permission", err.Error()
	}
	hostDuplicate, err := unix.PidfdGetfd(hostPeerFD, peerFD, 0)
	if err != nil {
		return "host-a-pidfd-getfd-permission", err.Error()
	}
	hostNetnsCookie, err := verifySocketDuplicate(hostDuplicate, inode, expectedLocal, expectedRemote, clientNetnsCookie)
	if err != nil {
		return "host-a-duplicated-socket", err.Error()
	}
	fmt.Printf("host_a_pidfd_getfd=passed b_pid=%d b_start=%d fdinfo_inode=%d netns_cookie=%d host_cap_eff=0\n",
		peerPID, peerStart, inode, hostNetnsCookie)

	if _, err := input.Write([]byte{'P'}); err != nil {
		return "cross-uid-namespace-release", err.Error()
	}
	proof, err := io.ReadAll(reader)
	if err != nil {
		return "namespace-pidfd-proof-read", err.Error()
	}
	waitErr := command.Wait()
	waited = true
	if waitErr != nil {
		if ctx.Err() != nil {
			return "cross-uid-probe-timeout", ctx.Err().Error()
		}
		return "cross-uid-namespace-pidfd-proof", waitErr.Error() + ": " + strings.TrimSpace(string(proof))
	}
	if !strings.Contains(string(proof), "namespace-proof=passed") ||
		!strings.Contains(string(proof), "fdinfo_inode=") ||
		!strings.Contains(string(proof), "tcp_state=ESTABLISHED") ||
		!strings.Contains(string(proof), "netns_cookie=") ||
		!strings.Contains(string(proof), "pidfd_getfd=passed") {
		return "cross-uid-namespace-pidfd-proof", strings.TrimSpace(string(proof))
	}
	// The worker's proof travels A's private pipe; re-echo the validated line so the unit log carries it.
	fmt.Println(strings.TrimSpace(string(proof)))
	return "", ""
}

func runProbe() (result report, failure string) {
	result.uid = os.Geteuid()
	result.bUID = probeBUID
	result.capability = "not-proven"
	result.crossUIDCapability = "not-proven"
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return result, "kernel-version"
	}
	result.kernel = "linux/" + strings.TrimSpace(string(kernel))
	if result.uid == 0 {
		return result, "runner-is-root"
	}
	result.cgroup, err = membership()
	if err != nil {
		result.failureDetail = err.Error()
		return result, "parent-membership"
	}
	if failure := checkHostPrerequisites(&result); failure != "" {
		return result, failure
	}
	parentDirectory, err := cgroupDirectory(result.cgroup)
	if err != nil {
		return result, "cgroup2-mount"
	}
	leafDirectory, err := os.MkdirTemp(parentDirectory, "symmetry-cgroup-probe-")
	if err != nil {
		result.capability = "unavailable"
		return result, "delegated-parent-not-writable"
	}
	result.leafCgroup = result.cgroup
	if result.leafCgroup != "/" {
		result.leafCgroup += "/"
	}
	result.leafCgroup += filepath.Base(leafDirectory)
	leafCreated := true
	var leafFD *os.File
	defer func() {
		if leafFD != nil {
			if err := leafFD.Close(); err != nil {
				recordCleanupFailure(&failure, &result.failureDetail, "close-leaf-fd", err)
			}
		}
		if leafCreated {
			if err := os.Remove(leafDirectory); err != nil {
				recordCleanupFailure(&failure, &result.failureDetail, "remove-leaf", err)
			}
		}
	}()
	leafFD, err = os.Open(leafDirectory)
	if err != nil {
		return result, "open-leaf-fd"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	output := new(bytes.Buffer)
	pidFD := -1
	command := exec.CommandContext(ctx, "/proc/self/exe", "--child")
	command.Stdout = output
	command.Stderr = io.Discard
	command.SysProcAttr = &syscall.SysProcAttr{
		UseCgroupFD: true,
		CgroupFD:    int(leafFD.Fd()),
		PidFD:       &pidFD,
	}
	if err := command.Start(); err != nil {
		result.capability = "unavailable"
		return result, "clone3-cgroupfd-pidfd"
	}
	if pidFD < 0 {
		cancel()
		_ = command.Wait()
		result.capability = "unavailable"
		return result, "pidfd-not-returned"
	}
	pidFDErr := syscall.Close(pidFD)
	waitErr := command.Wait()
	timedOut := ctx.Err() != nil
	cancel()
	if pidFDErr != nil {
		return result, "close-pidfd"
	}
	if waitErr != nil {
		if timedOut {
			return result, "child-timeout"
		}
		return result, "child-exit"
	}

	values := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			values[key] = value
		}
	}
	result.childUID, err = strconv.Atoi(values["uid"])
	if err != nil || result.childUID != result.uid {
		return result, "child-uid-mismatch"
	}
	if values["cgroup_path"] != result.leafCgroup {
		return result, "child-leaf-mismatch"
	}
	empty, err := leafIsEmpty(leafDirectory)
	if err != nil && !errors.Is(err, errPopulatedEntryMissing) {
		return result, "read-cgroup-events"
	}
	if !empty {
		return result, "leaf-still-populated"
	}
	result.capability = "clone3-cgroupfd-pidfd"
	if failure, detail := runCrossUIDProbe(&result, leafFD, leafDirectory); failure != "" {
		result.failureDetail = detail
		return result, failure
	}
	empty, err = leafIsEmpty(leafDirectory)
	if err != nil && !errors.Is(err, errPopulatedEntryMissing) {
		return result, "read-cross-uid-cgroup-events"
	}
	if !empty {
		return result, "cross-uid-leaf-still-populated"
	}
	result.crossUIDCapability = "fixed-b-child-userns-fdinfo-pidfd-getfd"
	return result, ""
}

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--userns-check" {
		os.Exit(usernsCheckChild())
	}
	if len(os.Args) == 2 && os.Args[1] == "--child" {
		os.Exit(child())
	}
	if len(os.Args) == 4 && os.Args[1] == "--namespace-worker" {
		os.Exit(namespaceWorker(os.Args[2], os.Args[3], bufio.NewReader(os.Stdin)))
	}
	if len(os.Args) == 3 && os.Args[1] == "--socket-peer" {
		os.Exit(socketPeer())
	}
	if len(os.Args) == 1 {
		// The wrapper proves the unit stop from this path, so print it before anything that can fail.
		cgroup, err := membership()
		if err != nil {
			fmt.Printf("status=failed stage=parent-membership detail=%q\n", err.Error())
			os.Exit(1)
		}
		fmt.Printf("cgroup_path=%s\n", cgroup)
		os.Exit(runWithRootPreparedGroups())
	}
	if len(os.Args) != 2 || os.Args[1] != "--prepared" {
		fmt.Println("status=failed stage=invalid-probe-invocation")
		os.Exit(2)
	}
	result, failure := runProbe()
	fmt.Printf("uid=%d\n", result.uid)
	fmt.Printf("cross_uid_target=%d\n", result.bUID)
	fmt.Printf("cross_gid_target=%d\n", probeBGID)
	if result.childUID != 0 {
		fmt.Printf("child_uid=%d\n", result.childUID)
	}
	if result.kernel != "" {
		fmt.Printf("kernel=%s\n", result.kernel)
	}
	if result.leafCgroup != "" {
		fmt.Printf("leaf_cgroup_path=%s\n", result.leafCgroup)
	}
	fmt.Printf("capability=%s\n", result.capability)
	fmt.Printf("cross_uid_capability=%s\n", result.crossUIDCapability)
	fmt.Println("coverage=production_a_gate=not-tested native_pi_opencode=not-tested daemon_crash=not-tested")
	if result.suidDumpable != "" {
		fmt.Printf("fs_suid_dumpable=%s\n", result.suidDumpable)
	}
	if result.usernsEnabled {
		fmt.Println("userns_enabled=true")
	}
	if result.usernsCreated {
		fmt.Println("userns_create=passed")
	}
	if result.hostCapEff != "" {
		fmt.Printf("host_cap_eff=%s\n", result.hostCapEff)
	}
	if failure != "" {
		fmt.Printf("status=failed stage=%s", failure)
		if result.failureDetail != "" {
			fmt.Printf(" detail=%q", result.failureDetail)
		}
		fmt.Println()
		os.Exit(1)
	}
	fmt.Println("status=passed")
}
