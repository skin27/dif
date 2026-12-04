package service

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// storedIDs returns the ids a store lists, failing the test on an error.
func storedIDs(t *testing.T, store InstallStore) []string {
	t.Helper()
	list, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, f := range list {
		ids = append(ids, f.ID)
	}
	return ids
}

// putFlow stores a document under id, failing the test on an error.
func putFlow(t *testing.T, store InstallStore, id, doc string) {
	t.Helper()
	if err := store.Put(StoredFlow{ID: id, Document: []byte(doc)}); err != nil {
		t.Fatal(err)
	}
}

func TestInstallDirRoundTripAndArbitraryIDs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "installed")
	store, err := OpenInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"plain", "a/b/../c", "..", "with space", "ünïcødé-流", strings.Repeat("long", 1000), `back\slash:colon*`, "65f1c2a3b4d5e6f7a8b9c0d1"}
	for i, id := range ids {
		putFlow(t, store, id, "flow "+id+"\n"+strings.Repeat(" ", i)+"\x00\xff")
	}
	want := slices.Clone(ids)
	slices.Sort(want)
	if got := storedIDs(t, store); !slices.Equal(got, want) {
		t.Fatalf("ids %q, want %q", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(ids) {
		t.Fatalf("%d files, %v", len(entries), err)
	}
	for _, e := range entries {
		if len(e.Name()) != 64+len(".json") {
			t.Errorf("file name %q", e.Name())
		}
	}
	// The bytes come back as they went in.
	list, _ := store.List()
	for _, f := range list {
		i := slices.Index(ids, f.ID)
		if string(f.Document) != "flow "+f.ID+"\n"+strings.Repeat(" ", i)+"\x00\xff" {
			t.Errorf("%q: document %q", f.ID, f.Document)
		}
	}
	// A Put of a stored id replaces it.
	putFlow(t, store, "plain", "second version")
	putFlow(t, store, "plain", "third version")
	list, _ = store.List()
	if i := slices.IndexFunc(list, func(f StoredFlow) bool { return f.ID == "plain" }); i < 0 || string(list[i].Document) != "third version" || len(list) != len(ids) {
		t.Fatalf("after an overwrite: %d flows, %+v", len(list), list[i])
	}
	for _, id := range ids[:3] {
		if err := store.Delete(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Delete("never stored"); err != nil {
		t.Fatalf("delete of a missing id: %v", err)
	}
	if err := store.Delete("plain"); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	want = slices.Clone(ids[3:])
	slices.Sort(want)
	if got := storedIDs(t, store); !slices.Equal(got, want) {
		t.Fatalf("after deletes %q, want %q", got, want)
	}
	// Opened again, the store has the same flows.
	again, err := OpenInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedIDs(t, again); !slices.Equal(got, want) {
		t.Fatalf("reopened %q, want %q", got, want)
	}
}

func TestInstallDirIgnoresTempAndReportsCorrupt(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	putFlow(t, store, "good", "flow good {}")
	putFlow(t, store, "truncated", "flow truncated {}")
	putFlow(t, store, "moved", "flow moved {}")
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	temp := ".install-123.tmp"
	write(temp, `{"id":"half`)
	truncated := filepath.Join(dir, installName("truncated"))
	data, err := os.ReadFile(truncated)
	if err != nil {
		t.Fatal(err)
	}
	write(installName("truncated"), string(data[:len(data)/2]))
	// The file of "moved" under another name: its id does not hash to it.
	misnamed := strings.Repeat("0", 64) + ".json"
	if err := os.Rename(filepath.Join(dir, installName("moved")), filepath.Join(dir, misnamed)); err != nil {
		t.Fatal(err)
	}
	list, err := store.List()
	if len(list) != 1 || list[0].ID != "good" {
		t.Fatalf("listed %+v", list)
	}
	if err == nil || !strings.Contains(err.Error(), installName("truncated")) || !strings.Contains(err.Error(), misnamed) || !strings.Contains(err.Error(), `does not match flow id "moved"`) || strings.Contains(err.Error(), temp) {
		t.Fatalf("errors: %v", err)
	}
	for _, name := range []string{installName("truncated"), misnamed, temp} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Opened again, the temporary file of an unfinished write is gone; the
	// files that do not read are kept.
	if _, err := OpenInstallDir(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, temp)); !os.IsNotExist(err) {
		t.Errorf("temporary file after an open: %v", err)
	}
	for _, name := range []string{installName("truncated"), misnamed} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestInstallDirFilesArePrivateAndAtomic(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "installed")
	store, err := OpenInstallDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		putFlow(t, store, "flow", strings.Repeat("x", i*1000))
	}
	putFlow(t, store, "other", "y")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("files after the writes: %v", entries)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Errorf("temporary file left: %s", e.Name())
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dir)
		if err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("directory mode %v, %v", info.Mode().Perm(), err)
		}
		for _, e := range entries {
			info, err := e.Info()
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v, %v", e.Name(), info.Mode().Perm(), err)
			}
		}
	}
	// A write that fails (its directory is gone) leaves no file behind.
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(StoredFlow{ID: "flow", Document: []byte("z")}); err == nil {
		t.Fatal("a write into a missing directory succeeded")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory after a failed write: %v", err)
	}
	if _, err := OpenInstallDir(filepath.Join(dir, "..", "installed")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInstallDir(file); err == nil {
		t.Fatal("a file opened as a directory")
	}
	if _, err := OpenInstallDir(" "); err == nil {
		t.Fatal("a blank directory opened")
	}
}
