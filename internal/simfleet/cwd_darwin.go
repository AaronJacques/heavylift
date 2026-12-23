package simfleet

import (
	"bytes"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// workingDir is the folder a process of this user is in, "" when the kernel
// won't say: proc_pidinfo(PROC_PIDVNODEPATHINFO), through the system call
// libproc wraps (sys/proc_info.h).
func workingDir(pid int) string {
	const callPIDInfo, vnodePathInfo = 2, 9
	const pathAt, pathMax, size = 152, 1024, 2 * (152 + 1024) // of struct proc_vnodepathinfo
	var info [size]byte
	n, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, callPIDInfo, uintptr(pid), vnodePathInfo, 0, uintptr(unsafe.Pointer(&info)), size)
	if errno != 0 || n != size {
		return ""
	}
	path, _, _ := bytes.Cut(info[pathAt:pathAt+pathMax], []byte{0})
	return string(path)
}
