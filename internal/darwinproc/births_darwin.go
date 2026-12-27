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
		if b.lineage(); b.ID != 0 { // 0: it just ended
			out = append(out, b)
		}
	}
	return out, nil
}

// lineage fills in what struct proc_uniqidentifierinfo (proc_info_private.h)
// says of b.PID, which any user may read of any process.
func (b *Birth) lineage() {
	const pidUniqIdentifierInfo = 17
	var info struct {
		UUID                   [16]byte
		ID, Parent             uint64
		Version, ParentVersion int32 // p_idversion and p_orig_ppidversion
		Reserve2, Reserve3     uint64
	}
	if n, ok := pidInfo(b.PID, pidUniqIdentifierInfo, unsafe.Pointer(&info), unsafe.Sizeof(info)); ok && n >= 32 {
		b.ID, b.Parent, b.Version, b.ParentVersion = info.ID, info.Parent, info.Version, info.ParentVersion
	}
}

// Path is the program pid runs, whoever's it is, "" when it has ended.
func Path(pid int) string {
	const pidPathInfo = 11
	var buf [4 * 1024]byte // PROC_PIDPATHINFO_MAXSIZE
	if _, ok := pidInfo(pid, pidPathInfo, unsafe.Pointer(&buf), unsafe.Sizeof(buf)); !ok {
		return ""
	}
	path, _, _ := bytes.Cut(buf[:], []byte{0})
	return string(path)
}

// pidInfo is proc_pidinfo of libproc, which Takt has no cgo for.
func pidInfo(pid, flavor int, into unsafe.Pointer, size uintptr) (n int, ok bool) {
	const procInfoCallPIDInfo = 2
	r, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, procInfoCallPIDInfo, uintptr(pid), uintptr(flavor), 0, uintptr(into), size)
	return int(r), errno == 0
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
