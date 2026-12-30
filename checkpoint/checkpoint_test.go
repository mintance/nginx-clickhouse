package checkpoint

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreLoadMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load() on missing file: %v", err)
	}
	if !got.IsZero() {
		t.Errorf("Load() = %+v, want zero", got)
	}
}

func TestStoreSaveLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	want := Position{File: "abc123", Offset: 4096}
	if err := store.Save(want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got != want {
		t.Errorf("Load() = %+v, want %+v", got, want)
	}
}

func TestStoreSaveReplaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	first := Position{File: "abc123", Offset: 10}
	if err := store.Save(first); err != nil {
		t.Fatalf("Save(first): %v", err)
	}
	second := Position{File: "abc123", Offset: 20}
	if err := store.Save(second); err != nil {
		t.Fatalf("Save(second): %v", err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got != second {
		t.Errorf("Load() = %+v, want %+v", got, second)
	}
}

func TestStoreOtherLogPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	first, err := NewStore(path, "/var/log/nginx/a.log")
	if err != nil {
		t.Fatalf("NewStore(first): %v", err)
	}
	if err := first.Save(Position{File: "abc123", Offset: 4096}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	second, err := NewStore(path, "/var/log/nginx/b.log")
	if err != nil {
		t.Fatalf("NewStore(second): %v", err)
	}
	got, err := second.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !got.IsZero() {
		t.Errorf("Load() for another log path = %+v, want zero", got)
	}
}

func TestStoreLoadInvalidJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := store.Load(); err == nil {
		t.Error("Load() with invalid JSON = nil error, want error")
	}
}

func TestNewStoreCreatesDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "checkpoint.json")
	if _, err := NewStore(path, "/var/log/nginx/access.log"); err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(%q): %v", dir, err)
	}
	if !info.IsDir() {
		t.Errorf("%q is not a directory", dir)
	}
}

func TestNewStoreDirectoryIsFile(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	path := filepath.Join(file, "checkpoint.json")
	if _, err := NewStore(path, "/var/log/nginx/access.log"); err == nil {
		t.Error("NewStore() with regular file as directory = nil error, want error")
	}
}

func TestStoreSaveLeavesNoTempFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if err := store.Save(Position{File: "abc123", Offset: 4096}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("directory entries after Save = %v, want [%s]", names, filepath.Base(path))
	}
}
