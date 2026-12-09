package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/Bpoe/dsc-extras/resources/exportinput"
	"github.com/Bpoe/dsc-extras/resources/linux/internal/groups"
	"github.com/Bpoe/dsc-extras/resources/linux/internal/services"
)

const maxInputBytes = 1 << 20

var version = "0.1.0"

type serviceManager interface {
	Get(context.Context, services.Unit) (services.Unit, error)
	Test(context.Context, services.Unit) (services.Unit, []string, error)
	Set(context.Context, services.Unit) (services.Unit, error)
}

type serviceExporter interface {
	Export(context.Context, services.Unit) ([]services.Unit, error)
}

type testResult struct {
	services.Unit
	InDesiredState bool `json:"_inDesiredState"`
}

type groupManager interface {
	Get(context.Context, groups.Group) (groups.Group, error)
	Test(context.Context, groups.Group) (groups.Group, []string, error)
	Set(context.Context, groups.Group) (groups.Group, error)
}

type groupExporter interface {
	Export(context.Context, groups.Group) ([]groups.Group, error)
}

type groupTestResult struct {
	groups.Group
	InDesiredState bool `json:"_inDesiredState"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, services.NewManager(nil, ""), groups.NewManager(nil, ""))
	stop()
	os.Exit(code)
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, manager serviceManager, groupManager groupManager) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		_, _ = fmt.Fprintln(stdout, "Usage: dsclinux <resource> <get|test|set|export>\nResources: services, groups, files, directories")
		return 0
	}
	if len(args) == 1 && args[0] == "--version" {
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	}
	if len(args) != 2 {
		return reportError(stderr, "expected a resource and one operation: get, test, set, or export")
	}
	if args[1] != "get" && args[1] != "test" && args[1] != "set" && args[1] != "export" {
		return reportError(stderr, "unknown operation")
	}
	switch args[0] {
	case "files", "directories":
		return runFilesystem(args[0], args[1], stdin, stdout, stderr)
	case "services", "groups":
	default:
		return reportError(stderr, "unknown resource")
	}
	if args[0] == "groups" {
		if args[1] == "export" {
			var filter groups.Group
			if err := readOptionalProperties(stdin, &filter); err != nil {
				return reportError(stderr, "invalid export filter: "+err.Error())
			}
			exporter, ok := groupManager.(groupExporter)
			if !ok {
				return reportError(stderr, "group manager does not support export")
			}
			items, err := exporter.Export(ctx, filter)
			if err != nil {
				return reportError(stderr, err.Error())
			}
			return writeJSONLines(stdout, items, stderr)
		}
		return runGroups(ctx, args[1], stdin, stdout, stderr, groupManager)
	}
	if args[1] == "export" {
		var filter services.Unit
		if err := readOptionalProperties(stdin, &filter); err != nil {
			return reportError(stderr, "invalid export filter: "+err.Error())
		}
		exporter, ok := manager.(serviceExporter)
		if !ok {
			return reportError(stderr, "service manager does not support export")
		}
		items, err := exporter.Export(ctx, filter)
		if err != nil {
			return reportError(stderr, err.Error())
		}
		return writeJSONLines(stdout, items, stderr)
	}
	desired, err := readInput(stdin)
	if err != nil {
		return reportError(stderr, "invalid JSON input: "+err.Error())
	}
	var actual services.Unit
	var differences []string
	switch args[1] {
	case "get":
		actual, err = manager.Get(ctx, desired)
	case "test":
		actual, differences, err = manager.Test(ctx, desired)
	case "set":
		actual, err = manager.Set(ctx, desired)
	}
	if err != nil {
		return reportError(stderr, err.Error())
	}
	if args[1] == "test" {
		if code := writeJSON(stdout, testResult{Unit: actual, InDesiredState: len(differences) == 0}, stderr); code != 0 {
			return code
		}
		return writeJSON(stdout, differences, stderr)
	}
	return writeJSON(stdout, actual, stderr)
}

func readOptionalProperties(input io.Reader, target any) error {
	data, err := io.ReadAll(io.LimitReader(exportinput.Reader(input), maxInputBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxInputBytes {
		return errors.New("input is too large")
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, target); err != nil {
		return err
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil {
		return errors.New("filter must be a JSON object")
	}
	return nil
}

func readInput(input io.Reader) (services.Unit, error) {
	var instance services.Unit
	err := readProperties(input, &instance)
	return instance, err
}

func readProperties(input io.Reader, target any) error {
	data, err := io.ReadAll(io.LimitReader(input, maxInputBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxInputBytes {
		return errors.New("input is too large")
	}
	return json.Unmarshal(data, target)
}

func runGroups(ctx context.Context, operation string, stdin io.Reader, stdout, stderr io.Writer, manager groupManager) int {
	var desired groups.Group
	if err := readProperties(stdin, &desired); err != nil {
		return reportError(stderr, "invalid JSON input: "+err.Error())
	}
	var actual groups.Group
	var differences []string
	var err error
	switch operation {
	case "get":
		actual, err = manager.Get(ctx, desired)
	case "test":
		actual, differences, err = manager.Test(ctx, desired)
	case "set":
		actual, err = manager.Set(ctx, desired)
	}
	if err != nil {
		return reportError(stderr, err.Error())
	}
	if operation == "test" {
		if code := writeJSON(stdout, groupTestResult{Group: actual, InDesiredState: len(differences) == 0}, stderr); code != 0 {
			return code
		}
		return writeJSON(stdout, differences, stderr)
	}
	return writeJSON(stdout, actual, stderr)
}

func writeJSON(stdout io.Writer, value any, stderr io.Writer) int {
	if err := json.NewEncoder(stdout).Encode(value); err != nil {
		return reportError(stderr, "failed to write JSON output")
	}
	return 0
}

func encodeExportName(name string) string {
	return strings.ReplaceAll(url.QueryEscape(name), "+", "%20")
}

func writeJSONLines(stdout io.Writer, values any, stderr io.Writer) int {
	items, ok := values.([]services.Unit)
	if ok {
		for _, item := range items {
			name := item.Name
			if item.Scope != "" && item.Scope != "system" {
				name += "," + item.Scope
			}
			result := struct {
				services.Unit
				ExportName string `json:"_name"`
			}{item, encodeExportName(name)}
			if code := writeJSON(stdout, result, stderr); code != 0 {
				return code
			}
		}
		return 0
	}
	groupItems, ok := values.([]groups.Group)
	if !ok {
		return reportError(stderr, "unsupported export result")
	}
	for _, item := range groupItems {
		result := struct {
			groups.Group
			ExportName string `json:"_name"`
		}{item, encodeExportName(item.Name)}
		if code := writeJSON(stdout, result, stderr); code != 0 {
			return code
		}
	}
	return 0
}

func reportError(stderr io.Writer, message string) int {
	diagnostic, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{Error: strings.TrimSpace(message)})
	_, _ = fmt.Fprintln(stderr, string(diagnostic))
	return 1
}
