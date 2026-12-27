//go:build windows

package tools

import (
	"io"
	"os"
)

func readRegularFileBounded(fp string, maxBytes int64, followSymlink bool) ([]byte, error) {
	if !followSymlink {
		info, err := os.Lstat(fp)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errNotRegularFile
		}
	}
	f, err := os.Open(fp)
	if err != nil {
		return nil, err
	}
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
	return nil
}
