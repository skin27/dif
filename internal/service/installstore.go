package service

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// StoredFlow is an installed flow as a store keeps it: its id and the
// document it was installed from.
type StoredFlow struct {
	ID       string
	Document []byte
}

// InstallStore keeps the installed flows of a gateway across restarts. The
// registry reports to it and never knows how or where they are kept.
type InstallStore interface {
	// Put keeps f in place of what is kept under its id.
	Put(f StoredFlow) error
	// Delete forgets the flow kept under id; an id that is not kept is not an
	// error.
	Delete(id string) error
	// List returns what could be read, sorted by id, and the joined errors of
	// what could not.
	List() ([]StoredFlow, error)
}

// installDir keeps each flow in a file of its own, named after the SHA-256 of
// its id: path-safe for any id, and of a fixed length.
type installDir struct{ dir string }

// installTemp is the pattern of the files a Put writes before it renames
// them; List ignores them.
const installTemp = ".install-*.tmp"

// installFile is the content of a file of an installDir. Document holds the
// bytes as they were installed (base64 in JSON): the format of a document is
// sniffed from them, and DIL text keeps its source positions.
type installFile struct {
	ID       string `json:"id"`
	Document []byte `json:"document"`
}

// OpenInstallDir returns the store of the flows kept in dir, which it creates
// (private to the user) when needed, and removes the temporary files of
// writes that did not finish.
func OpenInstallDir(dir string) (InstallStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("install store: directory must not be empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("install store: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("install store: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("install store: %s is not a directory", dir)
	}
	leftovers, _ := filepath.Glob(filepath.Join(dir, installTemp))
	for _, path := range leftovers {
		os.Remove(path)
	}
	return &installDir{dir: dir}, nil
}

// installName is the name of the file of the flow id.
func installName(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:]) + ".json"
}

// Put writes the file of f to a temporary file, syncs it and renames it over
// the file it replaces, so that a reader sees the old file or the new one.
func (d *installDir) Put(f StoredFlow) error {
	data, err := json.Marshal(installFile{ID: f.ID, Document: f.Document})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.dir, installTemp) // mode 0600
	if err != nil {
		return fmt.Errorf("install store: %w", err)
	}
	path := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(path)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("install store: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("install store: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("install store: %w", err)
	}
	// On Windows os.Rename replaces an existing file (MoveFileEx with
	// MOVEFILE_REPLACE_EXISTING).
	if err := os.Rename(path, filepath.Join(d.dir, installName(f.ID))); err != nil {
		return fmt.Errorf("install store: %w", err)
	}
	ok = true
	return nil
}

func (d *installDir) Delete(id string) error {
	err := os.Remove(filepath.Join(d.dir, installName(id)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("install store: %w", err)
	}
	return nil
}

// List reads every file of the directory but the hidden ones, such as
// temporary files. A file that cannot be read, does not parse or whose id
// does not hash to its name is reported and skipped; it stays on disk.
func (d *installDir) List() ([]StoredFlow, error) {
	entries, err := os.ReadDir(d.dir)
	if err != nil {
		return nil, fmt.Errorf("install store: %w", err)
	}
	var flows []StoredFlow
	var errs []error
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		f, err := d.read(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("install store: %s: %w", name, err))
			continue
		}
		flows = append(flows, f)
	}
	slices.SortFunc(flows, func(a, b StoredFlow) int { return strings.Compare(a.ID, b.ID) })
	return flows, errors.Join(errs...)
}

// read returns the flow of the file name.
func (d *installDir) read(name string) (StoredFlow, error) {
	data, err := os.ReadFile(filepath.Join(d.dir, name))
	if err != nil {
		return StoredFlow{}, err
	}
	var f installFile
	if err := json.Unmarshal(data, &f); err != nil {
		return StoredFlow{}, err
	}
	if f.ID == "" || f.Document == nil {
		return StoredFlow{}, errors.New("not a stored flow: no id or no document")
	}
	if installName(f.ID) != name {
		return StoredFlow{}, fmt.Errorf("the name of the file does not match flow id %q", f.ID)
	}
	return StoredFlow{ID: f.ID, Document: f.Document}, nil
}
