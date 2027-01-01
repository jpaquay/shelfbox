//go:build linux

package blob

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func splitRelComponents(rel string) ([]string, error) {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	filtered := parts[:0]
	for _, p := range parts {
		if p != "" && p != "." {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		return nil, errors.New("invalid blob filename")
	}
	return filtered, nil
}

// openDirNoFollowAt opens dataDir/dirParts strictly component-by-component with O_NOFOLLOW
// and verifies each descriptor is a directory via Fstat.
func openDirNoFollowAt(dataDir string, dirParts []string) (int, error) {
	dirFD, err := syscall.Open(dataDir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: dataDir, Err: err}
	}
	for _, dirComp := range dirParts {
		nextFD, err := syscall.Openat(dirFD, dirComp, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		_ = syscall.Close(dirFD)
		if err != nil {
			if errors.Is(err, syscall.ELOOP) {
				return -1, errors.New("blob path contains symlink")
			}
			return -1, &os.PathError{Op: "openat", Path: dirComp, Err: err}
		}
		var st syscall.Stat_t
		if err := syscall.Fstat(nextFD, &st); err != nil {
			_ = syscall.Close(nextFD)
			return -1, &os.PathError{Op: "fstat", Path: dirComp, Err: err}
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
			_ = syscall.Close(nextFD)
			return -1, &os.PathError{Op: "openat", Path: dirComp, Err: syscall.ENOTDIR}
		}
		dirFD = nextFD
	}
	return dirFD, nil
}

// putFileAtomicAt writes data to a temporary file inside the pinned directory FD
// (verified symlink-free via openDirNoFollowAt) and atomically renames it into place.
func putFileAtomicAt(ctx context.Context, dataDir, rel string, data []byte) error {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	if err := checkNoSymlinkComponents(root, rel); err != nil {
		_ = root.Close()
		return err
	}
	dir := filepath.Dir(rel)
	if err := root.MkdirAll(dir, 0o755); err != nil {
		_ = root.Close()
		return err
	}
	_ = root.Close()

	if err := checkContext(ctx); err != nil {
		return err
	}
	parts, err := splitRelComponents(rel)
	if err != nil {
		return err
	}
	dirFD, err := openDirNoFollowAt(dataDir, parts[:len(parts)-1])
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(dirFD) }()

	base := parts[len(parts)-1]
	// Reject existing symlink or non-regular target at the final component before replacing.
	if probeFD, pErr := syscall.Openat(dirFD, base, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0); pErr == nil {
		var st syscall.Stat_t
		statErr := syscall.Fstat(probeFD, &st)
		_ = syscall.Close(probeFD)
		if statErr != nil {
			return &os.PathError{Op: "fstat", Path: rel, Err: statErr}
		}
		if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
			return &os.PathError{Op: "rename", Path: rel, Err: syscall.EISDIR}
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
			return errors.New("blob is not a regular file")
		}
	} else if errors.Is(pErr, syscall.ELOOP) {
		return errors.New("blob path contains symlink")
	} else if errors.Is(pErr, syscall.ENXIO) {
		return errors.New("blob is not a regular file")
	}

	suffix, err := randomTempSuffix()
	if err != nil {
		return err
	}
	tmpBase := "." + base + ".tmp-" + suffix
	tmpFD, err := syscall.Openat(dirFD, tmpBase, syscall.O_CREAT|syscall.O_EXCL|syscall.O_WRONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o644)
	if err != nil {
		return &os.PathError{Op: "openat", Path: rel, Err: err}
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = syscall.Unlinkat(dirFD, tmpBase)
		}
	}()
	tmpFile := os.NewFile(uintptr(tmpFD), tmpBase)
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0o644); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := checkContext(ctx); err != nil {
		return err
	}
	if err := syscall.Renameat(dirFD, tmpBase, dirFD, base); err != nil {
		return &os.PathError{Op: "renameat", Path: rel, Err: err}
	}
	cleanup = false
	return nil
}

// removeRegularFileAt removes rel inside a pinned symlink-free parent directory FD
// so concurrent intermediate directory symlink swaps can never delete files outside the intended directory.
func removeRegularFileAt(dataDir, rel string) error {
	parts, err := splitRelComponents(rel)
	if err != nil {
		return err
	}
	dirFD, err := openDirNoFollowAt(dataDir, parts[:len(parts)-1])
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer func() { _ = syscall.Close(dirFD) }()

	base := parts[len(parts)-1]
	fd, openErr := syscall.Openat(dirFD, base, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if openErr != nil {
		if errors.Is(openErr, syscall.ELOOP) {
			return errors.New("blob path contains symlink")
		}
		if errors.Is(openErr, os.ErrNotExist) {
			return nil
		}
		if !errors.Is(openErr, syscall.EACCES) {
			return &os.PathError{Op: "openat", Path: rel, Err: openErr}
		}
	} else {
		var st syscall.Stat_t
		statErr := syscall.Fstat(fd, &st)
		_ = syscall.Close(fd)
		if statErr != nil {
			return &os.PathError{Op: "fstat", Path: rel, Err: statErr}
		}
		if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
			return &os.PathError{Op: "unlinkat", Path: rel, Err: syscall.EISDIR}
		}
		if st.Mode&syscall.S_IFMT != syscall.S_IFREG {
			return errors.New("blob is not a regular file")
		}
	}

	if err := syscall.Unlinkat(dirFD, base); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return &os.PathError{Op: "unlinkat", Path: rel, Err: err}
	}
	return nil
}
