package filesystem

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func ptr[T any](v T) *T { return &v }

func reconcile(t *testing.T, operation string, directory bool, desired Desired, want ...string) State {
	t.Helper()
	actual, differences, err := Reconcile(operation, directory, desired)
	if err != nil || differences == nil || !slices.Equal(differences, want) {
		t.Fatalf("%s: actual=%+v differences=%v error=%v, want %v", operation, actual, differences, err, want)
	}
	return actual
}

func statFile(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func assertBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("unexpected file bytes: got %d, want %d (%v)", len(got), len(want), err)
	}
}

func TestFileReconciliation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "target")
	desired := Desired{Path: path}
	if actual := reconcile(t, "get", false, desired); actual.Exist || actual.Mode != "" {
		t.Fatalf("unexpected absent state: %+v", actual)
	}
	reconcile(t, "test", false, desired, "_exist")
	if actual := reconcile(t, "set", false, desired, "_exist"); !actual.Exist || actual.Mode != "0600" ||
		actual.Owner == "" || actual.Group == "" {
		t.Fatalf("unexpected created state: %+v", actual)
	}
	assertBytes(t, path, nil)
	text := "fïrst\r\nlast\x00"
	desired.Content = ptr(Content(text))
	desired.Mode = ptr("0640")
	desired.Owner = ptr(strconv.Itoa(os.Geteuid()))
	desired.Group = ptr(strconv.Itoa(os.Getegid()))
	reconcile(t, "test", false, desired, "mode", "content")
	before := statFile(t, path)
	_, _, err := Reconcile("set", false, desired)
	canReplace := !errors.Is(err, errXattrVisibility)
	if canReplace {
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(before, statFile(t, path)) {
			t.Fatal("content change did not publish a new inode")
		}
	} else {
		assertBytes(t, path, nil)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		reconcile(t, "set", false, desired, "_exist", "owner", "group", "mode", "content")
	}
	assertBytes(t, path, []byte(text))
	stamp := time.Unix(1234567890, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before = statFile(t, path)
	reconcile(t, "test", false, desired)
	reconcile(t, "set", false, desired)
	desired.Mode = ptr("0660")
	reconcile(t, "set", false, desired, "mode")
	after := statFile(t, path)
	if !os.SameFile(before, after) || !after.ModTime().Equal(stamp) {
		t.Fatal("compliant content or metadata-only update replaced the file or changed mtime")
	}

	if canReplace {
		binary := Desired{Path: path, ContentBase64: ptr(Content("AP8NCg=="))}
		actual := reconcile(t, "get", false, Desired{Path: path})
		replaced := reconcile(t, "set", false, binary, "contentBase64")
		assertBytes(t, path, []byte{0, 255, 13, 10})
		if replaced.Mode != actual.Mode || replaced.Owner != actual.Owner || replaced.Group != actual.Group {
			t.Fatal("replacement changed unmanaged metadata")
		}
		reconcile(t, "set", false, Desired{Path: path})
		assertBytes(t, path, []byte{0, 255, 13, 10})

		source := filepath.Join(t.TempDir(), "source")
		data := bytes.Repeat([]byte{0xff, 0, 13, 10, 0x82}, 15_000)
		if err := os.WriteFile(source, data, 0600); err != nil {
			t.Fatal(err)
		}
		local := Desired{Path: path, SourcePath: &source}
		reconcile(t, "set", false, local, "sourcePath")
		assertBytes(t, path, data)
		reconcile(t, "set", false, local)
		reconcile(t, "set", false, Desired{Path: path, Content: ptr(Content(""))}, "content")
		assertBytes(t, path, nil)
	}
	absent := Desired{Path: path, Exist: ptr(false), SourcePath: ptr("/missing-source")}
	reconcile(t, "test", false, absent, "_exist")
	reconcile(t, "set", false, absent, "_exist")
	reconcile(t, "set", false, absent)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("destination was not removed: %v", err)
	}
}

func TestDirectoryReconciliation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "directory")
	desired := Desired{Path: path}
	if actual := reconcile(t, "set", true, desired, "_exist"); actual.Mode != "0700" {
		t.Fatalf("default directory mode: %+v", actual)
	}
	child := filepath.Join(path, "child")
	if err := os.Symlink("/missing-target", child); err != nil {
		t.Fatal(err)
	}
	desired.Mode = ptr("0750")
	reconcile(t, "test", true, desired, "mode")
	reconcile(t, "set", true, desired, "mode")
	reconcile(t, "set", true, desired)
	desired.Exist = ptr(false)
	reconcile(t, "test", true, desired, "_exist")
	if _, _, err := Reconcile("set", true, desired); err == nil {
		t.Fatal("removed a nonempty directory")
	}
	if err := os.Remove(child); err != nil {
		t.Fatal("directory child changed:", err)
	}
	reconcile(t, "set", true, desired, "_exist")
	desired.Exist = nil
	desired.Mode = ptr("0000")
	if actual := reconcile(t, "set", true, desired, "_exist", "mode"); actual.Mode != "0000" {
		t.Fatalf("explicit zero directory mode: %+v", actual)
	}
	reconcile(t, "test", true, desired)
	desired.Exist = ptr(false)
	reconcile(t, "set", true, desired, "_exist")
}

func TestFilesystemFailuresPreserveDestination(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	makeLink := func(name, path string, link func(string, string) error) string {
		t.Helper()
		dest := filepath.Join(root, name)
		if err := link(path, dest); err != nil {
			t.Fatal(err)
		}
		return dest
	}
	symlink := makeLink("symlink", target, os.Symlink)
	parentLink := makeLink("parent-link", root, os.Symlink)
	fifo := filepath.Join(root, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	before := statFile(t, target)
	for _, tc := range []struct {
		name      string
		directory bool
		desired   Desired
	}{
		{"symlink", false, Desired{Path: symlink, Exist: ptr(false)}},
		{"symlink parent", false, Desired{Path: filepath.Join(parentLink, "target"), Mode: ptr("0777")}},
		{"FIFO", false, Desired{Path: fifo, Content: ptr(Content("new"))}},
		{"directory as file", false, Desired{Path: root}},
		{"file as directory", true, Desired{Path: target}},
		{"relative", false, Desired{Path: "relative"}},
		{"traversal", false, Desired{Path: root + "/aux/../target"}},
		{"missing parent", false, Desired{Path: root + "/missing/new"}},
		{"missing source", false, Desired{Path: target, SourcePath: ptr(root + "/missing-source"), Mode: ptr("0400")}},
		{"symlink source", false, Desired{Path: target, SourcePath: &symlink}},
		{"nonregular source", false, Desired{Path: target, SourcePath: &fifo}},
		{"invalid base64", false, Desired{Path: target, ContentBase64: ptr(Content("not-base64-secret!"))}},
		{"multiple inputs", false, Desired{Path: target, Content: ptr(Content("new")), SourcePath: &target}},
		{"bad owner", false, Desired{Path: target, Owner: ptr("4294967295"), Content: ptr(Content("new"))}},
		{"bad mode", false, Desired{Path: target, Mode: ptr("01640"), Content: ptr(Content("new"))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Reconcile("set", tc.directory, tc.desired); err == nil ||
				strings.Contains(err.Error(), "not-base64-secret") || strings.Contains(err.Error(), root) {
				t.Fatalf("expected a sanitized error: %v", err)
			}
		})
	}
	hardlink := makeLink("hardlink", target, os.Link)
	for _, desired := range []Desired{
		{Path: hardlink, Mode: ptr("0777")},
		{Path: target, Content: ptr(Content("new"))},
		{Path: target, Exist: ptr(false)},
	} {
		if _, _, err := Reconcile("set", false, desired); err == nil {
			t.Fatal("accepted a multiply linked file")
		}
	}
	if err := os.Remove(hardlink); err != nil {
		t.Fatal(err)
	}
	after := statFile(t, target)
	if !os.SameFile(before, after) || before.Mode() != after.Mode() || before.ModTime() != after.ModTime() {
		t.Fatal("destination changed despite reconciliation errors")
	}
	assertBytes(t, target, []byte("original"))
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 4 {
		t.Fatalf("unexpected artifacts after failures: %v (%v)", entries, err)
	}
}

func TestOwnershipReconciliation(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "target")
	reconcile(t, "set", false, Desired{Path: path}, "_exist")
	before := statFile(t, path)

	wantUID := os.Geteuid() + 1
	reconcile(t, "test", false, Desired{Path: path, Owner: ptr(strconv.Itoa(wantUID))}, "owner")
	if os.Geteuid() == 0 {
		reconcile(t, "set", false, Desired{Path: path, Owner: ptr(strconv.Itoa(wantUID))}, "owner")
		reconcile(t, "test", false, Desired{Path: path, Owner: ptr(strconv.Itoa(wantUID))})
		reconcile(t, "set", false, Desired{Path: path, Owner: ptr("0")}, "owner")
	} else {
		desired := Desired{Path: path, Owner: ptr(strconv.Itoa(wantUID)), Content: ptr(Content("replacement"))}
		if _, _, err := Reconcile("set", false, desired); err == nil {
			t.Fatal("unexpectedly published file when assigning its owner failed")
		}
		assertBytes(t, path, nil)
		entries, err := os.ReadDir(parent)
		if err != nil || len(entries) != 1 {
			t.Fatalf("unexpected artifacts after failed staged chown: %v (%v)", entries, err)
		}
	}

	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() == 0 {
		groups = append(groups, os.Getegid()+1)
	}
	for _, gid := range groups {
		if gid == os.Getegid() {
			continue
		}
		// A sandbox may expose supplementary groups that its user namespace
		// cannot assign. Exercise actual group changes where assignment works.
		err := unix.Chown(path, -1, gid)
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EINVAL) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.Chown(path, -1, os.Getegid()); err != nil {
			t.Fatal(err)
		}
		desired := Desired{Path: path, Group: ptr(strconv.Itoa(gid)), Mode: ptr("4700")}
		reconcile(t, "test", false, desired, "group", "mode")
		reconcile(t, "set", false, desired, "group", "mode")
		actual := reconcile(t, "test", false, desired)
		replaced, _, err := Reconcile("set", false, Desired{Path: path, Content: ptr(Content("updated"))})
		if errors.Is(err, errXattrVisibility) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if actual.Group != replaced.Group || actual.Mode != replaced.Mode {
			t.Fatal("replacement lost the file's unmanaged group or special mode bits")
		}
		return
	}
	if after := statFile(t, path); !os.SameFile(before, after) || before.ModTime() != after.ModTime() {
		t.Fatal("ownership reconciliation changed the file inode or modification time")
	}
}
