package filesystem

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Linux caps both an attribute value and the list of attribute names at 64 KiB.
const maxXattrBytes = 64 << 10

var errXattrVisibility = errors.New("cannot verify visibility of privileged file attributes")

// Linux can omit trusted.* names from listxattr without reporting an error.
// Prove visibility on the private staged inode, without touching the original.
func requireXattrVisibility(fd int) error {
	const probe = "trusted.dsclinux-visibility"
	if err := unix.Fsetxattr(fd, probe, nil, unix.XATTR_CREATE); err != nil {
		return fmt.Errorf("%w: %w", errXattrVisibility, err)
	}
	names, err := attributeNames(fdPath(fd))
	if err != nil {
		return err
	}
	if err := unix.Fremovexattr(fd, probe); err != nil {
		return fsError("remove staged attribute probe", err)
	}
	if !slices.Contains(names, probe) {
		return errXattrVisibility
	}
	return nil
}

func attributeNames(path string) ([]string, error) {
	var list [maxXattrBytes]byte
	n, err := unix.Listxattr(path, list[:])
	if err != nil {
		return nil, fsError("list file attributes", err)
	}
	if n == 0 {
		return nil, nil
	}
	if list[n-1] != 0 {
		return nil, errors.New("invalid file attribute list")
	}
	return strings.Split(string(list[:n-1]), "\x00"), nil
}

func readXattrs(fd int) (map[string][]byte, error) {
	path := fdPath(fd)
	names, err := attributeNames(path)
	if err != nil {
		return nil, err
	}
	// Probe well-known security attributes explicitly as some filesystems or
	// policies may omit them from listxattr.
	requested := map[string]bool{
		"system.posix_acl_access": false, "system.nfs4_acl": false,
		"security.selinux": false, "security.capability": false,
		"security.ima": false, "security.evm": false,
	}
	for _, name := range names {
		requested[name] = true
	}
	var value [maxXattrBytes]byte
	attrs := make(map[string][]byte)
	for name, listed := range requested {
		n, err := unix.Getxattr(path, name, value[:])
		if !listed && (errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP)) {
			continue
		}
		if err != nil {
			return nil, fsError("read file attribute", err)
		}
		attrs[name] = bytes.Clone(value[:n])
	}
	return attrs, nil
}

func preserveXattrs(fd int, want map[string][]byte) error {
	have, err := readXattrs(fd)
	if err != nil {
		return err
	}
	for name := range have {
		if _, keep := want[name]; !keep {
			if err := unix.Fremovexattr(fd, name); err != nil {
				return fsError("remove inherited file attribute", err)
			}
		}
	}
	// Restore capabilities after the writes and changes to ownership, mode, or
	// other attributes. Those operations may clear them.
	names := slices.Sorted(maps.Keys(want))
	if i := slices.Index(names, "security.capability"); i >= 0 {
		names = append(slices.Delete(names, i, i+1), "security.capability")
	}
	for _, name := range names {
		if actual, ok := have[name]; ok && bytes.Equal(actual, want[name]) {
			continue
		}
		if err := unix.Fsetxattr(fd, name, want[name], 0); err != nil {
			return fsError("preserve file attribute", err)
		}
	}
	actual, err := readXattrs(fd)
	if err != nil {
		return err
	}
	if !maps.EqualFunc(want, actual, bytes.Equal) {
		return errors.New("staged file attributes differ from destination attributes")
	}
	return nil
}
