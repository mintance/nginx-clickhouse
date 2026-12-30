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

func TestStoreErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to read-only directories")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "checkpoint.json")
	store, err := NewStore(path, "a.log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(); err == nil {
		t.Error("Load() of a directory succeeded")
	}
	if err := store.Save(Position{File: "f", Offset: 1}); err == nil {
		t.Error("Save() over a directory succeeded")
	}

	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	if err := store.Save(Position{File: "f", Offset: 1}); err == nil {
		t.Error("Save() in a read-only directory succeeded")
	}
	if _, err := NewStore(path, "a.log"); err == nil {
		t.Error("NewStore() in a read-only directory succeeded")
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

// Sequence ordering prevents delayed buffered lines from moving a checkpoint backward.
func TestStoreSaveIgnoresLowerSeqAndRoundTripsPosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatal(err)
	}
	first := Position{File: "first-file", Head: 17, Offset: 29, Seq: 41, ModTime: 53}
	if err := store.Save(first); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil || got != first {
		t.Fatalf("Load() = %+v, %v; want %+v", got, err, first)
	}
	lower := Position{File: "older", Head: 2, Offset: 3, Seq: 40, ModTime: 4}
	if err := store.Save(lower); err != nil {
		t.Fatal(err)
	}
	got, err = store.Load()
	if err != nil || got != first {
		t.Fatalf("lower Seq replaced checkpoint: %+v, %v", got, err)
	}
	equal := Position{File: "replacement", Head: 71, Offset: 83, Seq: 41, ModTime: 97}
	if err := store.Save(equal); err != nil {
		t.Fatal(err)
	}
	got, err = store.Load()
	if err != nil || got != equal {
		t.Fatalf("equal Seq did not replace checkpoint: %+v, %v; want %+v", got, err, equal)
	}

	// A fresh process must load the sequence before deciding whether a save is stale.
	restarted, err := NewStore(path, "/var/log/nginx/access.log")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := restarted.Load(); err != nil || got != equal {
		t.Fatalf("restarted Load() = %+v, %v; want %+v", got, err, equal)
	}
	if err := restarted.Save(lower); err != nil {
		t.Fatal(err)
	}
	got, err = restarted.Load()
	if err != nil || got != equal {
		t.Fatalf("lower Seq replaced loaded checkpoint: %+v, %v", got, err)
	}
}

// An import that runs as root must not lock the service out.
func TestStoreFileIsReadableByOthers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.json")
	store, err := NewStore(path, "a.log")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := LogPath(path); got != "" || err != nil {
		t.Errorf("LogPath() without a file = %q, %v, want none", got, err)
	}
	if err := store.Save(Position{File: "f", Offset: 1}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("mode = %v, want 0644", info.Mode().Perm())
	}
	if got, err := LogPath(path); got != "a.log" || err != nil {
		t.Errorf("LogPath() = %q, %v, want a.log", got, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := LogPath(path); err == nil {
		t.Errorf("LogPath() of an invalid file = %q, want an error", got)
	}
}
