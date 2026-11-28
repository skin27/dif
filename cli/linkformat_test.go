package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLILinkFormatDescribeValidateExplainConvertDiagram(t *testing.T) {
	dir := t.TempDir()
	goodPath := filepath.Join(dir, "typed.dil")
	goodSrc := `format OrderIn { mediaType: "application/json" }

flow typed {
  rest(method: "post", path: "/orders") as in
    -[OrderIn]-> content as route {
      when simple "${header.secret} == 'topsecret'" -[json]-> log as rush
      otherwise -[text]-> log as std
    }
}
`
	if err := os.WriteFile(goodPath, []byte(goodSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. dif describe (text)
	var out, errOut bytes.Buffer
	if code := Run([]string{"describe", goodPath}, nil, &out, &errOut); code != 0 {
		t.Fatalf("describe text failed (%d): %s", code, errOut.String())
	}
	descText := out.String()
	for _, want := range []string{"route [OrderIn]", "rush (when) [json]", "std (otherwise) [text]"} {
		if !strings.Contains(descText, want) {
			t.Errorf("describe text missing %q:\n%s", want, descText)
		}
	}
	if strings.Contains(descText, "topsecret") {
		t.Fatalf("describe text leaked expression value:\n%s", descText)
	}

	// 2. dif describe --output json
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"describe", "--output", "json", goodPath}, nil, &out, &errOut); code != 0 {
		t.Fatalf("describe json failed (%d): %s", code, errOut.String())
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("describe json invalid: %v", err)
	}
	if !strings.Contains(out.String(), `"format": "OrderIn"`) || !strings.Contains(out.String(), `"format": "json"`) {
		t.Fatalf("describe json missing link formats:\n%s", out.String())
	}
	if strings.Contains(out.String(), "topsecret") {
		t.Fatalf("describe json leaked expression value:\n%s", out.String())
	}

	// 3. dif diagram
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"diagram", goodPath}, nil, &out, &errOut); code != 0 {
		t.Fatalf("diagram failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `-->|"OrderIn"|`) || !strings.Contains(out.String(), `-->|"when simple · json"|`) {
		t.Fatalf("diagram missing link format labels:\n%s", out.String())
	}

	// 4. dif explain link-format-mismatch
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"explain", "link-format-mismatch"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("explain failed (%d): %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "link-format-mismatch:") {
		t.Fatalf("unexpected explain output: %s", out.String())
	}

	// 5. dif validate catches link-format-mismatch and points caret at the format
	badPath := filepath.Join(dir, "bad.dil")
	badSrc := `flow bad {
  timer:t as in
    -> xmltojson as tojson
    -[xml]-> log as done
}
`
	if err := os.WriteFile(badPath, []byte(badSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"validate", badPath}, nil, &out, &errOut); code == 0 {
		t.Fatalf("validate unexpectedly succeeded:\n%s", out.String())
	}
	valText := out.String()
	if !strings.Contains(valText, "error link-format-mismatch") || !strings.Contains(valText, "^^^") {
		t.Fatalf("validate output missing diagnostic/caret:\n%s", valText)
	}

	// 6. dif convert .dil -> .json -> .dil round-trip
	jsonPath := filepath.Join(dir, "typed.json")
	dil2Path := filepath.Join(dir, "typed2.dil")
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"convert", goodPath, "--to", "json", "--output", jsonPath}, nil, &out, &errOut); code != 0 {
		t.Fatalf("convert to json failed (%d): %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := Run([]string{"convert", jsonPath, "--to", "dil", "--output", dil2Path}, nil, &out, &errOut); code != 0 {
		t.Fatalf("convert to dil failed (%d): %s", code, errOut.String())
	}
	dil2Bytes, err := os.ReadFile(dil2Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(dil2Bytes), "-[OrderIn]->") || !strings.Contains(string(dil2Bytes), "-[json]->") {
		t.Fatalf("converted dil missing link formats:\n%s", dil2Bytes)
	}
}
