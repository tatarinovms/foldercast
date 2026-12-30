//go:build linux

package config

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const linuxOPath = 0x200000

// Walk from root without following links. Writable ancestors are trusted only
// if owned by root/the service UID, with sticky protection (e.g. /tmp). The
// final directory must be service-owned and private to trusted writers.
func openSettingsFile(path string) (settingsFile, error) {
	dirPath, base := filepath.Dir(path), filepath.Base(path)
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid())
	dirs := strings.Split(strings.TrimPrefix(dirPath, "/"), "/")
	for i := 0; ; i++ {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil || st.Uid != 0 && st.Uid != uid || st.Mode&0022 != 0 && st.Mode&syscall.S_ISVTX == 0 {
			syscall.Close(fd)
			return nil, ErrSettingsStorage
		}
		if i == len(dirs) || dirs[i] == "" {
			if st.Uid != uid || st.Mode&0300 != 0300 || st.Mode&0022 != 0 {
				syscall.Close(fd)
				return nil, ErrSettingsStorage
			}
			break
		}
		next, err := syscall.Openat(fd, dirs[i], syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		syscall.Close(fd)
		if err != nil {
			return nil, err
		}
		fd = next
	}
	return &linuxSettingsFile{dir: os.NewFile(uintptr(fd), "settings-directory"), base: base}, nil
}

type linuxSettingsFile struct {
	dir  *os.File
	base string
}

func (f *linuxSettingsFile) Close() { _ = f.dir.Close() }

func procFD(fd uintptr) string { return "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10) }

func (f *linuxSettingsFile) read() ([]byte, os.FileInfo, error) {
	fd, err := syscall.Openat(int(f.dir.Fd()), f.base, linuxOPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	defer syscall.Close(fd)
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil || st.Mode&syscall.S_IFMT != syscall.S_IFREG || st.Nlink != 1 ||
		st.Uid != uint32(os.Geteuid()) || st.Mode&0600 != 0600 || st.Mode&07022 != 0 || st.Size > settingsFileLimit {
		return nil, nil, ErrSettingsStorage
	}
	path := procFD(uintptr(fd))
	// Atomic replacement would discard ACLs and other extended attributes.
	if n, err := syscall.Listxattr(path, nil); err != nil || n != 0 {
		return nil, nil, ErrSettingsStorage
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0) // also rejects a frozen/readonly file
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, settingsFileLimit+1))
	if err != nil || len(data) > settingsFileLimit {
		return nil, nil, ErrSettingsStorage
	}
	return data, info, nil
}

func (f *linuxSettingsFile) replace(path string, old, updated []byte, expected os.FileInfo) (os.FileInfo, error) {
	// Check the pathname again (not just the descriptor) before staging a write.
	check := func() (os.FileInfo, error) {
		current, err := openSettingsFile(path)
		if err != nil {
			return nil, err
		}
		defer current.Close()
		a, errA := f.dir.Stat()
		b, errB := current.(*linuxSettingsFile).dir.Stat()
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			return nil, ErrSettingsStorage
		}
		data, info, err := current.read()
		if err != nil || !os.SameFile(info, expected) || !bytes.Equal(data, old) {
			return nil, ErrSettingsStorage
		}
		return info, nil
	}
	original, err := check()
	if err != nil {
		return nil, err
	}
	dir := int(f.dir.Fd())
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	name := ".foldercast-settings-" + hex.EncodeToString(random[:])
	fd, err := syscall.Openat(dir, name, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	defer syscall.Unlinkat(dir, name)
	tmp := os.NewFile(uintptr(fd), name)
	defer tmp.Close()
	if n, err := syscall.Listxattr(procFD(tmp.Fd()), nil); err != nil || n != 0 {
		return nil, ErrSettingsStorage
	}
	before := original.Sys().(*syscall.Stat_t)
	if err := tmp.Chown(int(before.Uid), int(before.Gid)); err != nil {
		return nil, err
	}
	if _, err := tmp.Write(updated); err != nil {
		return nil, err
	}
	if err := tmp.Chmod(original.Mode().Perm()); err != nil {
		return nil, err
	}
	info, err := tmp.Stat()
	if err != nil {
		return nil, err
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	last, err := check()
	if err != nil || last.Mode() != original.Mode() || last.Sys().(*syscall.Stat_t).Gid != before.Gid {
		return nil, ErrSettingsStorage
	}
	if err := f.dir.Sync(); err != nil {
		return nil, err
	}
	if err := syscall.Renameat(dir, name, dir, f.base); err != nil {
		return nil, err
	}
	// Rename has committed; a directory fsync failure cannot truthfully be
	// reported as an untouched file. Attempt to make the rename crash-durable.
	_ = f.dir.Sync()
	return info, nil
}
