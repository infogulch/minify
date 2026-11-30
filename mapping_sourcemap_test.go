package minify

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
)

func TestAppendVLQ(t *testing.T) {
	// Common Source Map VLQ test vectors.
	cases := []struct {
		v    int
		want string
	}{
		{0, "A"},
		{1, "C"},
		{-1, "D"},
		{2, "E"},
		{15, "e"},
		{16, "gB"},
		{1024, "ggC"},
	}
	for _, tc := range cases {
		got := string(appendVLQ(nil, tc.v))
		if got != tc.want {
			t.Errorf("appendVLQ(%d)=%q want %q", tc.v, got, tc.want)
		}
		n, rest := decodeVLQ([]byte(got))
		if n != tc.v || len(rest) != 0 {
			t.Errorf("decode VLQ(%d): got %d rest %q", tc.v, n, rest)
		}
	}
}

func TestUTF16Count(t *testing.T) {
	if n := utf16Count([]byte("abc")); n != 3 {
		t.Errorf("ascii: %d", n)
	}
	// U+1F600 😀 is one rune, two UTF-16 code units.
	if n := utf16Count([]byte("a😀b")); n != 4 {
		t.Errorf("emoji: %d want 4", n)
	}
}

func TestLineCursorUTF16(t *testing.T) {
	text := []byte("ab\nc😀d\nef")
	starts := lineStarts(text)
	cur := newLineCursor(text, starts)

	check := func(off, wantLine, wantCol int) {
		t.Helper()
		line, col := cur.at(off)
		if line != wantLine || col != wantCol {
			t.Errorf("cur.at(%d) = %d:%d, want %d:%d", off, line, col, wantLine, wantCol)
		}
	}
	check(0, 0, 0)
	check(3, 1, 0) // start of line 2
	check(4, 1, 1) // after 'c' (start of 4-byte emoji)
	// Every mid-rune continuation byte inside 😀 snaps to its start (monotonic, never drops).
	check(5, 1, 1)
	check(6, 1, 1)
	check(7, 1, 1)
	emojiEnd := 4 + len("😀")
	check(emojiEnd, 1, 3) // surrogate pair = 2 UTF-16 code units
	check(len(text)-1, 2, 1)
	// Backward jumps onto line 2 (before and after emoji) and line 0.
	check(emojiEnd, 1, 3)
	check(4, 1, 1)
	check(0, 0, 0)
}

func TestWriteSourceMapValidationAndNoHTMLEscape(t *testing.T) {
	m := New()
	m.AddFunc("dummy/copy", func(_ *M, w io.Writer, r io.Reader, _ map[string]string) error {
		return writeReaderBytes(w, r)
	})
	m.AddFunc("dummy/empty", func(_ *M, _ io.Writer, _ io.Reader, _ map[string]string) error {
		return nil
	})

	// Nil receiver errors.
	var nix *Index
	if _, err := nix.SourceMap(nil, nil, SourceMapOptions{}); err == nil {
		t.Fatal("expected error for nil Index")
	}

	// Non-empty input minifying to empty output still validates lengths.
	src := []byte("<script>&</script>")
	outEmpty, ixEmpty, err := m.BytesMapped("dummy/empty", src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ixEmpty.SourceMap(nil, outEmpty, SourceMapOptions{}); err == nil {
		t.Fatal("expected error for mismatched original length when outLen==0")
	}
	if _, err := ixEmpty.SourceMap(src, []byte("x"), SourceMapOptions{}); err == nil {
		t.Fatal("expected error for mismatched minified length when outLen==0")
	}
	rawEmpty, err := ixEmpty.SourceMap(src, outEmpty, SourceMapOptions{IncludeContent: true})
	if err != nil {
		t.Fatal(err)
	}
	// HTML characters in sourcesContent must not be \u003c-escaped.
	if !bytes.Contains(rawEmpty, src) {
		t.Fatalf("sourcesContent was HTML-escaped: %s", rawEmpty)
	}

	// Normal non-empty length mismatch errors.
	out, ix, err := m.BytesMapped("dummy/copy", src)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ix.SourceMap([]byte("hi"), out, SourceMapOptions{}); err == nil {
		t.Fatal("expected error for mismatched original length")
	}
	if _, err := ix.SourceMap(src, []byte("hi"), SourceMapOptions{}); err == nil {
		t.Fatal("expected error for mismatched minified length")
	}
}

func TestSourceMapIdentityCopy(t *testing.T) {
	m := New()
	m.AddFunc("dummy/copy", func(_ *M, w io.Writer, r io.Reader, _ map[string]string) error {
		return writeReaderBytes(w, r)
	})

	src := []byte("hello\nworld")
	out, ix, err := m.BytesMapped("dummy/copy", src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, src) {
		t.Fatalf("copy changed bytes: %q vs %q", out, src)
	}

	raw, err := ix.SourceMap(src, out, SourceMapOptions{
		File:           "out.txt",
		Source:         "in.txt",
		IncludeContent: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	var doc struct {
		Version        int      `json:"version"`
		File           string   `json:"file"`
		Sources        []string `json:"sources"`
		SourcesContent []string `json:"sourcesContent"`
		Names          []string `json:"names"`
		Mappings       string   `json:"mappings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != 3 {
		t.Errorf("version %d", doc.Version)
	}
	if doc.File != "out.txt" || len(doc.Sources) != 1 || doc.Sources[0] != "in.txt" {
		t.Errorf("envelope: file=%q sources=%v", doc.File, doc.Sources)
	}
	if len(doc.SourcesContent) != 1 || doc.SourcesContent[0] != string(src) {
		t.Errorf("sourcesContent missing")
	}
	if len(doc.Names) != 0 {
		t.Errorf("names should be empty: %v", doc.Names)
	}

	points := decodeMappings(doc.Mappings)
	if len(points) == 0 {
		t.Fatalf("no mapping points; mappings=%q", doc.Mappings)
	}
	for _, p := range points {
		if p.genLine != p.origLine || p.genCol != p.origCol {
			t.Errorf("identity map drift: gen %d:%d → orig %d:%d",
				p.genLine, p.genCol, p.origLine, p.origCol)
		}
	}

	for g := 0; g < len(out); g++ {
		loc, exact, err := ix.Original(g)
		if err != nil || !exact {
			t.Fatalf("Original(%d): exact=%v err=%v", g, exact, err)
		}
		if loc.Offset != g {
			t.Fatalf("Original(%d).Offset=%d", g, loc.Offset)
		}
	}
}

func TestSourceMapCRLFSplitAcrossWrites(t *testing.T) {
	pristine := []byte("a\r\nb")
	working := append([]byte(nil), pristine...)
	var out bytes.Buffer
	tw := newTrackingWriter(&out, working, pristine)
	if _, err := tw.Write([]byte("a\r")); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte("\nb")); err != nil {
		t.Fatal(err)
	}
	ix := tw.finish(len(pristine))
	minified := out.Bytes()

	raw, err := ix.SourceMap(pristine, minified, SourceMapOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Mappings string `json:"mappings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, p := range decodeMappings(doc.Mappings) {
		if p.genLine > 1 {
			t.Fatalf("unexpected genLine %d; mappings=%q", p.genLine, doc.Mappings)
		}
	}
}

func TestSourceMapClaimOnceMultiEmit(t *testing.T) {
	pristine := []byte("function f(name){return name+name}")
	working := make([]byte, len(pristine), len(pristine)+1)
	copy(working, pristine)

	var out bytes.Buffer
	tw := newTrackingWriter(&out, working, pristine)
	if _, err := tw.Write(working); err != nil {
		t.Fatal(err)
	}
	// Re-emit shared "name" slice → non-exact under claim-once.
	if _, err := tw.Write(working[11:15]); err != nil {
		t.Fatal(err)
	}
	ix := tw.finish(len(pristine))
	minified := out.Bytes()

	raw, err := ix.SourceMap(pristine, minified, SourceMapOptions{
		File:           "f.min.js",
		Source:         "f.js",
		IncludeContent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(raw) {
		t.Fatalf("invalid JSON: %s", raw)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["mappings"] == "" {
		t.Fatal("empty mappings")
	}
	a := ix.AuditSegments(pristine, minified)
	if a.GenIssues > 0 || a.ExactOverlaps > 0 {
		t.Fatalf("audit failed:\n%s", a.Report)
	}
}

// --- test-only VLQ / mappings decode ---

func decodeVLQ(b []byte) (int, []byte) {
	var u uint32
	var shift uint
	for len(b) > 0 {
		c := b[0]
		b = b[1:]
		idx := strings.IndexByte(vlqBase64, c)
		if idx < 0 {
			return 0, b
		}
		digit := uint32(idx)
		u |= (digit & 31) << shift
		shift += 5
		if digit&32 == 0 {
			break
		}
	}
	if u&1 != 0 {
		return -int(u >> 1), b
	}
	return int(u >> 1), b
}

type decodedPoint struct {
	genLine, genCol   int
	origLine, origCol int
	sourceIdx         int
}

func decodeMappings(mappings string) []decodedPoint {
	var points []decodedPoint
	genLine := 0
	genCol := 0
	srcIdx := 0
	origLine := 0
	origCol := 0
	b := []byte(mappings)
	for len(b) > 0 {
		if b[0] == ';' {
			genLine++
			genCol = 0
			b = b[1:]
			continue
		}
		if b[0] == ',' {
			b = b[1:]
			continue
		}
		var v int
		v, b = decodeVLQ(b)
		genCol += v
		if len(b) == 0 || b[0] == ';' || b[0] == ',' {
			points = append(points, decodedPoint{genLine: genLine, genCol: genCol})
			continue
		}
		v, b = decodeVLQ(b)
		srcIdx += v
		v, b = decodeVLQ(b)
		origLine += v
		v, b = decodeVLQ(b)
		origCol += v
		if len(b) > 0 && b[0] != ';' && b[0] != ',' {
			_, b = decodeVLQ(b)
		}
		points = append(points, decodedPoint{
			genLine: genLine, genCol: genCol,
			origLine: origLine, origCol: origCol,
			sourceIdx: srcIdx,
		})
	}
	return points
}
