package api

import (
	"os"

	"dif/internal/dilformat"
)

// readDocument reads a DIL document from path in JSON, .dil text, YAML, or XML
// and lowers it to DIL JSON.
func readDocument(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return dilformat.ToJSON(path, path, data)
}
