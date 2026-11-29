package cli

import (
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"dif/api"
	"dif/internal/dilsyntax"
)

// diagnosticsOf returns the diagnostics of the static checks of a program, by
// the input path of the document that defines the flow. Those of a flow from
// a document that is no input (an import) go with the first path.
func diagnosticsOf(info *api.ProgramInfo, paths []string) map[string][]api.Diagnostic {
	out := map[string][]api.Diagnostic{}
	if info == nil || len(paths) == 0 {
		return out
	}
	for _, f := range info.Flows {
		if f.Flow == nil || len(f.Flow.Diagnostics) == 0 {
			continue
		}
		path := paths[0]
		for _, p := range paths {
			if p == f.Origin {
				path = p
			}
		}
		out[path] = append(out[path], f.Flow.Diagnostics...)
	}
	// Program-level diagnostics not attached to a specific flow (such as view declarations).
	for _, d := range info.Diagnostics {
		if d.Flow != "" {
			continue
		}
		path := paths[0]
		for _, p := range paths {
			if p == d.File {
				path = p
			}
		}
		out[path] = append(out[path], d)
	}
	return out
}

// verdict tells whether diagnostics fail validation: errors do, and with
// strict warnings too. summary counts them, such as "1 error, 2 warnings".
func verdict(ds []api.Diagnostic, strict bool) (failed bool, summary string) {
	var errors, warnings int
	for _, d := range ds {
		switch d.Severity {
		case api.SeverityError:
			errors++
		case api.SeverityWarning:
			warnings++
		}
	}
	var parts []string
	if errors > 0 {
		parts = append(parts, plural(errors, "error"))
	}
	if warnings > 0 {
		parts = append(parts, plural(warnings, "warning"))
	}
	if n := len(ds) - errors - warnings; n > 0 {
		parts = append(parts, plural(n, "note"))
	}
	return errors > 0 || strict && warnings > 0, strings.Join(parts, ", ")
}

// staticChecksFailed is the error line of a validation the static checks fail.
func staticChecksFailed(strict bool) string {
	if strict {
		return "Error: the static checks found errors or warnings (--strict)"
	}
	return "Error: the static checks found errors"
}

// printValidation writes the text result of validating path: its
// diagnostics (see writeDiagnostics), then whether it is valid.
func printValidation(w io.Writer, path string, ds []api.Diagnostic, strict bool) {
	writeDiagnostics(w, ds, readSource)
	failed, summary := verdict(ds, strict)
	switch {
	case failed:
		fmt.Fprintf(w, "%s: invalid: the static checks found %s\n", path, summary)
	case summary != "":
		fmt.Fprintf(w, "%s: valid (structure and option schemas); the static checks found %s\n", path, summary)
	default:
		fmt.Fprintf(w, "%s: valid (structure and option schemas)\n", path)
	}
}

// readSource reads the DIL text a diagnostic points into.
func readSource(file string) ([]byte, error) { return os.ReadFile(file) }

// writeDiagnostics writes diagnostics as a compiler does. One with a position
// (DIL text) is its line "file:line:col: severity code: message", the line of
// the text it points into with a caret under what it is about, and its hint:
//
//	orders.dil:2:8: error unknown-option: flow orders, step in: rest: unknown option methd
//	    2 |   rest(methd: "…", path: "…") as in
//	      |        ^^^^^
//	   hint: did you mean method?
//
// The text of strings, comments and words with @ is masked (see
// dilsyntax.MaskedLine), so a credential in the file is never shown. One
// without a position (DIL JSON) is its line, indented, and its hint. source
// reads a file; when it fails, the line of text is left out.
func writeDiagnostics(w io.Writer, ds []api.Diagnostic, source func(string) ([]byte, error)) {
	files := map[string][]byte{}
	for _, d := range ds {
		if d.Line <= 0 {
			fmt.Fprintf(w, "  %s\n", d)
			if d.Hint != "" {
				fmt.Fprintf(w, "    hint: %s\n", d.Hint)
			}
			continue
		}
		fmt.Fprintln(w, d)
		src, read := files[d.File]
		if !read && d.File != "" {
			src, _ = source(d.File)
			files[d.File] = src
		}
		if src != nil {
			writeSnippet(w, src, d)
		}
		if d.Hint != "" {
			fmt.Fprintf(w, "   hint: %s\n", d.Hint)
		}
	}
}

// writeSnippet writes the masked line of src that d points into, and a caret
// line under the characters it is about.
func writeSnippet(w io.Writer, src []byte, d api.Diagnostic) {
	text, cols, ok := dilsyntax.MaskedLine(src, d.Line)
	if !ok {
		return
	}
	at := func(col int) int { // the column in the masked line of column col
		return cols[min(max(col, 1), len(cols))-1]
	}
	start := at(d.Col)
	end := at(d.Col + max(d.Length, 1) - 1)
	number := strconv.Itoa(d.Line)
	gutter := strings.Repeat(" ", max(5-len(number), 1))
	fmt.Fprintf(w, "%s%s | %s\n", gutter, number, text)
	// The caret line keeps the tabs of the text before the caret, so it lines up.
	var pad strings.Builder
	for i, r := range []rune(text) {
		if i >= start-1 {
			break
		}
		if r == '\t' {
			pad.WriteRune('\t')
		} else {
			pad.WriteByte(' ')
		}
	}
	for pad.Len() < start-1 { // a column past the end of the line
		pad.WriteByte(' ')
	}
	fmt.Fprintf(w, "%s%s | %s%s\n", gutter, strings.Repeat(" ", len(number)), pad.String(), strings.Repeat("^", max(end-start+1, 1)))
}

// writeFailure writes the result of a validation that failed with err, when
// err carries diagnostics (see api.ErrorDiagnostics): unknown steps, options
// that do not match their schemas, or a syntax error. Text output is the
// diagnostics of each document followed by "path: invalid: ...", and an
// error line on stderr; JSON output is a result per document with its
// diagnostics. paths are the documents given, in order. It returns false,
// writing nothing, for an error without diagnostics.
func writeFailure(stdout, stderr io.Writer, err error, output string, paths []string) bool {
	ds := api.ErrorDiagnostics(err)
	if ds == nil {
		return false
	}
	byFile := map[string][]api.Diagnostic{}
	order := append([]string(nil), paths...)
	for _, d := range ds {
		file := d.File
		if file == "" && len(paths) > 0 {
			file = paths[0]
		}
		if _, seen := byFile[file]; !seen && !slices.Contains(order, file) {
			order = append(order, file)
		}
		byFile[file] = append(byFile[file], d)
	}
	_, summary := verdict(ds, false)
	if output == "json" {
		results := []validationInfo{}
		for _, file := range order {
			results = append(results, validationInfo{Path: file, Valid: false, Error: err.Error(), Diagnostics: byFile[file]})
		}
		writeJSON(stdout, stderr, results)
	} else {
		for _, file := range order {
			if len(byFile[file]) == 0 {
				continue
			}
			writeDiagnostics(stdout, byFile[file], readSource)
			_, s := verdict(byFile[file], false)
			fmt.Fprintf(stdout, "%s: invalid: %s\n", file, s)
		}
	}
	fmt.Fprintf(stderr, "Error: validation found %s\n", summary)
	return true
}

// validationResult is the JSON result of validating path.
func validationResult(path string, ds []api.Diagnostic, strict bool) validationInfo {
	r := validationInfo{Path: path, Valid: true, Diagnostics: ds}
	if failed, summary := verdict(ds, strict); failed {
		r.Valid, r.Error = false, "the static checks found "+summary
	}
	return r
}

// strictFlag removes --strict (or --strict=true|false) from args and returns
// its value; the other arguments are left as they are.
func strictFlag(args []string) (rest []string, strict bool, err error) {
	for i, a := range args {
		if a == "--" {
			return append(rest, args[i:]...), strict, nil
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "strict" {
			rest = append(rest, a)
			continue
		}
		strict = true
		if hasValue {
			if strict, err = strconv.ParseBool(value); err != nil {
				return nil, false, fmt.Errorf("--strict must be true or false")
			}
		}
	}
	return rest, strict, nil
}

// takesValue reports whether a flag takes the next argument as its value: all
// do but boolean flags.
func takesValue(f *flag.Flag) bool {
	b, ok := f.Value.(interface{ IsBoolFlag() bool })
	return !ok || !b.IsBoolFlag()
}
