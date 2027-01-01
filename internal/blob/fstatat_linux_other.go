//go:build linux && !(amd64 || arm64 || mips64 || mips64le || ppc64 || ppc64le || riscv64 || s390x)

package blob

import (
	"errors"
	"os"
	"syscall"
)

func checkTargetRegularAt(dirFD int, base, rel, op string) error {
	fd, openErr := syscall.Openat(dirFD, base, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, syscall.ELOOP) {
			return errors.New("blob path contains symlink")
		}
		if errors.Is(openErr, os.ErrNotExist) {
			return nil
		}
		if errors.Is(openErr, syscall.ENXIO) {
			return errors.New("blob is not a regular file")
		}
		if errors.Is(openErr, syscall.EACCES) {
			return nil
		}
		return &os.PathError{Op: "openat", Path: rel, Err: openErr}
	}
	var st syscall.Stat_t
	statErr := syscall.Fstat(fd, &st)
	_ = syscall.Close(fd)
	if statErr != nil {
		return &os.PathError{Op: "fstat", Path: rel, Err: statErr}
	}
	if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
		return &os.PathError{Op: op, Path: rel, Err: syscall.EISDIR}
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
		return errors.New("blob is not a regular file")
	}
	return nil
}
