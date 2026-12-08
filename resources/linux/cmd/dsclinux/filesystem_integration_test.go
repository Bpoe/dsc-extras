package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDSCFilesystemResourceProcess(t *testing.T) {
	if os.Getenv("DSCLINUX_TEST_FILESYSTEM") == "" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(run(t.Context(), os.Args[i+1:], os.Stdin, os.Stdout, os.Stderr, nil, nil))
		}
	}
	t.Fatal("missing resource arguments")
}

func TestDSCFilesystemIntegration(t *testing.T) {
	dsc, err := exec.LookPath("dsc")
	if err != nil {
		if os.Getenv("DSCLINUX_REQUIRE_DSC") == "1" {
			t.Fatal("DSC executable required by DSCLINUX_REQUIRE_DSC but not available on PATH")
		}
		t.Skip("DSC executable not available on PATH")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	discovery := t.TempDir()
	t.Setenv("DSC_RESOURCE_PATH", discovery)
	t.Setenv("DSCLINUX_TEST_FILESYSTEM", "1")
	for _, resource := range []string{"files", "directories"} {
		name := resource + ".dsc.resource.json"
		data, err := os.ReadFile(filepath.Join("..", "..", "manifests", name))
		if err != nil {
			t.Fatal(err)
		}
		var manifest map[string]json.RawMessage
		if err := json.Unmarshal(data, &manifest); err != nil {
			t.Fatal(err)
		}
		if string(manifest["version"]) != `"`+version+`"` || manifest["export"] != nil || manifest["delete"] != nil {
			t.Fatal("unexpected filesystem manifest version or operations")
		}
		for _, operation := range []string{"get", "test", "set"} {
			var command struct {
				Executable        string
				Args              []string
				Input             string
				Return            string
				HandlesExist      bool
				ImplementsPretest bool
			}
			if err := json.Unmarshal(manifest[operation], &command); err != nil {
				t.Fatal(err)
			}
			if command.Executable != "dsclinux" || !slices.Equal(command.Args, []string{resource, operation}) ||
				command.Input != "stdin" || (operation != "get" && command.Return != "stateAndDiff") ||
				(operation == "set" && (!command.HandlesExist || !command.ImplementsPretest)) {
				t.Fatalf("unexpected filesystem manifest command: %+v", command)
			}
			var rewritten map[string]any
			if err := json.Unmarshal(manifest[operation], &rewritten); err != nil {
				t.Fatal(err)
			}
			rewritten["executable"] = executable
			rewritten["args"] = append([]string{"-test.run=^TestDSCFilesystemResourceProcess$", "--"}, command.Args...)
			manifest[operation] = filesystemJSON(t, rewritten)
		}
		if err := os.WriteFile(filepath.Join(discovery, name), filesystemJSON(t, manifest), 0600); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	root := t.TempDir()
	path := filepath.Join(root, "target")
	source := filepath.Join(root, "private-source")
	const secret = "secure-marker-q7P2Bs"
	assertRedacted := func(data []byte) {
		t.Helper()
		for _, forbidden := range []string{secret, "c2VjdXJlLW1hcmtlci1xN1AyQnM=", "secret-invalid-base64!", "secret-from-extension-7fd2"} {
			if bytes.Contains(data, []byte(forbidden)) {
				t.Fatal("DSC disclosed a secure input")
			}
		}
	}
	runDSC := func(input any, args ...string) ([]byte, []byte, error) {
		t.Helper()
		command := exec.CommandContext(ctx, dsc, append([]string{"--trace-level", "warn"}, args...)...)
		command.Stdin = bytes.NewReader(filesystemJSON(t, input))
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		assertRedacted(output)
		assertRedacted(stderr.Bytes())
		return output, stderr.Bytes(), err
	}
	rawResource := func(resource, operation string, input map[string]any) ([]byte, []byte, error) {
		return runDSC(input, "resource", operation, "--resource", "DscExtras.Linux/"+resource,
			"--file", "-", "--output-format", "json")
	}
	invoke := func(resource, operation string, input map[string]any) filesystemResult {
		t.Helper()
		output, stderr, err := rawResource(resource, operation, input)
		if err != nil {
			t.Fatalf("DSC %s %s: %v\n%s", resource, operation, err, stderr)
		}
		var result filesystemResult
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		result.checkObserved(t)
		return result
	}
	assertFile := func(want []byte) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(data, want) {
			t.Fatalf("incorrect persisted bytes: length %d, want %d (%v)", len(data), len(want), err)
		}
	}
	dirs := map[string]any{"path": filepath.Join(root, "dir")}
	result := invoke("directories", "test", dirs)
	result.checkDiff(t, false, "_exist")
	result = invoke("directories", "set", dirs)
	result.checkSet(t, true, "_exist")
	if result.After["mode"] != "0700" {
		t.Fatal("incorrect directory default mode")
	}
	dirs["mode"] = "0750"
	invoke("directories", "test", dirs).checkDiff(t, false, "mode")
	invoke("directories", "set", dirs).checkSet(t, true, "mode")
	invoke("directories", "set", dirs).checkSet(t, true)
	child := filepath.Join(dirs["path"].(string), "child")
	if err := os.WriteFile(child, nil, 0600); err != nil {
		t.Fatal(err)
	}
	dirs["_exist"] = false
	if _, _, err := rawResource("directories", "set", dirs); err == nil {
		t.Fatal("DSC removed a nonempty directory")
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	invoke("directories", "set", dirs).checkSet(t, false, "_exist")

	desired := map[string]any{"path": path}
	if invoke("files", "get", desired).Actual["_exist"] != false {
		t.Fatal("missing file appeared present")
	}
	text := "lïné one\r\nline two"
	desired["content"] = text
	invoke("files", "test", desired).checkDiff(t, false, "_exist", "content")
	result = invoke("files", "set", desired)
	result.checkSet(t, true, "_exist", "content")
	if result.After["mode"] != "0600" {
		t.Fatal("incorrect file default mode")
	}
	assertFile([]byte(text))
	desired["mode"] = "0640"
	invoke("files", "set", desired).checkSet(t, true, "mode")
	desired["content"] = map[string]string{"secureString": secret}
	invoke("files", "test", desired).checkDiff(t, false, "content")
	if output, stderr, err := rawResource("files", "set", desired); err != nil {
		if !bytes.Contains(stderr, []byte("cannot verify visibility of privileged file attributes")) {
			t.Fatalf("unexpected replacement failure: %v\n%s", err, stderr)
		}
		assertFile([]byte(text))
	} else {
		var result filesystemResult
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatal(err)
		}
		result.checkObserved(t)
		result.checkSet(t, true, "content")
		assertFile([]byte(secret))
	}
	delete(desired, "content")
	resetPath := func(name string) {
		t.Helper()
		path = filepath.Join(root, name)
		desired["path"] = path
	}
	resetPath("secure-binary")
	desired["contentBase64"] = map[string]string{"secureString": "c2VjdXJlLW1hcmtlci1xN1AyQnM="}
	invoke("files", "set", desired).checkSet(t, true, "_exist", "mode", "contentBase64")
	assertFile([]byte(secret))
	resetPath("binary")
	desired["contentBase64"] = "AP8NCg=="
	invoke("files", "set", desired).checkSet(t, true, "_exist", "mode", "contentBase64")
	assertFile([]byte{0, 255, 13, 10})
	delete(desired, "contentBase64")
	delete(desired, "mode")
	desired["sourcePath"] = source
	if _, stderr, err := rawResource("files", "set", desired); err == nil || bytes.Contains(stderr, []byte(source)) {
		t.Fatal("DSC accepted a missing source or disclosed its path")
	}
	assertFile([]byte{0, 255, 13, 10})
	if err := os.WriteFile(source, []byte("from local source"), 0600); err != nil {
		t.Fatal(err)
	}
	resetPath("local-copy")
	invoke("files", "set", desired).checkSet(t, true, "_exist", "sourcePath")
	assertFile([]byte("from local source"))
	stamp := time.Unix(1234567890, 0)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	invoke("files", "test", desired).checkDiff(t, true)
	invoke("files", "set", desired).checkSet(t, true)
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !after.ModTime().Equal(stamp) {
		t.Fatal("DSC rewrote a compliant file")
	}

	t.Run("secret extension and compliance output", func(t *testing.T) {
		const fromExtension = "secret-from-extension-7fd2"
		secretFile := filepath.Join(root, "secret-fixture")
		if err := os.WriteFile(secretFile, []byte(fromExtension), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DSCLINUX_TEST_SECRET_FILE", secretFile)
		fixture := filepath.Join(discovery, "fixture")
		script := "#!/bin/sh\ncat >/dev/null\nexec cat \"$DSCLINUX_TEST_SECRET_FILE\"\n"
		if err := os.WriteFile(fixture, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		extension := map[string]any{
			"$schema": "https://aka.ms/dsc/schemas/v3.2/bundled/extension/manifest.json",
			"type":    "DscExtras.Test/Fixture", "version": "0.1.0", "description": "Test secret fixture",
			"secret": map[string]any{"executable": fixture, "args": []map[string]string{
				{"nameArg": "--name"}, {"vaultArg": "--vault"},
			}},
		}
		if err := os.WriteFile(filepath.Join(discovery, "fixture.dsc.extension.json"), filesystemJSON(t, extension), 0600); err != nil {
			t.Fatal(err)
		}
		resetPath("extension-value")
		config := map[string]any{
			"$schema": "https://aka.ms/dsc/schemas/v3/bundled/config/document.json",
			"parameters": map[string]any{"text": map[string]string{
				"type": "secureString", "defaultValue": "[secret('sample','https://fixture.invalid/')]",
			}},
			"resources": []map[string]any{{
				"name": "Secure file", "type": "DscExtras.Linux/files",
				"properties": map[string]any{"path": path, "content": "[parameters('text')]"},
			}},
		}
		configInvoke := func(operation string) filesystemResult {
			t.Helper()
			out, stderr, err := runDSC(config, "config", operation, "--file", "-", "--output-format", "json")
			if err != nil {
				t.Fatalf("DSC config %s failed: %v\n%s", operation, err, stderr)
			}
			var result struct {
				HadErrors bool
				Results   []struct{ Result filesystemResult }
			}
			if err := json.Unmarshal(out, &result); err != nil || result.HadErrors || len(result.Results) != 1 {
				t.Fatalf("invalid DSC config %s result: %v", operation, err)
			}
			actual := result.Results[0].Result
			actual.checkObserved(t)
			return actual
		}
		configInvoke("test").checkDiff(t, false, "_exist", "content")
		configInvoke("set").checkSet(t, true, "_exist", "content")
		assertFile([]byte(fromExtension))
		configInvoke("test").checkDiff(t, true)
		configInvoke("get")

		secure := map[string]string{"secureString": secret}
		for _, invalid := range []map[string]any{
			{"path": path, "content": secure, "contentBase64": secure},
			{"path": path, "contentBase64": map[string]string{"secureString": "secret-invalid-base64!"}},
			{"path": path, "content": map[string]string{"secureString": secret, "extra": "invalid"}},
		} {
			if _, _, err := rawResource("files", "test", invalid); err == nil {
				t.Fatal("invalid secure input returned a compliance result")
			}
		}
		assertFile([]byte(fromExtension))
	})
	invoke("files", "set", map[string]any{"path": path, "_exist": false}).checkSet(t, false, "_exist")
	invoke("files", "set", map[string]any{"path": path, "_exist": false}).checkSet(t, false)
}

type filesystemResult struct {
	Actual     map[string]any `json:"actualState"`
	Before     map[string]any `json:"beforeState"`
	After      map[string]any `json:"afterState"`
	Compliant  *bool          `json:"inDesiredState"`
	Difference []string       `json:"differingProperties"`
	Changed    []string       `json:"changedProperties"`
}

func (r filesystemResult) checkObserved(t *testing.T) {
	t.Helper()
	for _, state := range []map[string]any{r.Actual, r.Before, r.After} {
		for name := range state {
			if !slices.Contains([]string{"path", "_exist", "owner", "group", "mode", "_inDesiredState"}, name) {
				t.Fatalf("unexpected observed property %q", name)
			}
		}
	}
}

func (r filesystemResult) checkDiff(t *testing.T, compliant bool, want ...string) {
	t.Helper()
	if r.Compliant == nil || *r.Compliant != compliant || r.Actual["_inDesiredState"] != compliant ||
		r.Difference == nil || !slices.Equal(r.Difference, want) {
		t.Fatalf("unexpected DSC compliance result, differences %s, want %v", strings.Join(r.Difference, ", "), want)
	}
}

func (r filesystemResult) checkSet(t *testing.T, exists bool, want ...string) {
	t.Helper()
	if r.After["_exist"] != exists || r.Changed == nil || !slices.Equal(r.Changed, want) {
		t.Fatalf("unexpected DSC Set result, changes %v, want %v", r.Changed, want)
	}
}

func filesystemJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
