package filesystem

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

func fsError(operation string, err error) error {
	// Strip path wrappers so diagnostics cannot include a source path.
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		err = pathError.Err
	}
	return fmt.Errorf("%s: %w", operation, err)
}

func fdPath(fd int) string {
	return "/proc/self/fd/" + strconv.Itoa(fd)
}

const directoryFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func openParent(path string) (int, string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || strings.ContainsRune(path, 0) {
		return -1, "", errors.New("path must be a clean absolute Linux path")
	}
	parent, err := unix.Open("/", directoryFlags, 0)
	if err != nil {
		return -1, "", fsError("open filesystem root", err)
	}
	if path == "/" {
		return parent, ".", nil
	}
	parts := strings.Split(path[1:], "/")
	for _, component := range parts[:len(parts)-1] {
		next, err := unix.Openat(parent, component, directoryFlags, 0)
		unix.Close(parent)
		if errors.Is(err, unix.ENOENT) {
			return -1, "", nil
		}
		if err != nil {
			return -1, "", fsError("open parent directory without following symlinks", err)
		}
		parent = next
	}
	return parent, parts[len(parts)-1], nil
}

func openEntry(parent int, name string, directory bool) (int, *unix.Stat_t, error) {
	if parent < 0 {
		return -1, nil, nil
	}
	fd, err := unix.Openat(parent, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return -1, nil, nil
	}
	if err != nil {
		return -1, nil, fsError("open filesystem entry", err)
	}
	stat, err := entryStat(fd, directory)
	if err != nil {
		unix.Close(fd)
		return -1, nil, err
	}
	return fd, stat, nil
}

func entryStat(fd int, directory bool) (*unix.Stat_t, error) {
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, fsError("stat filesystem entry", err)
	}
	kind := uint32(unix.S_IFREG)
	if directory {
		kind = unix.S_IFDIR
	}
	if stat.Mode&unix.S_IFMT != kind {
		return nil, errors.New("filesystem entry has a conflicting type")
	}
	if !directory && stat.Nlink != 1 {
		return nil, errors.New("regular file must have exactly one hard link")
	}
	return &stat, nil
}

func checkEntry(parent int, name string, fd int, directory bool) (*unix.Stat_t, error) {
	stat, err := entryStat(fd, directory)
	if err != nil {
		return nil, err
	}
	var named unix.Stat_t
	if err := unix.Fstatat(parent, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, fsError("verify filesystem entry", err)
	}
	if named.Dev != stat.Dev || named.Ino != stat.Ino || (!directory && named.Nlink != 1) {
		return nil, errors.New("filesystem entry changed during reconciliation")
	}
	return &named, nil
}

func removeEntry(parent int, name string, fd int, directory bool) error {
	if _, err := checkEntry(parent, name, fd, directory); err != nil {
		return err
	}
	flags := 0
	if directory {
		flags = unix.AT_REMOVEDIR
	}
	if err := unix.Unlinkat(parent, name, flags); err != nil {
		return fsError("remove filesystem entry", err)
	}
	var stat unix.Stat_t
	err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return fsError("verify removal", err)
	}
	return errors.New("filesystem entry still exists after removal")
}

func setMetadata(parent int, name string, fd int, directory bool, m metadata) (*unix.Stat_t, error) {
	before, err := checkEntry(parent, name, fd, directory)
	if err != nil {
		return nil, err
	}
	mode := m.mode
	if mode < 0 {
		mode = int(before.Mode & 07777)
	}
	uid, gid := m.uid, m.gid
	if uid == int(before.Uid) {
		uid = -1
	}
	if gid == int(before.Gid) {
		gid = -1
	}
	if uid >= 0 || gid >= 0 {
		if err := unix.Chown(fdPath(fd), uid, gid); err != nil {
			return nil, fsError("set filesystem ownership", err)
		}
	}
	// Linux may clear special mode bits on chown. Restore the intended mode
	// even if mode was unmanaged and matched before the ownership change.
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return nil, fsError("stat filesystem entry", err)
	}
	if mode != int(stat.Mode&07777) {
		if err := unix.Chmod(fdPath(fd), uint32(mode)); err != nil {
			return nil, fsError("set filesystem mode", err)
		}
	}
	after, err := checkEntry(parent, name, fd, directory)
	if err != nil {
		return nil, err
	}
	if after.Mode&07777 != uint32(mode) || len(m.differences(after, nil)) != 0 {
		return nil, errors.New("filesystem metadata did not converge")
	}
	return after, nil
}

// Stage in a private directory on the destination filesystem so verified
// contents and final metadata are in place before the file is visible.
func replaceFile(parent int, name string, previous int, stat *unix.Stat_t, m metadata, content payload) (*unix.Stat_t, error) {
	modeManaged := m.mode >= 0
	if !modeManaged {
		m.mode = 0600
		if stat != nil {
			m.mode = int(stat.Mode & 07777)
		}
	}
	if stat != nil {
		if m.uid < 0 {
			m.uid = int(stat.Uid)
		}
		if m.gid < 0 {
			m.gid = int(stat.Gid)
		}
	}

	stageName, stage, err := stageDirectory(parent)
	if err != nil {
		return nil, err
	}
	defer discardStage(parent, stageName, stage)
	var stageStat unix.Stat_t
	if err := unix.Fstat(stage, &stageStat); err != nil {
		return nil, fsError("stat private staging directory", err)
	}
	// Override a restrictive umask while keeping the parent's setgid inheritance.
	if err := unix.Chmod(fdPath(stage), 0700|stageStat.Mode&02000); err != nil {
		return nil, fsError("set private staging directory mode", err)
	}

	const entry = "entry"
	fd, err := unix.Openat(stage, entry, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fsError("stage file", err)
	}
	defer unix.Unlinkat(stage, entry, 0)
	file := os.NewFile(uintptr(fd), entry)
	defer file.Close()
	var attributes map[string][]byte
	if previous >= 0 {
		attributes, err = readXattrs(previous)
		if err != nil {
			return nil, err
		}
		// Integrity metadata can authenticate the old bytes or inode.
		if _, signed := attributes["security.ima"]; signed {
			return nil, errors.New("cannot preserve content integrity metadata across file replacement")
		}
		if _, signed := attributes["security.evm"]; signed {
			return nil, errors.New("cannot preserve content integrity metadata across file replacement")
		}
	}
	if _, err := io.Copy(file, content.reader()); err != nil {
		return nil, fsError("write staged file", err)
	}
	match, err := content.matches(file)
	if err != nil {
		return nil, err
	}
	if !match {
		return nil, errors.New("staged file content did not converge")
	}
	// Preserve attributes while the staged file is writable. Then let the
	// kernel apply the final mode to the copied access ACL.
	capability, hasCapability := attributes[fileCapability]
	if attributes != nil {
		interim := m
		interim.mode = 0600
		if _, err := setMetadata(stage, entry, fd, false, interim); err != nil {
			return nil, err
		}
		delete(attributes, fileCapability)
		if err := preserveXattrs(fd, attributes); err != nil {
			return nil, err
		}
	}
	if _, err := setMetadata(stage, entry, fd, false, m); err != nil {
		return nil, err
	}
	for _, name := range []string{posixACL, "system.nfs4_acl", "security.selinux"} {
		if value, present := attributes[name]; present && (!modeManaged || name == "security.selinux") {
			if err := verifyXattr(fd, name, value); err != nil {
				return nil, err
			}
		}
	}
	// Content writes, chown, and chmod can affect file capabilities.
	if hasCapability {
		if err := unix.Fsetxattr(fd, fileCapability, capability, 0); err != nil {
			return nil, fsError("preserve file capabilities", err)
		}
		if err := verifyXattr(fd, fileCapability, capability); err != nil {
			return nil, err
		}
	}
	if err := file.Sync(); err != nil {
		return nil, fsError("sync staged file", err)
	}

	var flags uint
	if previous < 0 {
		flags = unix.RENAME_NOREPLACE
	} else {
		current, err := checkEntry(parent, name, previous, false)
		if err != nil {
			return nil, err
		}
		if current.Ctim != stat.Ctim || current.Mode != stat.Mode || current.Uid != stat.Uid || current.Gid != stat.Gid {
			return nil, errors.New("destination metadata changed while staging the file")
		}
	}
	if err := unix.Renameat2(stage, entry, parent, name, flags); err != nil {
		return nil, fsError("publish file", err)
	}
	return checkEntry(parent, name, fd, false)
}

func makeDirectory(parent int, name string, m metadata) (*unix.Stat_t, error) {
	if m.mode < 0 {
		m.mode = 0700
	}
	stageName, fd, err := stageDirectory(parent)
	if err != nil {
		return nil, err
	}
	defer discardStage(parent, stageName, fd)
	if _, err := setMetadata(parent, stageName, fd, true, m); err != nil {
		return nil, err
	}
	// A same-parent rename also works for directories whose final mode
	// does not allow writing the directory itself.
	if err := unix.Renameat2(parent, stageName, parent, name, unix.RENAME_NOREPLACE); err != nil {
		return nil, fsError("publish directory", err)
	}
	return checkEntry(parent, name, fd, true)
}

func stageDirectory(parent int) (string, int, error) {
	temp, err := os.MkdirTemp(fdPath(parent), ".dsclinux-")
	if err != nil {
		return "", -1, fsError("create staging directory", err)
	}
	name := filepath.Base(temp)
	fd, err := unix.Openat(parent, name, directoryFlags, 0)
	if err != nil {
		unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
		return "", -1, fsError("open staging directory", err)
	}
	return name, fd, nil
}

func discardStage(parent int, name string, fd int) {
	defer unix.Close(fd)
	if _, err := checkEntry(parent, name, fd, true); err == nil {
		unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
	}
}
