package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"unsafe"

	"golang.org/x/sys/unix"
)

// This file holds every kernel call of the caller lookup. The structures are
// private to macOS, so each reader fails instead of guessing.

const (
	procInfoCallPIDInfo = 2 // PROC_INFO_CALL_PIDINFO

	// proc_info flavors, and the size of the structure each one fills.
	pidVnodePathInfo     = 9 // current directory
	pidVnodePathInfoSize = 2352
	pidPathInfo          = 11 // executable path
	pidPathInfoSize      = 4096
	pidUniqInfo          = 17 // pidversion of the process and of its parent
	pidUniqInfoSize      = 56

	solLocal       = 0 // SOL_LOCAL
	localPeerToken = 6 // LOCAL_PEERTOKEN

	noTTY = int32(-1) // e_tdev of a process without a controlling terminal
)

var errProcessGone = errors.New("process is gone")

// proc is what the kernel says about one process.
type proc struct {
	pid, ppid, sid int
	tty            int32
	startUS        int64
	comm           string
	path           string // executable; as given to exec when it was deleted since
	version        uint32 // pidversion: changes on every fork and exec
	bornOf         uint32 // pidversion of the original parent; survives reparenting
}

func pidInfo(pid, flavor, size int) ([]byte, error) {
	b := make([]byte, size)
	//nolint:staticcheck // SA1019: x/sys has no wrapper for proc_info, and calling libSystem would need cgo
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid), uintptr(flavor), 0,
		uintptr(unsafe.Pointer(&b[0])), uintptr(size))
	if errno != 0 {
		return nil, errno
	}
	if flavor != pidPathInfo && int(n) != size { // the path flavor always reports 0
		return nil, fmt.Errorf("proc_info flavor %d: got %d bytes, want %d", flavor, n, size)
	}
	return b, nil
}

// readProc fails for a zombie too: it cannot be identified any more.
func readProc(pid int) (proc, error) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return proc{}, errProcessGone
	}
	uniq, err := pidInfo(pid, pidUniqInfo, pidUniqInfoSize)
	if err != nil {
		return proc{}, errProcessGone
	}
	p := proc{
		pid:     pid,
		ppid:    int(k.Eproc.Ppid),
		tty:     k.Eproc.Tdev,
		startUS: k.Proc.P_starttime.Sec*1e6 + int64(k.Proc.P_starttime.Usec),
		comm:    unix.ByteSliceToString(k.Proc.P_comm[:]),
		version: binary.LittleEndian.Uint32(uniq[32:]),
		bornOf:  binary.LittleEndian.Uint32(uniq[36:]),
	}
	if sid, err := unix.Getsid(pid); err == nil {
		p.sid = sid
	}
	if b, err := pidInfo(pid, pidPathInfo, pidPathInfoSize); err == nil {
		p.path = unix.ByteSliceToString(b)
	}
	if p.path == "" { // deleted while running, e.g. by a tool that updated itself
		p.path, _ = procArgs(pid)
	}
	return p, nil
}

// cwdOf returns the current directory of a process, or "".
func cwdOf(pid int) string {
	b, err := pidInfo(pid, pidVnodePathInfo, pidVnodePathInfoSize)
	if err != nil {
		return ""
	}
	return unix.ByteSliceToString(b[152:1176]) // the path after the first vnode_info
}

// procArgs returns the path given to exec and the arguments. The arguments can
// hold secrets: never log, return or print them. The environment, which follows
// them, is not split off.
//
// An empty argv[0] cannot be told from the padding before it and is dropped with
// it: the arguments then shift down by one, the first environment entry becomes
// the last of them, and the script may be missed.
func procArgs(pid int) (execPath string, argv []string) {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(b) < 5 {
		return "", nil
	}
	argc := binary.LittleEndian.Uint32(b)
	path, rest, ok := bytes.Cut(b[4:], []byte{0})
	if !ok {
		return "", nil
	}
	rest = bytes.TrimLeft(rest, "\x00") // padding
	for ; argc > 0; argc-- {
		arg, after, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			break
		}
		argv = append(argv, string(arg))
		rest = after
	}
	return string(path), argv
}

// peerToken is the audit token of a socket peer:
// auid euid egid ruid rgid pid asid pidversion.
type peerToken [8]uint32

func (t peerToken) pid() int        { return int(t[5]) }
func (t peerToken) version() uint32 { return t[7] }

func readPeerToken(conn *net.UnixConn) (peerToken, error) {
	var token peerToken
	raw, err := conn.SyscallConn()
	if err != nil {
		return token, fmt.Errorf("peer token: %w", err)
	}
	size := uint32(unsafe.Sizeof(token))
	var errno unix.Errno
	err = raw.Control(func(fd uintptr) {
		//nolint:staticcheck // SA1019: x/sys has no wrapper that returns this option, and calling libSystem would need cgo
		_, _, errno = unix.Syscall6(unix.SYS_GETSOCKOPT, fd, solLocal, localPeerToken,
			uintptr(unsafe.Pointer(&token)), uintptr(unsafe.Pointer(&size)), 0)
	})
	if err != nil {
		return token, fmt.Errorf("peer token: %w", err)
	}
	if errno != 0 {
		return token, fmt.Errorf("peer token: %w", errno)
	}
	return token, nil
}
