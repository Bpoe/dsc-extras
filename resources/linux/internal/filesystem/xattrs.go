package filesystem

import (
	"bytes"
	"errors"
	"maps"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// Linux caps both an attribute value and the list of attribute names at 64 KiB.
const maxXattrBytes = 64 << 10

const (
	posixACL       = "system.posix_acl_access"
	fileCapability = "security.capability"
)

func attributeNames(path string) ([]string, error) {
	var list [maxXattrBytes]byte
	n, err := unix.Listxattr(path, list[:])
	if errors.Is(err, unix.EOPNOTSUPP) {
		return nil, nil
	}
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
		posixACL: false, "system.nfs4_acl": false,
		"security.selinux": false, fileCapability: false,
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
	// Install the access ACL after other attributes. It can make the inode
	// read-only to the caller, including for subsequent user.* writes.
	names := slices.Sorted(maps.Keys(want))
	if i := slices.Index(names, posixACL); i >= 0 {
		names = append(slices.Delete(names, i, i+1), posixACL)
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

func verifyXattr(fd int, name string, want []byte) error {
	var value [maxXattrBytes]byte
	n, err := unix.Fgetxattr(fd, name, value[:])
	if err != nil {
		return fsError("verify staged file attribute", err)
	}
	if !bytes.Equal(value[:n], want) {
		return errors.New("staged file attribute differs from destination attribute")
	}
	return nil
}
