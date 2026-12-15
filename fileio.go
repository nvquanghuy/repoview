package main

import (
	"errors"
	"io"
	"os"
)

// errNotRegular: the path names a FIFO, socket, device or directory.
var errNotRegular = errors.New("not a regular file")

// openRegular opens path for reading only if it is a regular file. Files in
// the served folder are untrusted: a FIFO blocks the reader forever (and
// enough stuck requests exhaust the process's threads), and a symlink to
// /dev/zero reports size 0 and never ends. The file is opened without
// blocking (openNonBlock) and checked on the open descriptor, so a FIFO
// swapped in after a Stat can't block us either.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|openNonBlock, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, nil, errNotRegular
	}
	return f, info, nil
}

// readRegular reads a regular file of at most max bytes (a file that grew
// past its size since it was checked is cut off, not read without bound).
func readRegular(path string, max int64) ([]byte, error) {
	f, _, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, max))
}

// isRegularFile reports whether path (following symlinks) is a regular file.
func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
