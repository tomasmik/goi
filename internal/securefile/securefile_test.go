package securefile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteCreatesAndReplacesPrivateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "settings.json")
	for _, contents := range [][]byte{[]byte("first"), []byte("second")} {
		if err := Write(path, contents); err != nil {
			t.Fatal(err)
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(stored) != string(contents) {
			t.Fatalf("contents = %q, want %q", stored, contents)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("permissions = %o, want 600", info.Mode().Perm())
		}
	}
}

func TestWriteNewDoesNotReplaceExistingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.json")
	if err := WriteNew(path, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := WriteNew(path, []byte("second")); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second WriteNew error = %v, want os.ErrExist", err)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != "first" {
		t.Fatalf("contents = %q, want first", stored)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("directory has %d entries, want only the published file", len(entries))
	}
}
