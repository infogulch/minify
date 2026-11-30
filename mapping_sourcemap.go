package minify

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sort"
	"unicode/utf8"
)

// SourceMapOptions configures Source Map v3 serialization.
type SourceMapOptions struct {
	// File is the optional "file" field (generated file name).
	File string
	// Source is the path recorded in "sources" (defaults to "source").
	Source string
	// SourceRoot is the optional "sourceRoot" field.
	SourceRoot string
	// IncludeContent embeds the original text in "sourcesContent".
	IncludeContent bool
}

// SourceMap returns a Source Map v3 JSON document for this index.
// original and minified must be the texts used to build the index (the Index
// retains neither). See WriteSourceMap.
func (ix *Index) SourceMap(original, minified []byte, opts SourceMapOptions) ([]byte, error) {
	var buf bytes.Buffer
	if err := ix.WriteSourceMap(&buf, original, minified, opts); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// WriteSourceMap writes a Source Map v3 JSON document to w.
//
// Columns are UTF-16 code units (Source Map v3); the Index remains byte-offset
// based. "names" is empty. Each Index segment becomes one map entry (plus an
// entry at each generated line start inside multi-line segments). Mid-segment
// columns are approximate under nearest-previous lookup; use Index.Original for
// slope-1 positions.
func (ix *Index) WriteSourceMap(w io.Writer, original, minified []byte, opts SourceMapOptions) error {
	if ix == nil {
		return errors.New("minify: nil Index")
	}
	if len(original) != ix.srcLen || len(minified) != ix.outLen {
		return errors.New("minify: original or minified length does not match Index")
	}

	srcName := opts.Source
	if srcName == "" {
		srcName = "source"
	}

	doc := sourceMapDoc{
		Version:    3,
		File:       opts.File,
		SourceRoot: opts.SourceRoot,
		Sources:    []string{srcName},
		Names:      []string{},
	}
	if opts.IncludeContent {
		doc.SourcesContent = []string{string(original)}
	}
	if ix.outLen > 0 && len(ix.segs) > 0 {
		doc.Mappings = ix.encodeMappings(original, minified)
	}

	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(doc)
}

type sourceMapDoc struct {
	Version        int      `json:"version"`
	File           string   `json:"file,omitempty"`
	SourceRoot     string   `json:"sourceRoot,omitempty"`
	Sources        []string `json:"sources"`
	SourcesContent []string `json:"sourcesContent,omitempty"`
	Names          []string `json:"names"`
	Mappings       string   `json:"mappings"`
}

func (ix *Index) encodeMappings(original, minified []byte) string {
	origLines := ix.origLines
	if len(origLines) == 0 {
		origLines = lineStarts(original)
	}
	genLines := ix.genLines
	if len(genLines) == 0 {
		genLines = lineStarts(minified)
	}

	genCur := newLineCursor(minified, genLines)
	origCur := newLineCursor(original, origLines)

	b := make([]byte, 0, len(ix.segs)*6)
	prevGenLine := 0
	prevGenCol := 0
	prevOrigLine := 0
	prevOrigCol := 0
	lineHasSeg := false

	emit := func(genOff, origOff int) {
		gl, gc := genCur.at(genOff)
		ol, oc := origCur.at(origOff)
		for prevGenLine < gl {
			b = append(b, ';')
			prevGenLine++
			prevGenCol = 0
			lineHasSeg = false
		}
		if lineHasSeg {
			b = append(b, ',')
		}
		// 4-field segment: genCol, sourceIdx (always 0), origLine, origCol (relative).
		b = appendVLQ(b, gc-prevGenCol)
		b = append(b, 'A') // sourceIdx delta is always 0
		b = appendVLQ(b, ol-prevOrigLine)
		b = appendVLQ(b, oc-prevOrigCol)

		prevGenCol = gc
		prevOrigLine = ol
		prevOrigCol = oc
		lineHasSeg = true
	}

	lineIdx := 0
	for _, s := range ix.segs {
		if s.length <= 0 {
			continue
		}
		emit(s.gen, s.orig)
		segEnd := s.gen + s.length
		for lineIdx < len(genLines) && genLines[lineIdx] <= s.gen {
			lineIdx++
		}
		for lineIdx < len(genLines) && genLines[lineIdx] < segEnd {
			ls := genLines[lineIdx]
			o := s.orig
			if s.exact {
				o = s.orig + (ls - s.gen)
			}
			emit(ls, o)
			lineIdx++
		}
	}

	// Trailing empty lines through last generated line.
	lastLine := len(genLines) - 1
	if lastLine > 0 && genLines[lastLine] >= ix.outLen {
		lastLine--
	}
	for prevGenLine < lastLine {
		b = append(b, ';')
		prevGenLine++
	}
	return string(b)
}

// lineCursor maps byte offsets in text to 0-based (line, UTF-16 column) in
// O(1) amortized time for monotonic offsets and ASCII backward jumps.
type lineCursor struct {
	text       []byte
	lineStarts []int
	line       int // 0-based current line
	pos        int // byte offset within text (always rune-aligned on valid UTF-8)
	col        int // UTF-16 code units from lineStarts[line] to pos
}

func newLineCursor(text []byte, starts []int) lineCursor {
	return lineCursor{text: text, lineStarts: starts}
}

func (c *lineCursor) at(offset int) (line0, colUTF16 int) {
	if offset < 0 {
		offset = 0
	}
	if offset > len(c.text) {
		offset = len(c.text)
	}
	if len(c.lineStarts) == 0 {
		offset = alignRuneStart(c.text, 0, offset)
		if offset >= c.pos {
			c.col += utf16Count(c.text[c.pos:offset])
		} else if c.col == c.pos {
			c.col = offset // pure 1-unit/byte prefix
		} else if c.pos-offset < offset {
			c.col -= utf16Count(c.text[offset:c.pos])
		} else {
			c.col = utf16Count(c.text[:offset])
		}
		c.pos = offset
		return 0, c.col
	}

	start := c.lineStarts[c.line]
	sameLine := offset >= start && (c.line+1 >= len(c.lineStarts) || offset < c.lineStarts[c.line+1])
	if sameLine {
		offset = alignRuneStart(c.text, start, offset)
		if offset >= c.pos {
			c.col += utf16Count(c.text[c.pos:offset])
		} else if c.col == c.pos-start {
			// No multi-byte runes in [start, c.pos): UTF-16 col equals byte offset.
			c.col = offset - start
		} else if c.pos-offset < offset-start {
			c.col -= utf16Count(c.text[offset:c.pos])
		} else {
			c.col = utf16Count(c.text[start:offset])
		}
		c.pos = offset
		return c.line, c.col
	}

	// Next-line fast path; otherwise binary search.
	if c.line+1 < len(c.lineStarts) && offset >= c.lineStarts[c.line+1] &&
		(c.line+2 >= len(c.lineStarts) || offset < c.lineStarts[c.line+2]) {
		c.line++
	} else {
		i := sort.Search(len(c.lineStarts), func(j int) bool {
			return c.lineStarts[j] > offset
		}) - 1
		if i < 0 {
			i = 0
		}
		c.line = i
	}
	start = c.lineStarts[c.line]
	if start > len(c.text) {
		start = len(c.text)
	}
	offset = alignRuneStart(c.text, start, offset)
	c.col = utf16Count(c.text[start:offset])
	c.pos = offset
	return c.line, c.col
}

// alignRuneStart backs off to the start of the enclosing valid UTF-8 rune
// when off lands on a continuation byte, keeping UTF-16 columns monotonic.
func alignRuneStart(b []byte, start, off int) int {
	if off <= start || off >= len(b) || utf8.RuneStart(b[off]) {
		return off
	}
	lo := off - 1
	for lo > start && off-lo < utf8.UTFMax && !utf8.RuneStart(b[lo]) {
		lo--
	}
	if utf8.RuneStart(b[lo]) {
		if r, size := utf8.DecodeRune(b[lo:]); r != utf8.RuneError && lo+size > off {
			return lo
		}
	}
	return off
}

// utf16Count returns the number of UTF-16 code units in b.
func utf16Count(b []byte) int {
	n := 0
	for i := 0; i < len(b); {
		if b[i] < utf8.RuneSelf {
			n++
			i++
			continue
		}
		r, size := utf8.DecodeRune(b[i:])
		if r > 0xFFFF {
			n += 2 // surrogate pair
		} else {
			n++
		}
		i += size
	}
	return n
}

// base64 VLQ alphabet (Source Map v3).
const vlqBase64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

// appendVLQ appends a Base64 VLQ-encoded signed integer (Source Map v3).
func appendVLQ(dst []byte, v int) []byte {
	var u uint64
	if v < 0 {
		u = (-uint64(v))<<1 | 1
	} else {
		u = uint64(v) << 1
	}
	for {
		digit := u & 31
		u >>= 5
		if u > 0 {
			digit |= 32 // continuation
		}
		dst = append(dst, vlqBase64[digit])
		if u == 0 {
			break
		}
	}
	return dst
}
