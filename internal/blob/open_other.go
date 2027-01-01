//go:build !unix

package blob

import (
	"errors"
	"os"
)

func openRegularFileAt(dataDir, rel string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()

	if err := checkNoSymlinkComponents(root, rel); err != nil {
		return nil, nil, err
	}
	linfo, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return nil, nil, errors.New("blob path contains symlink")
	}
	if !linfo.Mode().IsRegular() {
		return nil, nil, errors.New("blob is not a regular file")
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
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
