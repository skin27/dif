package impl

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"strings"

	"dif/message"
	stepdef "dif/steps/definition"
)

// edifactToXMLAction converts an EDIFACT interchange into structural Smooks-style
// XML. It parses an optional 9-byte UNA service string advice for custom
// delimiters (defaulting to : + . ? ' '), splits segments, elements, and
// components while respecting the release character, and wraps the output in
// <env:unEdifact xmlns:env="urn:org.milyn.edi.unedifact.v41"> with
// <env:interchangeMessage> envelopes around UNH..UNT messages. The structural
// output round-trips cleanly through xmltoedifact.
type edifactToXMLAction struct{}

func newEDIFACTToXMLAction(string, stepdef.Params) (stepdef.Processor, error) {
	return edifactToXMLAction{}, nil
}

type edifactDelims struct {
	compSep byte // default ':'
	elemSep byte // default '+'
	decMark byte // default '.'
	relChar byte // default '?'
	segTerm byte // default '\''
}

var defaultEDIFACTDelims = edifactDelims{
	compSep: ':',
	elemSep: '+',
	decMark: '.',
	relChar: '?',
	segTerm: '\'',
}

func (edifactToXMLAction) Process(_ context.Context, m message.Message) (message.Message, error) {
	raw := string(bytesOf(m[message.Body]))
	// Strip UTF-8 BOM and leading whitespace before checking UNA / segments.
	raw = strings.TrimPrefix(raw, "\xef\xbb\xbf")
	raw = strings.TrimLeft(raw, " \t\r\n")
	if raw == "" {
		return nil, fmt.Errorf("empty EDIFACT body")
	}

	d := defaultEDIFACTDelims
	if strings.HasPrefix(raw, "UNA") {
		if len(raw) < 9 {
			return nil, fmt.Errorf("invalid UNA service string advice: want 9 bytes, got %d", len(raw))
		}
		d = edifactDelims{
			compSep: raw[3],
			elemSep: raw[4],
			decMark: raw[5],
			relChar: raw[6],
			segTerm: raw[8],
		}
		raw = raw[9:]
	}

	segments := splitEDIFACTSegments(raw, d)
	if len(segments) == 0 {
		return nil, fmt.Errorf("no EDIFACT segments found")
	}

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	buf.WriteString(`<env:unEdifact xmlns:env="urn:org.milyn.edi.unedifact.v41">`)

	inMessage := false
	for _, seg := range segments {
		parts := splitEDIFACTField(seg, d.elemSep, d.relChar)
		tag := unescapeEDIFACT(parts[0], d.relChar)
		if !isSegmentTag(tag) {
			return nil, fmt.Errorf("invalid EDIFACT segment tag %q", tag)
		}

		if tag == "UNH" {
			if inMessage {
				buf.WriteString(`</env:interchangeMessage>`)
			}
			buf.WriteString(`<env:interchangeMessage>`)
			inMessage = true
		} else if tag == "UNZ" && inMessage {
			buf.WriteString(`</env:interchangeMessage>`)
			inMessage = false
		}

		if len(parts) == 1 {
			fmt.Fprintf(&buf, "<%s/>", tag)
		} else {
			fmt.Fprintf(&buf, "<%s>", tag)
			for i, elem := range parts[1:] {
				elemTag := fmt.Sprintf("e%d", i+1)
				comps := splitEDIFACTField(elem, d.compSep, d.relChar)
				if len(comps) == 1 {
					val := unescapeEDIFACT(comps[0], d.relChar)
					if val == "" {
						fmt.Fprintf(&buf, "<%s/>", elemTag)
					} else {
						fmt.Fprintf(&buf, "<%s>", elemTag)
						_ = xml.EscapeText(&buf, []byte(val))
						fmt.Fprintf(&buf, "</%s>", elemTag)
					}
				} else {
					fmt.Fprintf(&buf, "<%s>", elemTag)
					for j, comp := range comps {
						compTag := fmt.Sprintf("c%d", j+1)
						val := unescapeEDIFACT(comp, d.relChar)
						if val == "" {
							fmt.Fprintf(&buf, "<%s/>", compTag)
						} else {
							fmt.Fprintf(&buf, "<%s>", compTag)
							_ = xml.EscapeText(&buf, []byte(val))
							fmt.Fprintf(&buf, "</%s>", compTag)
						}
					}
					fmt.Fprintf(&buf, "</%s>", elemTag)
				}
			}
			fmt.Fprintf(&buf, "</%s>", tag)
		}

		if tag == "UNT" && inMessage {
			buf.WriteString(`</env:interchangeMessage>`)
			inMessage = false
		}
	}
	if inMessage {
		buf.WriteString(`</env:interchangeMessage>`)
	}
	buf.WriteString(`</env:unEdifact>`)

	m[message.Body] = buf.String()
	m[message.ContentType] = "application/xml"
	return m, nil
}

// splitEDIFACTSegments splits raw EDIFACT text into raw segment strings
// (preserving release-character escapes so element/component splitting still
// honors them), stripping CR/LF whitespace around segment terminators.
func splitEDIFACTSegments(s string, d edifactDelims) []string {
	var segs []string
	var cur strings.Builder
	started := false

	for i := 0; i < len(s); i++ {
		c := s[i]
		if !started {
			if (c == '\r' || c == '\n' || c == ' ' || c == '\t') && c != d.segTerm {
				continue
			}
		}
		if c == d.relChar && i+1 < len(s) {
			started = true
			cur.WriteByte(c)
			cur.WriteByte(s[i+1])
			i++
			continue
		}
		if c == d.segTerm {
			if started {
				segs = append(segs, cur.String())
				cur.Reset()
				started = false
			}
			continue
		}
		started = true
		cur.WriteByte(c)
	}
	if started {
		if rem := strings.TrimRight(cur.String(), " \t\r\n"); rem != "" {
			segs = append(segs, rem)
		}
	}
	return segs
}

// splitEDIFACTField splits s on unescaped sep bytes, preserving release
// character escapes in each part.
func splitEDIFACTField(s string, sep, rel byte) []string {
	var parts []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == rel && i+1 < len(s) {
			i++
			continue
		}
		if s[i] == sep {
			parts = append(parts, s[start:i])
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// unescapeEDIFACT removes release characters that escape the following byte.
func unescapeEDIFACT(s string, rel byte) string {
	if strings.IndexByte(s, rel) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == rel && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
