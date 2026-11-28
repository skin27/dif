package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"dif/api"
	"dif/internal/dilsyntax"
)

type Document struct {
	Name       string
	Data       []byte
	Info       *api.FlowInfo
	Program    *api.PreparedProgram
	path       string
	discovered bool
}

// Resolve reads immutable snapshots. URLs are labeled by index so diagnostics
// never expose credentials, signed query strings or remote response bodies.
func Resolve(ctx context.Context, o Options) ([]Document, error) {
	return resolveContext(ctx, o, resolveMode{})
}

// resolveContext is resolveInputs bounded by ctx, also while a read blocks.
func resolveContext(ctx context.Context, o Options, mode resolveMode) ([]Document, error) {
	type resolution struct {
		docs []Document
		err  error
	}
	done := make(chan resolution, 1)
	go func() {
		docs, err := resolveInputs(ctx, o, http.DefaultTransport, mode)
		done <- resolution{docs, err}
	}()
	select {
	case result := <-done:
		return result.docs, result.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func resolve(ctx context.Context, o Options, transport http.RoundTripper) ([]Document, error) {
	return resolveInputs(ctx, o, transport, resolveMode{})
}

// resolveMode is how a watching service resolves its inputs; the zero value
// is how every other caller does.
type resolveMode struct {
	// allowEmpty makes an empty directory, and no documents at all, a valid
	// result: no documents and no error.
	allowEmpty bool
	// skipMissing skips a file that is gone when it is opened, as one deleted
	// between two looks at the files is.
	skipMissing bool
	// remote are the URL documents fetched at startup: they are used again
	// instead of fetched again.
	remote []Document
}

// visibleFlowFile reports whether a directory entry with this name is loaded
// as a flow document: a visible .json or .dil file.
func visibleFlowFile(name string) bool {
	ext := filepath.Ext(name)
	return !strings.HasPrefix(name, ".") && (ext == ".json" || ext == dilsyntax.Ext)
}

func resolveInputs(ctx context.Context, o Options, transport http.RoundTripper, mode resolveMode) ([]Document, error) {
	paths := append([]string(nil), o.Files...)
	explicitCount := len(paths)
	for _, dir := range o.Dirs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read flow directory: %w", err)
		}
		n := len(paths)
		for _, e := range entries {
			if !visibleFlowFile(e.Name()) {
				continue
			}
			// Follow visible ConfigMap projection symlinks, but never directories.
			path := filepath.Join(dir, e.Name())
			info, err := os.Stat(path)
			if err != nil && mode.skipMissing && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("stat flow file: %w", err)
			}
			if info.Mode().IsRegular() {
				paths = append(paths, path)
			}
		}
		if len(paths) == n && !mode.allowEmpty {
			return nil, fmt.Errorf("flow directory %q contains no visible .json or .dil files", dir)
		}
	}
	var docs []Document
	for index, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if filepath.Ext(path) == "" {
			path += ".json"
		}
		f, err := os.Open(path)
		if err != nil && mode.skipMissing && errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			f.Close()
			return nil, fmt.Errorf("flow %q must be a regular file", path)
		}
		data, err := readBounded(f, o.MaxBytes)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("flow %q: %w", path, err)
		}
		docs = append(docs, Document{Name: path, Data: data, path: path, discovered: index >= explicitCount})
	}
	client := &http.Client{Transport: transport, Timeout: duration(o.FetchTimeout), CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		if req.URL.Scheme != "https" || req.URL.User != nil {
			return errors.New("unsafe redirect")
		}
		if len(via) > 0 && req.URL.Host != via[0].URL.Host {
			return errors.New("cross-host redirects are disabled")
		}
		return nil
	}}
	for _, d := range mode.remote {
		docs = append(docs, Document{Name: d.Name, Data: d.Data})
	}
	for i, raw := range o.URLs {
		if mode.remote != nil {
			break
		}
		name := fmt.Sprintf("URL #%d", i+1)
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("%s must be an HTTPS raw document URL without userinfo or fragment", name)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("%s is invalid", name)
		}
		req.Header.Set("Accept", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("%s fetch failed (network, TLS, redirect or timeout)", name)
		}
		if res.StatusCode != http.StatusOK {
			res.Body.Close()
			return nil, fmt.Errorf("%s returned HTTP %d", name, res.StatusCode)
		}
		data, err := readBounded(res.Body, o.MaxBytes)
		res.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if o.SHA256 != "" {
			want, err := hex.DecodeString(o.SHA256)
			got := sha256.Sum256(data)
			if err != nil || len(want) != len(got) || !strings.EqualFold(o.SHA256, hex.EncodeToString(got[:])) {
				return nil, fmt.Errorf("%s SHA-256 mismatch or invalid digest", name)
			}
		}
		docs = append(docs, Document{Name: name, Data: data})
	}
	if len(docs) == 0 {
		if mode.allowEmpty {
			return nil, nil
		}
		return nil, errors.New("no flow documents")
	}
	sources := make([]api.ProgramSource, 0, len(docs))
	for _, d := range docs {
		sources = append(sources, api.ProgramSource{Name: d.Name, Path: d.path, Data: d.Data, Discovered: d.discovered})
	}
	prepared, err := api.PrepareProgram(ctx, sources, api.ProgramLimits{MaxBytes: o.MaxBytes, Mapping: o.MappingLimits})
	if err != nil {
		return nil, fmt.Errorf("static validation failed: %w", err)
	}
	if err := prepared.CheckFlowLinks(nil); err != nil {
		return nil, err
	}
	info := prepared.Info()
	for i := range docs {
		docs[i].Program = prepared
		for _, f := range info.Flows {
			if f.Origin == docs[i].Name {
				docs[i].Info = f.Flow
				break
			}
		}
	}
	return docs, nil
}

func readBounded(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.New("document read failed")
	}
	if int64(len(data)) > limit {
		return nil, errors.New("document exceeds max-bytes")
	}
	return data, nil
}
