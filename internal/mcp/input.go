package mcp

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"dif/api"
	flowimpl "dif/flows/impl"
	"dif/internal/dilformat"
)

// --- Input resolution & --root path confinement ---

func (s *Server) resolveInput(source, filename, relPath string) ([]api.ProgramSource, bool, error) {
	hasSource := source != ""
	hasPath := strings.TrimSpace(relPath) != ""
	if hasSource && hasPath {
		return nil, false, errors.New("provide either source or path, not both")
	}
	if !hasSource && !hasPath {
		return nil, false, errors.New("either source or path is required")
	}
	if hasSource {
		name := strings.TrimSpace(filename)
		if name == "" {
			switch dilformat.Detect("", []byte(source)) {
			case dilformat.FormatDIL:
				name = "inline.dil"
			case dilformat.FormatYAML:
				name = "inline.yaml"
			case dilformat.FormatXML:
				name = "inline.xml"
			default:
				name = "inline.json"
			}
		}
		return []api.ProgramSource{{Name: name, Data: []byte(source)}}, false, nil
	}

	resolved, display, err := s.resolveConfinedPath(relPath)
	if err != nil {
		return nil, false, err
	}
	if err := s.checkImportsWithinRoot(resolved, map[string]bool{}); err != nil {
		return nil, false, err
	}
	return []api.ProgramSource{{Name: display, Path: resolved}}, true, nil
}

// checkImportsWithinRoot verifies before PrepareProgram runs that no local
// import (direct or transitive) escapes the configured --root directory.
// Parse/decode errors are ignored so PrepareProgram reports normal diagnostics.
func (s *Server) checkImportsWithinRoot(realPath string, visited map[string]bool) error {
	if visited[realPath] {
		return nil
	}
	visited[realPath] = true

	f, err := os.Open(realPath)
	if err != nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxScannerTokenBytes+1))
	_ = f.Close()
	if err != nil || int64(len(data)) > maxScannerTokenBytes {
		return nil
	}
	compiled, err := dilformat.ToJSON(realPath, realPath, data)
	if err != nil {
		return nil
	}
	doc, err := flowimpl.DecodeDocument(compiled)
	if err != nil {
		return nil
	}
	for _, imp := range doc.Imports() {
		if strings.Contains(imp.Path, "://") || strings.HasPrefix(imp.Path, `\\`) || strings.HasPrefix(imp.Path, "//") {
			continue
		}
		candidate := imp.Path
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(filepath.Dir(realPath), candidate)
		}
		candidate = filepath.Clean(candidate)
		if !isWithinDir(s.rootReal, candidate) {
			return fmt.Errorf("import %q escapes configured --root directory", imp.Path)
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			if !isWithinDir(s.rootReal, resolved) {
				return fmt.Errorf("import %q resolves outside configured --root directory", imp.Path)
			}
			if err := s.checkImportsWithinRoot(resolved, visited); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) resolveConfinedPath(raw string) (realPath, displayName string, err error) {
	if s.root == "" {
		return "", "", errors.New("file path inputs are disabled because --root is not enabled; pass inline source or start dif mcp with --root <dir>")
	}
	cleaned := filepath.Clean(strings.TrimSpace(raw))
	var candidate string
	if filepath.IsAbs(cleaned) {
		candidate = cleaned
	} else {
		candidate = filepath.Join(s.root, cleaned)
	}
	if !isWithinDir(s.root, candidate) {
		return "", "", fmt.Errorf("path %q escapes configured --root directory", raw)
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return "", "", fmt.Errorf("cannot access %q: %w", raw, err)
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("path %q is not a regular file", raw)
	}
	real, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", "", fmt.Errorf("cannot resolve %q: %w", raw, err)
	}
	if !isWithinDir(s.rootReal, real) {
		return "", "", fmt.Errorf("path %q resolves outside configured --root directory", raw)
	}
	rel, err := filepath.Rel(s.rootReal, real)
	if err != nil {
		rel = filepath.Base(real)
	}
	return real, filepath.ToSlash(rel), nil
}

func (s *Server) verifyDocumentsWithinRoot(info *api.ProgramInfo, entrypointName string) error {
	if s.rootReal == "" || info == nil {
		return nil
	}
	for _, doc := range info.Documents {
		if doc.Name == entrypointName {
			continue
		}
		if !isWithinDir(s.rootReal, doc.Name) {
			return fmt.Errorf("imported document %q escapes configured --root directory", filepath.Base(doc.Name))
		}
	}
	return nil
}

// isWithinDir reports whether target lies inside (or equals) base lexically.
// Both base and target must be absolute paths.
func isWithinDir(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}
