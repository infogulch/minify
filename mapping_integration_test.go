package minify_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/html"
	"github.com/tdewolff/minify/v2/js"
	minjson "github.com/tdewolff/minify/v2/json"
	"github.com/tdewolff/minify/v2/svg"
	"github.com/tdewolff/minify/v2/xml"
	"github.com/tdewolff/test"
)

func commonM() *minify.M {
	m := minify.New()
	m.AddFunc("text/css", css.Minify)
	m.AddFunc("text/html", html.Minify)
	m.AddFunc("application/javascript", js.Minify)
	m.AddFunc("text/javascript", js.Minify)
	m.AddFunc("application/json", minjson.Minify)
	m.AddFunc("image/svg+xml", svg.Minify)
	m.AddFunc("text/xml", xml.Minify)
	m.AddFunc("application/xml", xml.Minify)
	return m
}

func assertExactInvariant(t *testing.T, m *minify.M, mediatype string, pristine []byte) {
	t.Helper()
	out, ix, err := m.BytesMapped(mediatype, pristine)
	test.Error(t, err)
	test.That(t, ix != nil)

	for g := 0; g < len(out); g++ {
		loc, exact, err := ix.Original(g)
		test.Error(t, err)
		if !exact {
			if loc.Offset < 0 || loc.Offset > len(pristine) {
				t.Fatalf("%s gen=%d non-exact offset %d out of range [0,%d]", mediatype, g, loc.Offset, len(pristine))
			}
			continue
		}
		if loc.Offset < 0 || loc.Offset >= len(pristine) {
			t.Fatalf("%s gen=%d exact offset %d out of range", mediatype, g, loc.Offset)
		}
		if out[g] != pristine[loc.Offset] {
			t.Fatalf("%s gen=%d exact byte mismatch: minified %q vs original[%d]=%q",
				mediatype, g, out[g], loc.Offset, pristine[loc.Offset])
		}
	}

	_, _, err = ix.Original(len(out))
	test.Error(t, err)
	_, _, err = ix.Original(-1)
	test.T(t, err, minify.ErrOutOfRange)
	_, _, err = ix.Original(len(out) + 1)
	test.T(t, err, minify.ErrOutOfRange)

	a := ix.AuditSegments(pristine, out)
	if a.GenIssues > 0 {
		t.Errorf("%s: gen structural issues:\n%s", mediatype, a.Report)
	}
	// Exact overlaps are correctness issues (multi-emit). Surface them.
	if a.ExactOverlaps > 0 {
		t.Errorf("%s: %d exact orig overlaps (%d bytes):\n%s",
			mediatype, a.ExactOverlaps, a.ExactOverlapB, a.Report)
	}
}

func TestExactInvariantJS(t *testing.T) {
	m := commonM()
	samples := []string{
		`var foo = 1;`,
		`function f(a, b) { return a + b; }`,
		`console.log("hi");`,
		`let x=1;x=2;`,
	}
	for _, s := range samples {
		assertExactInvariant(t, m, "application/javascript", []byte(s))
	}
}

func TestExactInvariantCSS(t *testing.T) {
	m := commonM()
	samples := []string{
		`body { color: red; }`,
		`.foo { margin: 0; padding: 10px; }`,
		`@media screen { a { display: none; } }`,
	}
	for _, s := range samples {
		assertExactInvariant(t, m, "text/css", []byte(s))
	}
}

func TestExactInvariantHTML(t *testing.T) {
	m := commonM()
	samples := []string{
		`<!doctype html><html><head><title>x</title></head><body><p>hi</p></body></html>`,
		`<div class="a"><span>text</span></div>`,
		`<script>var x=1;</script><style>a{color:red}</style>`,
	}
	for _, s := range samples {
		assertExactInvariant(t, m, "text/html", []byte(s))
	}
}

func TestTemplateExactMapping(t *testing.T) {
	m := minify.New()
	m.AddFunc("text/html", (&html.Minifier{TemplateDelims: html.GoTemplateDelims}).Minify)
	m.AddFunc("text/css", css.Minify)
	m.AddFunc("application/javascript", js.Minify)

	const action = "{{.User.Name}}"
	src := []byte(`<!doctype html><html><body><p>Hello ` + action + `!</p></body></html>`)
	origActionOff := bytes.Index(src, []byte(action))
	test.That(t, origActionOff >= 0)

	out, ix, err := m.BytesMapped("text/html", src)
	test.Error(t, err)

	genActionOff := bytes.Index(out, []byte(action))
	if genActionOff < 0 {
		t.Fatalf("template action missing from minified output: %q", out)
	}

	for i := 0; i < len(action); i++ {
		loc, exact, err := ix.Original(genActionOff + i)
		test.Error(t, err)
		if !exact {
			t.Fatalf("expected exact mapping for template byte %d, got loc=%+v", i, loc)
		}
		want := origActionOff + i
		if loc.Offset != want {
			t.Fatalf("template byte %d: got offset %d want %d", i, loc.Offset, want)
		}
	}
}

func TestOriginalForPosition(t *testing.T) {
	m := commonM()
	src := []byte("var a = 1;\nvar b = 2;\n")
	out, ix, err := m.BytesMapped("application/javascript", src)
	test.Error(t, err)
	test.That(t, len(out) > 0)

	loc, _, err := ix.OriginalForPosition(1, 1)
	test.Error(t, err)
	test.That(t, loc.Line >= 1)
	test.That(t, loc.Column >= 1)

	_, _, err = ix.OriginalForPosition(0, 1)
	test.T(t, err, minify.ErrOutOfRange)
}

func TestMinifyMappedJSMatchesBytes(t *testing.T) {
	m := commonM()
	src := []byte(`function f(){ return 1; }`)
	var buf bytes.Buffer
	ix, err := m.MinifyMapped("application/javascript", &buf, src)
	test.Error(t, err)
	test.That(t, ix != nil)

	out2, err := m.Bytes("application/javascript", append([]byte(nil), src...))
	test.Error(t, err)
	test.Bytes(t, buf.Bytes(), out2)
}

func TestSourceMapJSRealMinify(t *testing.T) {
	m := commonM()
	src := []byte("" +
		"function greet(name) {\n" +
		"  return 'hi ' + name + name;\n" +
		"}\n" +
		"greet('world');\n")
	out, ix, err := m.BytesMapped("application/javascript", src)
	test.Error(t, err)

	raw, err := ix.SourceMap(src, out, minify.SourceMapOptions{
		File:           "greet.min.js",
		Source:         "greet.js",
		IncludeContent: true,
	})
	test.Error(t, err)
	if !json.Valid(raw) {
		t.Fatalf("invalid source map JSON: %s", raw)
	}
	var doc struct {
		Version  int      `json:"version"`
		Sources  []string `json:"sources"`
		Names    []string `json:"names"`
		Mappings string   `json:"mappings"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != 3 || doc.Mappings == "" || len(doc.Sources) != 1 {
		t.Fatalf("bad envelope: %+v", doc)
	}
	if len(doc.Names) != 0 {
		t.Fatalf("names should be empty: %v", doc.Names)
	}

	a := ix.AuditSegments(src, out)
	if a.GenIssues > 0 || a.ExactOverlaps > 0 {
		t.Fatalf("audit:\n%s", a.Report)
	}
	t.Logf("out=%q coverage=%.4f", out, ix.Coverage())
}

func TestSourceMapLargeSingleLine(t *testing.T) {
	// Regression for quadratic UTF-16 column scanning on large single-line minified
	// output and on large single-line original JS with out-of-order writes.
	m := commonM()
	cssSrc, err := os.ReadFile(filepath.Join("_benchmarks", "sample_gumby.css"))
	if err != nil {
		t.Fatal(err)
	}
	cssOut, cssIx, err := m.BytesMapped("text/css", cssSrc)
	test.Error(t, err)
	raw, err := cssIx.SourceMap(cssSrc, cssOut, minify.SourceMapOptions{File: "gumby.min.css", Source: "gumby.css"})
	test.Error(t, err)
	if !json.Valid(raw) {
		t.Fatalf("invalid source map JSON")
	}

	// Already-minified single-line JS input with hoisted declarations.
	jsSrc, err := os.ReadFile(filepath.Join("_benchmarks", "sample_moment.js"))
	if err != nil {
		t.Fatal(err)
	}
	singleLineJS, err := m.Bytes("application/javascript", append([]byte(nil), jsSrc...))
	test.Error(t, err)
	jsOut, jsIx, err := m.BytesMapped("application/javascript", singleLineJS)
	test.Error(t, err)
	rawJS, err := jsIx.SourceMap(singleLineJS, jsOut, minify.SourceMapOptions{File: "moment.min.js", Source: "moment.js"})
	test.Error(t, err)
	if !json.Valid(rawJS) {
		t.Fatalf("invalid JS source map JSON")
	}
}

// --- benchmarks corpus ---

func mediatypeForSample(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js":
		return "application/javascript"
	case ".css":
		return "text/css"
	case ".html", ".htm":
		return "text/html"
	case ".json":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".xml":
		return "text/xml"
	default:
		return ""
	}
}

// TestBenchmarksMappingMetrics minifies every _benchmarks sample with mapping,
// checks generated-space structure, and reports exact-orig overlaps (multi-emit).
//
// Exact overlaps are treated as failures: coverage that counts multi-emitted
// exact slices is not trustworthy for occurrence identity.
func TestBenchmarksMappingMetrics(t *testing.T) {
	const dir = "_benchmarks"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}

	m := commonM()

	type row struct {
		name             string
		in, out          int
		cov              float64
		segs             int
		exactB, nonExact int
		genIssues        int
		exactOverlap     int
		exactOverlapB    int
		exactOOO         int
	}
	var rows []row
	var totalOverlap, totalOverlapB, filesWithOverlap int

	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "sample_") {
			continue
		}
		mt := mediatypeForSample(e.Name())
		if mt == "" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if os.Getenv("FULL_CORPUS") == "" {
			if info, err := e.Info(); err == nil && info.Size() > 250_000 {
				continue
			}
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: read: %v", path, err)
			continue
		}

		// Capture loop vars for subtest.
		name, mediatype := e.Name(), mt
		srcCopy := src

		t.Run(name, func(t *testing.T) {
			out, ix, err := m.BytesMapped(mediatype, srcCopy)
			if err != nil {
				t.Fatalf("BytesMapped: %v", err)
			}
			a := ix.AuditSegments(srcCopy, out)

			r := row{
				name:          name,
				in:            len(srcCopy),
				out:           len(out),
				cov:           ix.Coverage(),
				segs:          a.SegCount,
				exactB:        a.ExactBytes,
				nonExact:      a.NonExactBytes,
				genIssues:     a.GenIssues,
				exactOverlap:  a.ExactOverlaps,
				exactOverlapB: a.ExactOverlapB,
				exactOOO:      a.ExactOutOfOrder,
			}
			rows = append(rows, r)

			if a.GenIssues > 0 || a.ExactOverlaps > 0 {
				t.Log("\n" + a.Report)
			} else {
				t.Logf("ok in=%d out=%d cov=%.4f segs=%d exactB=%d outOfOrder=%d",
					r.in, r.out, r.cov, r.segs, r.exactB, r.exactOOO)
			}

			if a.GenIssues > 0 {
				t.Errorf("generated-space structural issues: %d", a.GenIssues)
			}
			if a.ExactOverlaps > 0 {
				totalOverlap += a.ExactOverlaps
				totalOverlapB += a.ExactOverlapB
				filesWithOverlap++
				t.Errorf("exact orig overlaps: %d segments, %d generated bytes (multi-emit)",
					a.ExactOverlaps, a.ExactOverlapB)
			}
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n%-32s %10s %10s %8s %8s %10s %10s %8s %8s %8s\n",
		"file", "in", "out", "cov", "segs", "exactB", "overlap", "ovlB", "ooo", "genIss")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-32s %10d %10d %8.4f %8d %10d %10d %8d %8d %8d\n",
			r.name, r.in, r.out, r.cov, r.segs, r.exactB, r.exactOverlap, r.exactOverlapB, r.exactOOO, r.genIssues)
	}
	fmt.Fprintf(&b, "TOTAL files=%d withExactOverlap=%d exactOverlaps=%d exactOverlapBytes=%d\n",
		len(rows), filesWithOverlap, totalOverlap, totalOverlapB)
	t.Log(b.String())
}

// TestJSVarMultiEmitAudit checks claim-once for shared Var.Data re-emits.
// First claim is exact at the binding; later uses are non-exact and inherit
// lastOrig (staying near the call site instead of jumping back to the binding).
func TestJSVarMultiEmitAudit(t *testing.T) {
	src := []byte("function f(name){console.log(1);return name+name}")
	needle := []byte("name")
	bindingOrig := bytes.Index(src, needle)
	if bindingOrig < 0 {
		t.Fatal("binding not found in source")
	}
	consoleOrig := bytes.Index(src, []byte("console"))

	m := minify.New()
	m.AddFunc("application/javascript", (&js.Minifier{KeepVarNames: true}).Minify)
	out, ix, err := m.BytesMapped("application/javascript", src)
	if err != nil {
		t.Fatal(err)
	}
	a := ix.AuditSegments(src, out)
	t.Log("\n" + a.Report)
	if a.GenIssues > 0 {
		t.Errorf("gen issues: %d", a.GenIssues)
	}
	if a.ExactOverlaps > 0 {
		t.Errorf("exact overlaps after claim-once policy: %d (%d bytes)", a.ExactOverlaps, a.ExactOverlapB)
	}

	// Locate "name" in minified output rather than hard-coding gen offsets.
	var nameGens []int
	for i := 0; i+len(needle) <= len(out); i++ {
		if bytes.Equal(out[i:i+len(needle)], needle) {
			nameGens = append(nameGens, i)
		}
	}
	if len(nameGens) < 3 {
		t.Fatalf("expected at least 3 %q in output %q, found %d at %v", needle, out, len(nameGens), nameGens)
	}

	// First occurrence is the binding (exact); later uses inherit lastOrig past console.log.
	loc, exact, err := ix.Original(nameGens[0])
	if err != nil {
		t.Fatal(err)
	}
	if !exact || loc.Offset != bindingOrig {
		t.Errorf("binding: exact=%v orig=%d want exact@%d", exact, loc.Offset, bindingOrig)
	}
	for _, genAt := range nameGens[1:] {
		loc, exact, err := ix.Original(genAt)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("gen[%d]=%q → orig=%d exact=%v", genAt, out[genAt:genAt+1], loc.Offset, exact)
		if exact {
			t.Errorf("use at gen %d should not be exact (multi-emit of binding slice)", genAt)
		}
		if loc.Offset < consoleOrig {
			t.Errorf("use at gen %d: orig=%d jumped backward before console.log (%d)", genAt, loc.Offset, consoleOrig)
		}
	}
}
