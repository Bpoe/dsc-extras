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

func readXattrs(fd int) (map[string][]byte, error) {
	path := fdPath(fd)
	var buf [maxXattrBytes]byte
	n, err := unix.Listxattr(path, buf[:])
	if err != nil && !errors.Is(err, unix.EOPNOTSUPP) {
		return nil, fsError("list file attributes", err)
	}
	// Read known security attributes even if they are omitted from the list.
	requested := map[string]bool{
		posixACL: false, "security.selinux": false, fileCapability: false,
		"security.ima": false, "security.evm": false,
	}
	if n > 0 {
		for name := range strings.SplitSeq(string(buf[:n-1]), "\x00") {
			requested[name] = true
		}
	}
	attrs := make(map[string][]byte)
	for name, listed := range requested {
		n, err := unix.Getxattr(path, name, buf[:])
		if !listed && (errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP)) {
			continue
		}
		if err != nil {
			return nil, fsError("read file attribute", err)
		}
		attrs[name] = bytes.Clone(buf[:n])
	}
	return attrs, nil
}

func preserveXattrs(fd int, original map[string][]byte) error {
	// Capabilities are handled after chmod and chown.
	want := original
	if _, present := original[fileCapability]; present {
		want = maps.Clone(original)
		delete(want, fileCapability)
	}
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

// A nil value means the attribute must be absent.
func verifyXattr(fd int, name string, want []byte) error {
	var value [maxXattrBytes]byte
	n, err := unix.Fgetxattr(fd, name, value[:])
	if want == nil && (errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP)) {
		return nil
	}
	if err != nil {
		return fsError("verify staged file attribute", err)
	}
	if want == nil || !bytes.Equal(value[:n], want) {
		return errors.New("staged file attribute differs from destination attribute")
	}
	return nil
}
