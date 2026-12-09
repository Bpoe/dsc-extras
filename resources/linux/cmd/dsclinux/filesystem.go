package main

import (
	"io"

	"github.com/Bpoe/dsc-extras/resources/linux/internal/filesystem"
)

func runFilesystem(resource, operation string, stdin io.Reader, stdout, stderr io.Writer) int {
	if operation == "export" {
		return reportError(stderr, "filesystem resources support get, test, and set")
	}
	var desired filesystem.Desired
	if err := readProperties(stdin, &desired); err != nil {
		return reportError(stderr, "invalid filesystem input")
	}
	actual, differences, err := filesystem.Reconcile(operation, resource == "directories", desired)
	if err != nil {
		return reportError(stderr, err.Error())
	}
	if operation == "test" {
		compliant := len(differences) == 0
		actual.InDesiredState = &compliant
	}
	if code := writeJSON(stdout, actual, stderr); code != 0 {
		return code
	}
	if operation != "get" {
		return writeJSON(stdout, differences, stderr)
	}
	return 0
}
