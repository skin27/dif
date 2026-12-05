package impl

import (
	"fmt"
	"io"
	"os"
)

// maxFileSize limits the files DIF reads whole into a message, local or
// remote, as maxBodySize limits HTTP bodies.
const maxFileSize = 256 << 20

// readBounded reads r to its end, at most limit bytes. More is an error that
// names what was read and the limit, never the content; an error of r is
// returned as it is.
func readBounded(r io.Reader, limit int64, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, tooLarge(what, limit)
	}
	return data, nil
}

// readFileBounded reads the file at path, of at most limit bytes. A file that
// is larger by its size is refused before it is read.
func readFileBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	what := "file " + path
	if fi.Size() > limit {
		return nil, tooLarge(what, limit)
	}
	return readBounded(f, limit, what) // it may have grown since
}

func tooLarge(what string, limit int64) error {
	return fmt.Errorf("%s is larger than %d bytes", what, limit)
}
