package history

import (
	"strconv"
	"unicode/utf8"
)

// A record is written for every step of every message, so its JSON is put
// together by hand here instead of through reflection. What these functions
// write is what encoding/json reads back into a meta and a list of changes;
// the tests hold them to that.

// appendJSON appends m as JSON, as its struct tags say, leaving out what is
// empty.
func (m *meta) appendJSON(b []byte) []byte {
	b = append(b, `{"st":`...)
	b = appendJSONString(b, m.Status)
	b = appendText(b, "m", m.Message)
	b = appendText(b, "c", m.Corr)
	b = appendText(b, "ca", m.Cause)
	b = appendText(b, "tr", m.Trace)
	b = appendText(b, "f", m.Flow)
	b = appendText(b, "fv", m.Version)
	b = appendText(b, "s", m.Step)
	b = appendText(b, "k", m.Kind)
	b = appendText(b, "u", m.Scheme)
	if m.Link != nil {
		b = append(b, `,"l":`...)
		b = strconv.AppendInt(b, int64(*m.Link), 10)
	}
	b = appendNumber(b, "t", m.Time)
	b = appendNumber(b, "d", m.Duration)
	b = appendText(b, "x", m.Exec)
	b = appendText(b, "p", m.Parent)
	if len(m.Joins) > 0 {
		b = append(b, `,"j":[`...)
		for i, j := range m.Joins {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendJSONString(b, j)
		}
		b = append(b, ']')
	}
	b = appendText(b, "e", m.Error)
	b = appendText(b, "ec", m.Class)
	b = appendText(b, "h", m.Handler)
	b = appendNumber(b, "a", int64(m.Attempts))
	if m.Detached {
		b = append(b, `,"dt":true`...)
	}
	b = appendText(b, "nt", m.Note)
	if m.Full {
		b = append(b, `,"full":true`...)
	}
	b = appendNumber(b, "dp", int64(m.Depth))
	if m.Number != 0 {
		b = append(b, `,"n":`...)
		b = strconv.AppendUint(b, m.Number, 10)
	}
	b = appendNumber(b, "v", int64(m.Format))
	return append(b, '}')
}

func appendText(b []byte, key, value string) []byte {
	if value == "" {
		return b
	}
	b = append(b, ',', '"')
	b = append(b, key...)
	b = append(b, '"', ':')
	return appendJSONString(b, value)
}

func appendNumber(b []byte, key string, n int64) []byte {
	if n == 0 {
		return b
	}
	b = append(b, ',', '"')
	b = append(b, key...)
	b = append(b, '"', ':')
	return strconv.AppendInt(b, n, 10)
}

// appendChanges appends cs as JSON: the data of a frame.
func appendChanges(b []byte, cs []change) []byte {
	b = append(b, '[')
	for i, c := range cs {
		if i > 0 {
			b = append(b, ',')
		}
		b = appendChange(b, c)
	}
	return append(b, ']')
}

// appendChange appends one change as JSON, matching change's struct tags.
func appendChange(b []byte, c change) []byte {
	b = append(b, `{"k":`...)
	b = appendJSONString(b, c.Key)
	b = append(b, `,"o":`...)
	b = appendJSONString(b, c.Op)
	b = appendText(b, "f", c.Format)
	if len(c.Value) > 0 {
		b = append(b, `,"v":`...)
		b = append(b, c.Value...) // already JSON
	}
	if len(c.Patch) > 0 {
		b = append(b, `,"p":[`...)
		for i, p := range c.Patch {
			if i > 0 {
				b = append(b, ',')
			}
			b = append(b, `{"p":`...)
			b = appendJSONString(b, p.Path)
			b = append(b, `,"o":`...)
			b = appendJSONString(b, p.Op)
			if len(p.Value) > 0 {
				b = append(b, `,"v":`...)
				b = append(b, p.Value...) // already JSON
			}
			b = append(b, '}')
		}
		b = append(b, ']')
	}
	b = appendText(b, "x", c.Omitted)
	b = appendNumber(b, "z", c.Size)
	return append(b, '}')
}

const hexDigits = "0123456789abcdef"

// appendJSONString appends s as a JSON string. Bytes that are not UTF-8
// become U+FFFD, as encoding/json makes them.
func appendJSONString(b []byte, s string) []byte {
	b = append(b, '"')
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			b = append(b, s[start:i]...)
			switch c {
			case '"', '\\':
				b = append(b, '\\', c)
			case '\n':
				b = append(b, '\\', 'n')
			case '\r':
				b = append(b, '\\', 'r')
			case '\t':
				b = append(b, '\\', 't')
			default:
				b = append(b, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b = append(b, s[start:i]...)
			b = append(b, `�`...)
			i += size
			start = i
			continue
		}
		i += size
	}
	b = append(b, s[start:]...)
	return append(b, '"')
}
