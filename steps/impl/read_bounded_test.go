package impl

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"dif/message"
	stepdef "dif/steps/definition"
)

func TestReadBounded(t *testing.T) {
	broken := errors.New("connection reset")
	tests := []struct {
		name    string
		r       io.Reader
		want    string // the content read; "" with an error
		wantErr string
	}{
		{"under the limit", strings.NewReader("abc"), "abc", ""},
		{"at the limit", strings.NewReader("abcd"), "abcd", ""},
		{"empty", strings.NewReader(""), "", ""},
		{"over the limit", strings.NewReader("abcde-secret"), "", "the thing is larger than 4 bytes"},
		{"a reader that fails", iotest.ErrReader(broken), "", "connection reset"},
		{"a reader that fails after some data", io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(broken)), "", "connection reset"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readBounded(tt.r, 4, "the thing")
			if tt.wantErr == "" {
				if err != nil || string(got) != tt.want {
					t.Fatalf("readBounded = %q, %v; want %q", got, err, tt.want)
				}
				return
			}
			if err == nil || err.Error() != tt.wantErr || got != nil {
				t.Fatalf("readBounded = %q, %v; want error %q", got, err, tt.wantErr)
			}
			if tt.name == "a reader that fails" && !errors.Is(err, broken) {
				t.Errorf("err = %v, want the reader's error", err)
			}
		})
	}
}

func TestReadFileBounded(t *testing.T) {
	dir := t.TempDir()
	small, exact, large := filepath.Join(dir, "small"), filepath.Join(dir, "exact"), filepath.Join(dir, "large")
	write(t, small, "abc")
	write(t, exact, "abcd")
	write(t, large, "abcde-secret")
	tests := []struct {
		path, want, wantErr string
	}{
		{small, "abc", ""},
		{exact, "abcd", ""},
		{large, "", "file " + large + " is larger than 4 bytes"},
		{filepath.Join(dir, "missing"), "", "missing"},
	}
	for _, tt := range tests {
		got, err := readFileBounded(tt.path, 4)
		if tt.wantErr == "" {
			if err != nil || string(got) != tt.want {
				t.Errorf("%s: %q, %v; want %q", tt.path, got, err, tt.want)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tt.wantErr) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: err = %v, want %q without the content", tt.path, err, tt.wantErr)
		}
	}
}

// TestFileSourceRefusesALargeFile checks that a file over the limit takes the
// path of a file the source cannot read: the source stops with the error and
// the file stays where it is.
func TestFileSourceRefusesALargeFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.txt"), "A")
	write(t, filepath.Join(dir, "b.txt"), "too large")
	src := fileSource{dir: dir, delay: 5 * time.Millisecond, maxSize: 4}

	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := src.Run(ctx, func(m message.Message, _ func(message.Message, error)) error {
		got = append(got, m[FileName].(string))
		return nil
	})
	want := "file " + filepath.Join(dir, "b.txt") + " is larger than 4 bytes"
	if err == nil || err.Error() != want {
		t.Fatalf("source stopped with %v, want %s", err, want)
	}
	if len(got) != 1 || got[0] != "a.txt" {
		t.Errorf("messages = %v, want a.txt only", got)
	}
	if !exists(filepath.Join(dir, "b.txt")) {
		t.Error("the large file was consumed")
	}
}

func TestFileEnrichRefusesALargeFile(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "a.txt"), "too large")
	a := fileEnrichAction{files: fileSource{dir: dir, delete: true, maxSize: 4}}
	_, err := a.Process(context.Background(), message.New("old"))
	if want := "file " + filepath.Join(dir, "a.txt") + " is larger than 4 bytes"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
	if !exists(filepath.Join(dir, "a.txt")) {
		t.Error("the large file was deleted")
	}
}

func TestFileStepsReadUpToMaxFileSize(t *testing.T) {
	dir := t.TempDir()
	src := mustProcessor(t, stepdef.Source, "file:"+dir, map[string]any{"initialDelay": 0.0, "delay": 5.0})
	enrich, err := newFileEnrichAction("", map[string]any{"path": dir, "fileName": "", "recursive": false, "delete": false, "binary": false, "charset": "UTF-8", "include": "", "exclude": ""})
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := src.(fileSource); !ok || s.maxSize != maxFileSize {
		t.Errorf("file source = %#v, want maxSize %d", src, maxFileSize)
	}
	if a := enrich.(fileEnrichAction); a.files.maxSize != maxFileSize {
		t.Errorf("fileenrich maxSize = %d, want %d", a.files.maxSize, maxFileSize)
	}
}

func TestMailWordIsBounded(t *testing.T) {
	word := func(n int) string { return "=?windows-1252?q?" + strings.Repeat("a", n) + "=E9?=" }
	if got := decodeMailWord(word(3)); got != "aaaé" {
		t.Errorf("small word = %q, want aaaé", got)
	}
	// A word over the limit is not decoded: the header keeps it as it came.
	long := word(maxMailWord)
	if got := decodeMailWord(long); got != long {
		t.Errorf("word over %d bytes was decoded", maxMailWord)
	}
}

func TestEnrichZipBoundsAnEntry(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("bomb.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, maxBodySize+1)); err != nil { // zeros: a small archive
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := newRouter(t, stepdef.Router, "enrich", map[string]any{"enrichType": "zip"}, enrichLinks...)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.(enrichRouter).mergeZip(context.Background(), message.New(buf.Bytes()), message.New("extra"))
	if want := "zip entry bomb.bin is larger than 33554432 bytes"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %s", err, want)
	}
}
