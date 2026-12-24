package darwinproc

import (
	"bytes"
	"encoding/binary"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Births lists the processes that run, a few hundred in about a millisecond.
func Births() ([]Birth, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]Birth, 0, len(kps))
	for _, k := range kps {
		b := Birth{PID: int(k.Proc.P_pid), Start: k.Proc.P_starttime.Sec}
		if b.ID, b.Parent = uniqueIDs(b.PID); b.ID != 0 { // 0: it just ended
			out = append(out, b)
		}
	}
	return out, nil
}

// uniqueIDs are p_uniqueid and p_puniqueid of struct proc_uniqidentifierinfo
// (proc_info_private.h), which any user may read of any process.
func uniqueIDs(pid int) (id, parent uint64) {
	const procInfoCallPIDInfo, pidUniqIdentifierInfo = 2, 17
	var info struct {
		UUID          [16]byte
		ID, ParentID  uint64
		IDVersion     int32
		OrigPPIDVer   int32
		Reserve2, Re3 uint64
	}
	n, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid), pidUniqIdentifierInfo, 0, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if errno != 0 || n < 32 {
		return 0, 0
	}
	return info.ID, info.ParentID
}

// Env is the environment pid started with. macOS shows it to its owner only,
// and never that of its own programs: nil then.
func Env(pid int) [][]byte {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return nil
	}
	// The number of arguments, the program's path, NULs, then the arguments
	// and the environment, each ended by a NUL.
	args := int(binary.LittleEndian.Uint32(raw))
	_, rest, _ := bytes.Cut(raw[4:], []byte{0})
	words := bytes.Split(bytes.TrimLeft(rest, "\x00"), []byte{0})
	if args < 0 || args >= len(words) {
		return nil
	}
	var env [][]byte
	for _, w := range words[args:] {
		if len(w) > 0 {
			env = append(env, w)
		}
	}
	return env
}
