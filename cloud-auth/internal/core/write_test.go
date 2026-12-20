// Copyright 2026 The OpenChoreo Authors
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.pgpass")
	if err := writeFile(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path) // the app's open file
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()

	if err := writeFile(path, []byte("new")); err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Errorf("path holds %q, want new", got)
	}
	if got, _ := io.ReadAll(held); string(got) != "old" {
		t.Errorf("the open file reads %q, want old", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", info.Mode().Perm())
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("temp files left: %v", entries)
	}
}

func TestWriteFileCleansUpOnError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "taken")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	// Renaming onto a directory fails after the temp file exists.
	if err := writeFile(path, []byte("x")); err == nil {
		t.Fatal("want an error")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("temp files left: %v", entries)
	}
}
