//go:build linux

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// Android allows traversing directories such as /data without listing them.
// O_PATH directory handles need search permission only; Go 1.24 OpenRoot uses
// readable directory handles. Keep each traversal relative to a pinned FD and
// reject symlink changes after the physical boundary check in openArtifact.
func openArtifactFile(base, rel string) (*os.File, error) {
	if _, ok := artifactWithin(base, filepath.Join(base, rel)); !ok || filepath.IsAbs(rel) {
		return nil, errArtifactForbidden
	}
	fd, err := unix.Open(base, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: base, Err: err}
	}
	defer func() { _ = unix.Close(fd) }()
	parts := strings.Split(filepath.Clean(rel), string(filepath.Separator))
	for i, part := range parts {
		if part == ".." {
			return nil, errArtifactForbidden
		}
		flags := unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if i == len(parts)-1 {
			flags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
		}
		next, err := unix.Openat(fd, part, flags, 0)
		if err != nil {
			if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
				return nil, errArtifactForbidden
			}
			return nil, &os.PathError{Op: "openat", Path: filepath.Join(base, rel), Err: err}
		}
		if i == len(parts)-1 {
			f := os.NewFile(uintptr(next), filepath.Join(base, rel))
			info, err := f.Stat()
			if err != nil || !info.Mode().IsRegular() {
				_ = f.Close()
				if err != nil {
					return nil, err
				}
				return nil, errArtifactPath
			}
			return f, nil
		}
		_ = unix.Close(fd)
		fd = next
	}
	return nil, errArtifactPath
}
