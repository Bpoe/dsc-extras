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
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func fixtureACL() []byte {
	// An extended ACL with a read-only named user, a write-only owning
	// group, and a read-only mask. The mode looks like 0640, but the owning
	// group has no effective access.
	acl := binary.LittleEndian.AppendUint32(nil, 2)
	for _, entry := range []struct {
		tag, perm uint16
		id        uint32
	}{
		{1, 6, ^uint32(0)}, {2, 4, uint32(os.Geteuid())},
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
	setTestAttr(t, path, posixACL, fixtureACL())
	before := statFile(t, path)
	want := testXattrs(t, path)
	for _, name := range []string{"user.binary", "user.empty", posixACL} {
		if _, present := want[name]; !present {
			t.Fatalf("missing fixture attribute %s", name)
		}
	}
	desired := Desired{Path: path, Content: ptr(Content("updated"))}
	_, _, err := Reconcile("set", false, desired)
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

func TestReplacementPreservesCapabilities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	setTestCapability(t, path)
	before := statFile(t, path)
	want := testXattrs(t, path)
	if _, present := want[fileCapability]; !present {
		t.Fatal("expected to read the existing file capability")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestReplacementWithoutSetFCAPProcess$")
	child.Env = append(os.Environ(), "DSCLINUX_TEST_CAPABILITY_FILE="+path)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("restricted replacement test: %v\n%s", err, output)
	}
	assertOriginal(t, path, before, want)

	reconcile(t, "set", false, Desired{Path: path, Mode: ptr("0740"), Content: ptr(Content("updated"))}, "mode", "content")
	assertBytes(t, path, []byte("updated"))
	if got := testXattrs(t, path); !maps.EqualFunc(want, got, bytes.Equal) {
		t.Fatal("replacement did not preserve file capabilities")
	}
}

func setTestCapability(t *testing.T, path string) {
	t.Helper()
	// VFS capability revision 2, effective flag, CAP_NET_BIND_SERVICE.
	capability := make([]byte, 20)
	binary.LittleEndian.PutUint32(capability, 0x02000001)
	binary.LittleEndian.PutUint32(capability[4:], 1<<unix.CAP_NET_BIND_SERVICE)
	if err := unix.Setxattr(path, fileCapability, capability, 0); err != nil {
		if os.Getenv("DSCLINUX_REQUIRE_FILE_PRIVILEGE_TESTS") != "1" &&
			(errors.Is(err, unix.EPERM) || errors.Is(err, unix.EOPNOTSUPP)) {
			t.Skipf("file capability fixture is unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

func TestFileOwnershipChange(t *testing.T) {
	if os.Geteuid() != 0 {
		if os.Getenv("DSCLINUX_REQUIRE_FILE_PRIVILEGE_TESTS") == "1" {
			t.Fatal("ownership regression requires a caller that can change file owner")
		}
		t.Skip("requires a caller that can change file owner")
	}
	for _, tc := range []struct {
		name       string
		oldMode    uint32
		explicit   *string
		oldUID     int
		oldGID     int
		desiredUID int
		desiredGID int
	}{
		{"owner", 06755, nil, 0, 0, 1, 0},
		{"group", 06755, nil, 0, 0, 0, 1},
		{"non-executable setgid", 06744, nil, 0, 1, 0, 0},
		{"explicit mode", 06755, ptr("6755"), 0, 0, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"native", "in-place", "replacement"} {
				path := filepath.Join(root, name)
				if err := os.WriteFile(path, []byte("original"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := unix.Chown(path, tc.oldUID, tc.oldGID); err != nil {
					t.Fatal(err)
				}
				if err := unix.Chmod(path, tc.oldMode); err != nil {
					t.Fatal(err)
				}
				setTestCapability(t, path)
			}
			native := filepath.Join(root, "native")
			if err := unix.Chown(native, tc.desiredUID, tc.desiredGID); err != nil {
				t.Fatal(err)
			}
			if tc.explicit != nil {
				if err := unix.Chmod(native, tc.oldMode); err != nil {
					t.Fatal(err)
				}
			}
			nativeMode := statFile(t, native).Mode()
			wantAttrs := testXattrs(t, native)
			if _, present := wantAttrs[fileCapability]; present {
				t.Fatal("native ownership change did not clear file capabilities")
			}
			for _, name := range []string{"in-place", "replacement"} {
				path := filepath.Join(root, name)
				desired := Desired{
					Path: path, Mode: tc.explicit,
					Owner: ptr(strconv.Itoa(tc.desiredUID)), Group: ptr(strconv.Itoa(tc.desiredGID)),
				}
				content, wantMode := "original", nativeMode
				if name == "replacement" {
					content = "updated"
					if tc.explicit == nil {
						wantMode &^= os.ModeSetuid | os.ModeSetgid
					}
				}
				desired.Content = ptr(Content(content))
				before := statFile(t, path)
				if _, _, err := Reconcile("set", false, desired); err != nil {
					t.Fatal(err)
				}
				after := statFile(t, path)
				if after.Mode() != wantMode || !maps.EqualFunc(wantAttrs, testXattrs(t, path), bytes.Equal) {
					t.Fatalf("%s has unexpected mode or attributes, mode %v, want %v", name, after.Mode(), wantMode)
				}
				if os.SameFile(before, after) != (name == "in-place") {
					t.Fatalf("unexpected inode change for %s", name)
				}
				assertBytes(t, path, []byte(content))
				reconcile(t, "test", false, desired)
			}
		})
	}
}

func TestReplacementWithoutSetFCAPProcess(t *testing.T) {
	path := os.Getenv("DSCLINUX_TEST_CAPABILITY_FILE")
	if path == "" {
		return
	}
	// Capabilities are per-thread. Keep reconciliation on this thread.
	runtime.LockOSThread()
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		t.Fatal(err)
	}
	capabilities[0].Effective &^= 1 << unix.CAP_SETFCAP
	if err := unix.Capset(&header, &capabilities[0]); err != nil {
		t.Fatal(err)
	}
	_, _, err := Reconcile("set", false, Desired{Path: path, Content: ptr(Content("updated"))})
	if !errors.Is(err, unix.EPERM) || !strings.Contains(err.Error(), "preserve file capabilities") {
		t.Fatalf("expected replacement to fail when file capabilities cannot be restored: %v", err)
	}
}

func TestReplacementPreservesSELinuxLabel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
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

func TestReplacementAppliesChmodToACL(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "target")
	reference := filepath.Join(parent, "chmod-reference")
	for _, file := range []string{path, reference} {
		if err := os.WriteFile(file, []byte("original"), 0640); err != nil {
			t.Fatal(err)
		}
		setTestAttr(t, file, posixACL, fixtureACL())
		setTestAttr(t, file, "user.marker", []byte{0, 255})
	}
	if err := os.Chmod(reference, 0654); err != nil {
		t.Fatal(err)
	}
	want := testXattrs(t, reference)
	got := reconcile(t, "set", false, Desired{Path: path, Mode: ptr("0654"), Content: ptr(Content("updated"))},
		"mode", "content")
	if got.Mode != "0654" || !maps.EqualFunc(want, testXattrs(t, path), bytes.Equal) {
		t.Fatal("replacement ACL differs from native chmod")
	}
	assertBytes(t, path, []byte("updated"))
}

func TestReplacementPreservesReadOnlyFileAttributes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	setTestAttr(t, path, "user.marker", []byte{0, 255})
	if err := os.Chmod(path, 0440); err != nil {
		t.Fatal(err)
	}
	want := testXattrs(t, path)
	got := reconcile(t, "set", false, Desired{Path: path, Content: ptr(Content("updated"))}, "content")
	if got.Mode != "0440" || !maps.EqualFunc(want, testXattrs(t, path), bytes.Equal) {
		t.Fatal("replacement changed the read-only file's metadata")
	}
	assertBytes(t, path, []byte("updated"))
}

func TestReplacementDoesNotAddInheritedACL(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "target")
	if err := os.WriteFile(path, []byte("original"), 0640); err != nil {
		t.Fatal(err)
	}
	setTestAttr(t, parent, "system.posix_acl_default", fixtureACL())
	want := testXattrs(t, path)
	reconcile(t, "set", false, Desired{Path: path, Content: ptr(Content("updated"))}, "content")
	if got := testXattrs(t, path); !maps.EqualFunc(want, got, bytes.Equal) {
		t.Fatal("replacement introduced inherited attributes")
	}
}

func setTestAttr(t *testing.T, path, name string, value []byte) {
	t.Helper()
	if err := unix.Setxattr(path, name, value, 0); err != nil {
		if errors.Is(err, unix.EOPNOTSUPP) {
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
