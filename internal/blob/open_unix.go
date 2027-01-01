//go:build unix

package blob

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// openRegularFileAt walks each relative path component strictly with O_NOFOLLOW
// so neither intermediate directory symlinks nor final-component symlinks can be
// followed under concurrent swaps (closing the Lstat-then-Open TOCTOU window).
// O_NONBLOCK prevents FIFOs from blocking open before f.Stat checks mode.
// Intermediate directories omit O_DIRECTORY so O_NOFOLLOW is enforced strictly
// even on kernels/runtimes (such as gVisor) where O_DIRECTORY|O_NOFOLLOW can
// follow a symlinked directory, and Fstat verifies each intermediate fd is a dir.
func openRegularFileAt(dataDir, rel string) (*os.File, os.FileInfo, error) {
	dirFD, err := syscall.Open(dataDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, &os.PathError{Op: "open", Path: dataDir, Err: err}
	}

	parts := strings.Split(filepath.ToSlash(rel), "/")
	filtered := parts[:0]
	for _, p := range parts {
		if p != "" && p != "." {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		_ = syscall.Close(dirFD)
		return nil, nil, errors.New("invalid blob filename")
	}

	for _, dirComp := range filtered[:len(filtered)-1] {
		nextFD, err := syscall.Openat(dirFD, dirComp, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		_ = syscall.Close(dirFD)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) {
				return nil, nil, errors.New("blob path contains symlink")
			}
			return nil, nil, &os.PathError{Op: "openat", Path: rel, Err: err}
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(nextFD, &st); err != nil {
			_ = syscall.Close(nextFD)
			return nil, nil, &os.PathError{Op: "fstat", Path: rel, Err: err}
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			_ = syscall.Close(nextFD)
			return nil, nil, &os.PathError{Op: "openat", Path: rel, Err: syscall.ENOTDIR}
		}
		dirFD = nextFD
	}

	base := filtered[len(filtered)-1]
	fd, err := syscall.Openat(dirFD, base, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	_ = syscall.Close(dirFD)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, errors.New("blob path contains symlink")
		}
		return nil, nil, &os.PathError{Op: "openat", Path: rel, Err: err}
	}

	f := os.NewFile(uintptr(fd), rel)
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errors.New("blob is not a regular file")
	}
	return f, info, nil
}
