//go:build !windows

package tools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func readRegularFileBounded(fp string, maxBytes int64, followSymlink bool) ([]byte, error) {
	flags := syscall.O_RDONLY | syscall.O_NONBLOCK
	if !followSymlink {
		flags |= syscall.O_NOFOLLOW
	}
	fd, err := syscall.Open(fp, flags, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), fp)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errNotRegularFile
	}
	if info.Size() > maxBytes {
		return nil, errFileTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errFileTooLarge
	}
	return data, nil
}

func defaultVFSControlSockets() []vfsDaemonSocket {
	uid := os.Geteuid()
	xdg := os.Getenv("XDG_RUNTIME_DIR")
	sockFor := func(envVar, name string, searchFieldNum int) vfsDaemonSocket {
		if dir := os.Getenv(envVar); dir != "" {
			return vfsDaemonSocket{
				path:           filepath.Join(dir, "control.sock"),
				searchFieldNum: searchFieldNum,
			}
		}
		if xdg != "" {
			return vfsDaemonSocket{
				path:           filepath.Join(xdg, name, "control.sock"),
				searchFieldNum: searchFieldNum,
			}
		}
		return vfsDaemonSocket{
			path:           filepath.Join("/tmp", fmt.Sprintf("%s-%d", name, uid), "control.sock"),
			searchFieldNum: searchFieldNum,
		}
	}
	return []vfsDaemonSocket{
		sockFor("QUAYFS_RUNTIME_DIR", "quayfs", 16),
		sockFor("OKFS_RUNTIME_DIR", "okfs", 17),
	}
}
