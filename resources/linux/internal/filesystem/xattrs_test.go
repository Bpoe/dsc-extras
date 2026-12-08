package filesystem

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

const aclAccess = "system.posix_acl_access"

func fixtureACL() []byte {
	// An extended ACL with a read-only named user, a write-only owning
	// group, and a read-only mask. The mode looks like 0640, but the owning
	// group has no effective access.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{1, 6, ^uint32(0)}, {2, 4, uint32(os.Geteuid() + 1)},
		{4, 2, ^uint32(0)}, {16, 4, ^uint32(0)}, {32, 0, ^uint32(0)},
	} {
		acl = binary.LittleEndian.AppendUint16(acl, entry.tag)
		acl = binary.LittleEndian.AppendUint16(acl, entry.perm)
		acl = binary.LittleEndian.AppendUint32(acl, entry.id)
	}
	return acl
}

func TestReplacementPreservesACLAndXattrs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	setTestAttr(t, path, "user.binary", []byte{0, 255, 13, 10})
	setTestAttr(t, path, "user.empty", nil)
	// Namespace-restricted test runners may be unable to encode the named
	// user ID. In the capable container the real extended ACL is mandatory.
	aclErr := unix.Setxattr(path, aclAccess, fixtureACL(), 0)
	if aclErr != nil && (os.Getenv("DSCLINUX_REQUIRE_XATTRS") == "1" ||
		(!errors.Is(aclErr, unix.EINVAL) && !errors.Is(aclErr, unix.EOPNOTSUPP))) {
		t.Fatal(aclErr)
	}
	trustedErr := unix.Setxattr(path, "trusted.dsclinux-test", []byte("privileged"), 0)
	if trustedErr == nil {
		// VFS capability revision 2, effective flag, CAP_NET_BIND_SERVICE.
		capability := make([]byte, 20)
		binary.LittleEndian.PutUint32(capability, 0x02000001)
		binary.LittleEndian.PutUint32(capability[4:], 1<<unix.CAP_NET_BIND_SERVICE)
		setTestAttr(t, path, "security.capability", capability)
	} else if os.Getenv("DSCLINUX_REQUIRE_XATTRS") == "1" {
		t.Fatal(trustedErr)
	}
	before := statFile(t, path)
	want := testXattrs(t, path)
	for name, expected := range map[string]bool{
		"user.binary": true, "user.empty": true, aclAccess: aclErr == nil,
		"trusted.dsclinux-test": trustedErr == nil, "security.capability": trustedErr == nil,
	} {
		if _, present := want[name]; present != expected {
			t.Fatalf("unexpected fixture attribute visibility for %s", name)
		}
	}
	desired := Desired{Path: path, Content: ptr(Content("updated"))}
	_, _, err := Reconcile("set", false, desired)
	if trustedErr != nil {
		if !errors.Is(err, errXattrVisibility) {
			t.Fatalf("expected rejection when privileged attributes could be hidden: %v", err)
		}
		assertOriginal(t, path, before, want)
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, statFile(t, path)) {
		t.Fatal("content change did not replace the inode")
	}
	assertBytes(t, path, []byte("updated"))
	if got := testXattrs(t, path); !maps.EqualFunc(want, got, bytes.Equal) {
		t.Fatal("replacement did not preserve ACL and extended attributes")
	}
}

func TestReplacementRejectsHiddenTrustedAttribute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	requireTrustedTestAttr(t, path)
	before := statFile(t, path)
	want := testXattrs(t, path)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestReplacementWithoutTrustedVisibilityProcess$")
	child.Env = append(os.Environ(), "DSCLINUX_TEST_HIDDEN_ATTR_FILE="+path)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("restricted replacement test: %v\n%s", err, output)
	}
	assertOriginal(t, path, before, want)
}

func TestReplacementWithoutTrustedVisibilityProcess(t *testing.T) {
	path := os.Getenv("DSCLINUX_TEST_HIDDEN_ATTR_FILE")
	if path == "" {
		return
	}
	// Linux capabilities are per-thread. Keep the reconciliation syscalls
	// on this thread after clearing its effective CAP_SYS_ADMIN.
	runtime.LockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		t.Fatal(err)
	}
	capabilities[0].Effective &^= 1 << unix.CAP_SYS_ADMIN
	if err := unix.Capset(&header, &capabilities[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Getxattr(path, "trusted.dsclinux-test", nil); !errors.Is(err, unix.ENODATA) {
		t.Fatalf("expected the kernel to hide the existing attribute: %v", err)
	}
	_, _, err := Reconcile("set", false, Desired{Path: path, Content: ptr(Content("updated"))})
	if !errors.Is(err, errXattrVisibility) {
		t.Fatalf("expected replacement to fail without attribute visibility: %v", err)
	}
}

func TestReplacementPreservesSELinuxLabel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	requireTrustedTestAttr(t, path)
	const label = "security.selinux"
	want := testXattrs(t, path)
	if _, present := want[label]; !present {
		// On filesystems that can store a label without an active SELinux
		// policy, give the original a label that staging won't inherit.
		if err := unix.Setxattr(path, label, []byte("system_u:object_r:etc_t:s0\x00"), 0); err != nil {
			if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EACCES) {
				t.Skipf("SELinux label fixture is unavailable: %v", err)
			}
			t.Fatal(err)
		}
		want = testXattrs(t, path)
		if _, present := want[label]; !present {
			t.Fatal("expected to observe the existing SELinux label")
		}
	}
	reconcile(t, "set", false, Desired{Path: path, Content: ptr(Content("updated"))}, "content")
	assertBytes(t, path, []byte("updated"))
	if got := testXattrs(t, path); !maps.EqualFunc(want, got, bytes.Equal) {
		t.Fatal("replacement did not preserve the SELinux label")
	}
}

func TestReplacementRejectsIncompatibleACL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	requireTrustedTestAttr(t, path)
	setTestAttr(t, path, aclAccess, fixtureACL())
	before := statFile(t, path)
	want := testXattrs(t, path)
	_, _, err := Reconcile("set", false, Desired{Path: path, Mode: ptr("0600"), Content: ptr(Content("updated"))})
	if err == nil || err.Error() != "requested metadata conflicts with existing file attributes" {
		t.Fatalf("expected staged ACL conflict: %v", err)
	}
	assertOriginal(t, path, before, want)
}

func TestReplacementDoesNotAddInheritedACL(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "target")
	if err := os.WriteFile(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	requireTrustedTestAttr(t, path)
	setTestAttr(t, parent, "system.posix_acl_default", fixtureACL())
	want := testXattrs(t, path)
	reconcile(t, "set", false, Desired{Path: path, Content: ptr(Content("updated"))}, "content")
	if got := testXattrs(t, path); !maps.EqualFunc(want, got, bytes.Equal) {
		t.Fatal("replacement introduced inherited attributes")
	}
}

func requireTrustedTestAttr(t *testing.T, path string) {
	t.Helper()
	if err := unix.Setxattr(path, "trusted.dsclinux-test", nil, 0); err != nil {
		if os.Getenv("DSCLINUX_REQUIRE_XATTRS") == "1" {
			t.Fatal(err)
		}
		t.Skipf("filesystem or execution context does not allow privileged test attributes: %v", err)
	}
}

func setTestAttr(t *testing.T, path, name string, value []byte) {
	t.Helper()
	if err := unix.Setxattr(path, name, value, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) && os.Getenv("DSCLINUX_REQUIRE_XATTRS") != "1" {
			t.Skipf("filesystem does not support test attributes: %v", err)
		}
		t.Fatal(err)
	}
}

func testXattrs(t *testing.T, path string) map[string][]byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	attrs, err := readXattrs(int(file.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	return attrs
}

func assertOriginal(t *testing.T, path string, before os.FileInfo, attrs map[string][]byte) {
	t.Helper()
	after := statFile(t, path)
	if !os.SameFile(before, after) || before.Mode() != after.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("the original inode or its metadata changed after an unsafe replacement was refused")
	}
	assertBytes(t, path, []byte("original"))
	if got := testXattrs(t, path); !maps.EqualFunc(attrs, got, bytes.Equal) {
		t.Fatal("original extended attributes changed")
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatal("staged files remain after failed replacement", err)
	}
}
