package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"dif/api"
	"dif/internal/catalogdocs"
)

// docsMarker starts every page dif catalog --docs writes; it overwrites and
// removes only files that start with it.
const docsMarker = catalogdocs.DocsMarker

// writeStepDocs writes the pages of stepDocs to dir, which it creates when it
// does not exist. It refuses a dir that is not a directory and a page that
// would overwrite a file it did not generate, before it writes anything, and
// removes the pages it generated before for steps that are gone. It returns
// the number of step pages.
func writeStepDocs(dir string, steps []api.StepInfo) (int, error) {
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	case err != nil:
		return 0, err
	case !info.IsDir():
		return 0, fmt.Errorf("%s is not a directory", dir)
	}
	pages := catalogdocs.Pages(steps)
	for name := range pages {
		if generated, err := isGenerated(filepath.Join(dir, name)); err == nil && !generated {
			return 0, fmt.Errorf("%s exists and was not written by catalog --docs; move it or choose another directory", filepath.Join(dir, name))
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if _, keep := pages[e.Name()]; keep || e.IsDir() || filepath.Ext(e.Name()) != ".md" {
			continue
		}
		if generated, err := isGenerated(path); err == nil && generated {
			if err := os.Remove(path); err != nil {
				return 0, err
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(pages)) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(pages[name]), 0o644); err != nil {
			return 0, err
		}
	}
	return len(pages) - 1, nil
}

// isGenerated reports whether the file at path starts with docsMarker.
func isGenerated(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	return bytes.HasPrefix(data, []byte(docsMarker)), nil
}
