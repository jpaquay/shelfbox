//go:build linux && (amd64 || arm64 || mips64 || mips64le || ppc64 || ppc64le || riscv64 || s390x)

package blob

import (
	"errors"
	"os"
	"syscall"
	"unsafe"
)

const atSymlinkNoFollow = 0x100

// fstatAtNoFollow inspects name relative to dirFD without opening it or following symlinks,
// so mode 0000 FIFOs, sockets, and devices cannot bypass regular-file guards via EACCES.
func fstatAtNoFollow(dirFD int, name string, st *syscall.Stat_t) error {
	p, err := syscall.BytePtrFromString(name)
	if err != nil {
		return err
	}
	_, _, errno := syscall.Syscall6(
		sysFstatat,
		uintptr(dirFD),
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(st)),
		atSymlinkNoFollow,
		0,
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func checkTargetRegularAt(dirFD int, base, rel, op string) error {
	var st syscall.Stat_t
	err := fstatAtNoFollow(dirFD, base, &st)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &os.PathError{Op: "fstatat", Path: rel, Err: err}
	}
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFLNK:
		return errors.New("blob path contains symlink")
	case syscall.S_IFDIR:
		return &os.PathError{Op: op, Path: rel, Err: syscall.EISDIR}
	case syscall.S_IFREG:
		return nil
	default:
		return errors.New("blob is not a regular file")
	}
}
