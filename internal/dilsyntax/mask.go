package dilsyntax

import (
	"strings"
	"unicode/utf8"
)

// Masked is what MaskedLine puts in place of hidden text.
const Masked = "…"

// MaskedLine returns line (from 1) of DIL text src with everything that may be
// a credential hidden, for showing the line in a diagnostic: the contents of
// every string (quoted or raw, also the lines of a raw string that spans
// several), every word that contains @ (such as user@host in a URI) and the
// text of comments are each replaced by Masked. It reads the text as the
// lexer does, but never fails, so it also shows a line with a syntax error.
//
// cols maps the columns of the line to those of the masked line: cols[c-1] is
// where column c of the line is in it (hidden text maps to its Masked), and
// the last element is the column after its end. ok is false when src has no
// such line.
func MaskedLine(src []byte, line int) (text string, cols []int, ok bool) {
	s := strings.TrimPrefix(string(src), "\xef\xbb\xbf")
	var b strings.Builder
	out := 0 // characters written to b
	emit := func(t string) {
		b.WriteString(t)
		out += utf8.RuneCountInString(t)
	}
	const (
		normal = iota
		quoted
		raw
		comment
	)
	state, quote := normal, rune(0)
	masked := false // Masked was written for the current hidden text on this line
	cur := 1
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == '\n' {
			if cur == line {
				break
			}
			cur++
			i += n
			if state == quoted || state == comment {
				state = normal // a quoted string ends on its line; the lexer reports it
			}
			masked = false
			continue
		}
		on := cur == line
		switch state {
		case normal:
			switch {
			case r == '"' || r == '\'' || r == '`':
				if r == '`' {
					state = raw
				} else {
					state, quote = quoted, r
				}
				masked = false
				if on {
					cols = append(cols, out+1)
					emit(string(r))
				}
				i += n
				continue
			case r == '#':
				state, masked = comment, false
				if on {
					cols = append(cols, out+1)
					emit("#")
				}
				i += n
				continue
			case strings.HasPrefix(s[i:], "->"):
				if on {
					cols = append(cols, out+1, out+2)
					emit("->")
				}
				i += 2
				continue
			case strings.HasPrefix(s[i:], "-["):
				if on {
					cols = append(cols, out+1, out+2)
					emit("-[")
				}
				i += 2
				continue
			case isWordRune(r):
				j := i
				for j < len(s) {
					w, m := utf8.DecodeRuneInString(s[j:])
					if !isWordRune(w) || strings.HasPrefix(s[j:], "->") || strings.HasPrefix(s[j:], "-[") {
						break
					}
					j += m
				}
				word := s[i:j]
				if on {
					if strings.Contains(word, "@") {
						for range utf8.RuneCountInString(word) {
							cols = append(cols, out+1)
						}
						emit(Masked)
					} else {
						for range utf8.RuneCountInString(word) {
							cols = append(cols, out+1)
							out++
						}
						b.WriteString(word)
					}
				}
				i = j
				continue
			}
			if on && r != '\r' {
				cols = append(cols, out+1)
				emit(string(r))
			}
		case quoted:
			end := r == quote
			if r == '\\' && i+n < len(s) && s[i+n] != '\n' {
				_, m := utf8.DecodeRuneInString(s[i+n:])
				if on {
					cols = append(cols, hide(&masked, &out, emit)...)
					cols = append(cols, cols[len(cols)-1])
				}
				i += n + m
				continue
			}
			if end {
				state = normal
				if on {
					cols = append(cols, out+1)
					emit(string(r))
				}
			} else if on {
				cols = append(cols, hide(&masked, &out, emit)...)
			}
		case raw:
			if r == '`' {
				state = normal
				if on {
					cols = append(cols, out+1)
					emit("`")
				}
			} else if on && r != '\r' {
				cols = append(cols, hide(&masked, &out, emit)...)
			}
		case comment:
			if on && r != '\r' {
				if !masked {
					emit(" ")
				}
				cols = append(cols, hide(&masked, &out, emit)...)
			}
		}
		i += n
	}
	if cur != line {
		return "", nil, false
	}
	return b.String(), append(cols, out+1), true
}

// hide writes Masked once for a stretch of hidden text and returns the column
// in the masked line of one hidden character.
func hide(masked *bool, out *int, emit func(string)) []int {
	if !*masked {
		*masked = true
		emit(Masked)
	}
	return []int{*out}
}
