//go:build probes

package minify_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/tdewolff/minify/v2"
	"github.com/tdewolff/minify/v2/css"
	"github.com/tdewolff/minify/v2/html"
	"github.com/tdewolff/minify/v2/js"
)

// --- automated landmark probes ---
//
// Probes are derived from original vs minified text only (not from the Index),
// then checked against Index.Original. Uniqueness in the original is the
// ground-truth signal; multi-occurrence needles are soft or skipped.

type mapProbe struct {
	kind    string // "unique-sub", "unique-ident", "manual"
	needle  string
	gen     int   // start offset in minified
	allowed []int // acceptable original offsets (usually one)
	maxDist int   // |loc.Offset - allowed[i]| ≤ maxDist
}

type probeResult struct {
	p      mapProbe
	locOff int
	exact  bool
	hit    bool
	dist   int // min distance to any allowed offset
}

type probeReport struct {
	Probes  []mapProbe
	Results []probeResult
	Hits    int // maxDist as configured on each probe
	Misses  int
}

func (r probeReport) Rate() float64 {
	n := r.Hits + r.Misses
	if n == 0 {
		return 0
	}
	return float64(r.Hits) / float64(n)
}

// RateWithin returns hit rate if every probe used the given maxDist tolerance.
func (r probeReport) RateWithin(maxDist int) (hits, total int, rate float64) {
	for _, res := range r.Results {
		total++
		if res.dist <= maxDist {
			hits++
		}
	}
	if total > 0 {
		rate = float64(hits) / float64(total)
	}
	return
}

func (r probeReport) distHistogram() string {
	// buckets: 0, 1, 2-4, 5-8, 9-16, 17-32, 33+
	labels := []string{"0", "1", "2-4", "5-8", "9-16", "17-32", "33+"}
	var counts [7]int
	for _, res := range r.Results {
		d := res.dist
		switch {
		case d <= 0:
			counts[0]++
		case d == 1:
			counts[1]++
		case d <= 4:
			counts[2]++
		case d <= 8:
			counts[3]++
		case d <= 16:
			counts[4]++
		case d <= 32:
			counts[5]++
		default:
			counts[6]++
		}
	}
	var b strings.Builder
	for i, lab := range labels {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%s=%d", lab, counts[i])
	}
	return b.String()
}

// harvestUniqueSubstrings finds landmarks starting at token/tag boundaries in
// minified. At each start it takes the longest prefix of length ∈ [minLen, maxN]
// that occurs exactly once in original. Starting only at boundaries keeps this
// O(boundaries·maxN·m) instead of O(n·maxN·m), and avoids accidental mid-token
// needles like "play:b" from "display:block".
func harvestUniqueSubstrings(original, minified []byte, minLen int) []mapProbe {
	if minLen < 1 {
		minLen = 1
	}
	const maxN = 48
	var probes []mapProbe
	for _, i := range probeStartOffsets(minified) {
		if i+minLen > len(minified) {
			continue
		}
		bestN := 0
		bestOff := -1
		lim := maxN
		if rem := len(minified) - i; rem < lim {
			lim = rem
		}
		// Extend until missing from original; skip non-unique prefixes since a longer
		// extension can still become unique.
		for n := minLen; n <= lim; n++ {
			sub := minified[i : i+n]
			first := bytes.Index(original, sub)
			if first < 0 {
				break
			}
			// Check for any second occurrence (including overlapping).
			if bytes.Index(original[first+1:], sub) >= 0 {
				continue
			}
			bestN = n
			bestOff = first
		}
		if bestN >= minLen && bestOff >= 0 {
			probes = append(probes, mapProbe{
				kind:    "unique-sub",
				needle:  string(minified[i : i+bestN]),
				gen:     i,
				allowed: []int{bestOff},
				maxDist: 0,
			})
		}
	}
	return probes
}

// probeStartOffsets returns gen offsets where a landmark may begin: file start,
// after a non-identifier char when next is ident-start or '<'.
func probeStartOffsets(minified []byte) []int {
	var starts []int
	if len(minified) == 0 {
		return starts
	}
	starts = append(starts, 0)
	_, i := utf8.DecodeRune(minified)
	for i < len(minified) {
		r, size := utf8.DecodeRune(minified[i:])
		prev, _ := utf8.DecodeLastRune(minified[:i])
		if (isIdentStart(r) || r == '<') && !isIdentContinue(prev) && prev != '<' {
			starts = append(starts, i)
		} else if prev == '>' && r != '<' && !unicode.IsSpace(r) {
			// Also start after '>' for tag content / attributes oddly placed.
			starts = append(starts, i)
		}
		i += size
	}
	return starts
}

// harvestUniqueIdents finds identifier-like tokens that appear once in original
// and at least once in minified. Each minified occurrence becomes a probe toward
// the unique original binding/occurrence.
func harvestUniqueIdents(original, minified []byte) []mapProbe {
	origIdents := identOffsets(original)
	// count → first offset
	type occ struct {
		count int
		off   int
	}
	freq := make(map[string]*occ)
	for _, it := range origIdents {
		o := freq[it.tok]
		if o == nil {
			freq[it.tok] = &occ{count: 1, off: it.off}
		} else {
			o.count++
		}
	}

	var probes []mapProbe
	for _, it := range identOffsets(minified) {
		o := freq[it.tok]
		if o == nil || o.count != 1 {
			continue
		}
		// Token must appear in original as that unique occurrence.
		probes = append(probes, mapProbe{
			kind:    "unique-ident",
			needle:  it.tok,
			gen:     it.off,
			allowed: []int{o.off},
			// Allow landing anywhere in the token or a few bytes early (non-exact
			// point map to write start can sit at token start — dist 0).
			// Multi-emit of a unique token shouldn't happen if unique in original;
			// still allow small drift for rewritten wrappers.
			maxDist: 0,
		})
	}
	return probes
}

type identTok struct {
	tok string
	off int
}

func identOffsets(b []byte) []identTok {
	var out []identTok
	i := 0
	for i < len(b) {
		r, size := utf8.DecodeRune(b[i:])
		if isIdentStart(r) {
			j := i + size
			for j < len(b) {
				r2, s2 := utf8.DecodeRune(b[j:])
				if !isIdentContinue(r2) {
					break
				}
				j += s2
			}
			out = append(out, identTok{tok: string(b[i:j]), off: i})
			i = j
			continue
		}
		i += size
	}
	return out
}

func isIdentStart(r rune) bool {
	return r == '_' || r == '$' || unicode.IsLetter(r)
}

func isIdentContinue(r rune) bool {
	return isIdentStart(r) || unicode.IsDigit(r)
}

func evaluateProbes(ix *minify.Index, probes []mapProbe) probeReport {
	rep := probeReport{Probes: probes}
	for _, p := range probes {
		loc, exact, err := ix.Original(p.gen)
		pr := probeResult{p: p, exact: exact}
		if err != nil {
			pr.hit = false
			pr.dist = 1 << 30
			rep.Misses++
			rep.Results = append(rep.Results, pr)
			continue
		}
		pr.locOff = loc.Offset
		best := 1 << 30
		for _, a := range p.allowed {
			d := loc.Offset - a
			if d < 0 {
				d = -d
			}
			if d < best {
				best = d
			}
		}
		pr.dist = best
		pr.hit = best <= p.maxDist
		if pr.hit {
			rep.Hits++
		} else {
			rep.Misses++
		}
		rep.Results = append(rep.Results, pr)
	}
	return rep
}

func formatProbeReport(name string, original, minified []byte, rep probeReport, maxMiss int) string {
	var b strings.Builder
	n := rep.Hits + rep.Misses
	fmt.Fprintf(&b, "%s: probes=%d exact-off hits=%d (%.1f%%)  dist: %s\n",
		name, n, rep.Hits, 100*rep.Rate(), rep.distHistogram())
	for _, tol := range []int{0, 1, 4, 8, 16, 32} {
		h, tot, rate := rep.RateWithin(tol)
		if tot == 0 {
			continue
		}
		fmt.Fprintf(&b, "  within≤%d: %d/%d (%.1f%%)\n", tol, h, tot, 100*rate)
	}
	// Kind breakdown at dist==0 and dist≤8
	type km struct{ h0, m0, h8, m8 int }
	by := map[string]*km{}
	for _, r := range rep.Results {
		k := by[r.p.kind]
		if k == nil {
			k = &km{}
			by[r.p.kind] = k
		}
		if r.dist == 0 {
			k.h0++
		} else {
			k.m0++
		}
		if r.dist <= 8 {
			k.h8++
		} else {
			k.m8++
		}
	}
	kinds := make([]string, 0, len(by))
	for k := range by {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		s := by[k]
		fmt.Fprintf(&b, "  %-14s dist0=%d/%d  dist≤8=%d/%d\n",
			k, s.h0, s.h0+s.m0, s.h8, s.h8+s.m8)
	}
	if maxMiss <= 0 {
		return b.String()
	}
	// Show worst misses first (largest dist).
	misses := make([]probeResult, 0, rep.Misses)
	for _, r := range rep.Results {
		if r.dist > 0 {
			misses = append(misses, r)
		}
	}
	sort.Slice(misses, func(i, j int) bool { return misses[i].dist > misses[j].dist })
	shown := 0
	for _, r := range misses {
		if shown >= maxMiss {
			fmt.Fprintf(&b, "  ... %d more non-zero-dist\n", len(misses)-shown)
			break
		}
		shown++
		want := r.p.allowed
		fmt.Fprintf(&b, "  FAR kind=%s gen=%d needle=%q → orig=%d exact=%v want=%v dist=%d\n",
			r.p.kind, r.p.gen, clip(r.p.needle, 40), r.locOff, r.exact, want, r.dist)
		fmt.Fprintf(&b, "       minified@gen: %q\n", snippetAround(minified, r.p.gen, 24))
		fmt.Fprintf(&b, "       original@loc: %q\n", snippetAround(original, r.locOff, 24))
		if len(want) > 0 {
			fmt.Fprintf(&b, "       original@want: %q\n", snippetAround(original, want[0], 24))
		}
	}
	return b.String()
}

func clip(s string, n int) string {
	runes := []rune(s)
	if len(runes) <= n {
		return s
	}
	return string(runes[:n]) + "…"
}

func snippetAround(b []byte, off, win int) string {
	if len(b) == 0 {
		return ""
	}
	if off < 0 {
		off = 0
	}
	if off > len(b) {
		off = len(b)
	}
	lo := off - win/2
	if lo < 0 {
		lo = 0
	}
	hi := off + win/2
	if hi > len(b) {
		hi = len(b)
	}
	s := make([]byte, 0, hi-lo+1)
	for _, c := range b[lo:hi] {
		switch c {
		case '\n':
			s = append(s, '\\', 'n')
		case '\r':
			s = append(s, '\\', 'r')
		case '\t':
			s = append(s, '\\', 't')
		default:
			s = append(s, c)
		}
	}
	return string(s)
}

func runProbes(t *testing.T, m *minify.M, mediatype string, src []byte, minLen int) (out []byte, ix *minify.Index, rep probeReport) {
	t.Helper()
	var err error
	out, ix, err = m.BytesMapped(mediatype, src)
	if err != nil {
		t.Fatalf("BytesMapped: %v", err)
	}
	subs := harvestUniqueSubstrings(src, out, minLen)
	idents := harvestUniqueIdents(src, out)
	// Dedup by (kind, gen): prefer longer unique-sub over ident at same gen.
	probes := mergeProbes(subs, idents)
	rep = evaluateProbes(ix, probes)
	return out, ix, rep
}

func filterIdents(probes []mapProbe, minTokLen int) []mapProbe {
	out := probes[:0:0]
	for _, p := range probes {
		if len(p.needle) >= minTokLen {
			out = append(out, p)
		}
	}
	return out
}

func mergeProbes(parts ...[]mapProbe) []mapProbe {
	type key struct {
		kind string
		gen  int
	}
	seen := map[key]mapProbe{}
	// First list wins at same (kind,gen); later kinds can add different kinds.
	var order []key
	for _, list := range parts {
		for _, p := range list {
			k := key{p.kind, p.gen}
			if _, ok := seen[k]; ok {
				// Keep longer needle for same kind+gen.
				if len(p.needle) > len(seen[k].needle) {
					seen[k] = p
				}
				continue
			}
			seen[k] = p
			order = append(order, k)
		}
	}
	out := make([]mapProbe, 0, len(order))
	for _, k := range order {
		out = append(out, seen[k])
	}
	return out
}

// --- tests ---

func TestProbesSmallFixtures(t *testing.T) {
	m := commonM()
	// Keep var names so unique idents survive minify.
	m.AddFunc("application/javascript", (&js.Minifier{KeepVarNames: true}).Minify)

	cases := []struct {
		name, mediatype string
		src             []byte
		minLen          int
	}{
		{
			name:      "greet",
			mediatype: "application/javascript",
			minLen:    4,
			src: []byte("" +
				"// demo for source-map-visualization\n" +
				"function greet(name) {\n" +
				"  return 'hi ' + name + name;\n" +
				"}\n" +
				"greet('world');\n"),
		},
		{
			name:      "page",
			mediatype: "text/html",
			minLen:    4,
			src: []byte("" +
				"<!doctype html>\n" +
				"<html>\n" +
				"<head>\n" +
				"  <style>\n" +
				"    .box { color: #ff0000; margin: 0px; }\n" +
				"  </style>\n" +
				"</head>\n" +
				"<body>\n" +
				"  <h1 class=\"box\">Hello</h1>\n" +
				"  <script>\n" +
				"    function greet(name) {\n" +
				"      return 'hi ' + name;\n" +
				"    }\n" +
				"    greet('world');\n" +
				"  </script>\n" +
				"</body>\n" +
				"</html>\n"),
		},
		{
			name:      "js-simple",
			mediatype: "application/javascript",
			minLen:    3,
			src:       []byte(`function hello(name){return "hi "+name;}`),
		},
		{
			name:      "css-simple",
			mediatype: "text/css",
			minLen:    3,
			src:       []byte(`body { color: red; margin: 0; padding: 10px; }`),
		},
		{
			name:      "html-simple",
			mediatype: "text/html",
			minLen:    3,
			src:       []byte(`<!doctype html><html><body><p class="x">Hello</p><script>var a=1;</script></body></html>`),
		},
		{
			name:      "template",
			mediatype: "text/html",
			minLen:    4,
			src:       []byte(`<!doctype html><html><body><p>Hello {{.User.Name}}!</p></body></html>`),
		},
		{
			name:      "multiline-text",
			mediatype: "text/html",
			minLen:    4,
			src:       []byte("<p>hello,\n\tworld</p>"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := tc.src
			mm := m
			if tc.name == "template" {
				mm = minify.New()
				mm.AddFunc("text/html", (&html.Minifier{TemplateDelims: html.GoTemplateDelims}).Minify)
				mm.AddFunc("text/css", css.Minify)
				mm.AddFunc("application/javascript", js.Minify)
			}
			out, ix, rep := runProbes(t, mm, tc.mediatype, src, tc.minLen)
			t.Logf("out=%q cov=%.4f", out, ix.Coverage())
			t.Log("\n" + formatProbeReport(tc.name, src, out, rep, 12))

			// Dump every probe for small cases.
			if len(rep.Results) <= 40 {
				for _, r := range rep.Results {
					mark := "OK "
					if r.dist > 0 {
						mark = "d=" + fmt.Sprintf("%-2d", r.dist)
					}
					t.Logf("  %s %s gen=%d %q → %d want=%v exact=%v",
						mark, r.p.kind, r.p.gen, clip(r.p.needle, 32), r.locOff, r.p.allowed, r.exact)
				}
			}
		})
	}
}

// TestProbesBenchmarkCorpus runs unique-substring probes on _benchmarks samples.
// Logs rates; does not fail on misses (exploration). Still fails on structure.
func TestProbesBenchmarkCorpus(t *testing.T) {
	const dir = "_benchmarks"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	m := commonM()
	m.AddFunc("application/javascript", (&js.Minifier{KeepVarNames: true}).Minify)

	type row struct {
		name            string
		in, out         int
		cov             float64
		probes          int
		r0, r4, r8, r32 float64
		far             int // dist > 32
	}
	var rows []row

	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "sample_") {
			continue
		}
		mt := mediatypeForSample(e.Name())
		if mt == "" {
			continue
		}
		// Skip multi-megabyte samples for probe harvest cost (unique-sub is O(n·K)).
		path := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		if info.Size() > 250_000 {
			t.Logf("skip %s (size %d)", e.Name(), info.Size())
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		name, mediatype, srcCopy := e.Name(), mt, src
		t.Run(name, func(t *testing.T) {
			out, ix, err := m.BytesMapped(mediatype, srcCopy)
			if err != nil {
				t.Fatalf("BytesMapped: %v", err)
			}
			a := ix.AuditSegments(srcCopy, out)
			if a.GenIssues > 0 {
				t.Errorf("gen issues:\n%s", a.Report)
			}

			// Longer minLen reduces accidental unique substrings from collapse.
			minLen := 8
			subs := harvestUniqueSubstrings(srcCopy, out, minLen)
			idents := harvestUniqueIdents(srcCopy, out)
			// Drop very short unique idents (single letter) — too many false anchors.
			idents = filterIdents(idents, 2)
			probes := mergeProbes(subs, idents)
			rep := evaluateProbes(ix, probes)

			_, _, r0 := rep.RateWithin(0)
			_, _, r4 := rep.RateWithin(4)
			_, _, r8 := rep.RateWithin(8)
			_, _, r32 := rep.RateWithin(32)
			far := 0
			for _, res := range rep.Results {
				if res.dist > 32 {
					far++
				}
			}
			r := row{
				name: name, in: len(srcCopy), out: len(out), cov: ix.Coverage(),
				probes: len(rep.Results), r0: r0, r4: r4, r8: r8, r32: r32, far: far,
			}
			rows = append(rows, r)
			t.Log("\n" + formatProbeReport(name, srcCopy, out, rep, 3))
		})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "\n%-32s %8s %8s %6s %7s %7s %7s %7s %7s %5s\n",
		"file", "in", "out", "cov", "probes", "≤0", "≤4", "≤8", "≤32", "far")
	var tp, tfar int
	var sr0, sr4, sr8, sr32 float64
	for _, r := range rows {
		fmt.Fprintf(&b, "%-32s %8d %8d %5.2f %7d %6.1f%% %6.1f%% %6.1f%% %6.1f%% %5d\n",
			r.name, r.in, r.out, r.cov, r.probes, 100*r.r0, 100*r.r4, 100*r.r8, 100*r.r32, r.far)
		tp += r.probes
		tfar += r.far
		sr0 += r.r0 * float64(r.probes)
		sr4 += r.r4 * float64(r.probes)
		sr8 += r.r8 * float64(r.probes)
		sr32 += r.r32 * float64(r.probes)
	}
	if tp > 0 {
		fmt.Fprintf(&b, "WEIGHTED probes=%d  ≤0=%.1f%% ≤4=%.1f%% ≤8=%.1f%% ≤32=%.1f%% far(>32)=%d\n",
			tp, 100*sr0/float64(tp), 100*sr4/float64(tp), 100*sr8/float64(tp), 100*sr32/float64(tp), tfar)
	}
	fmt.Fprintf(&b, "files=%d\n", len(rows))
	t.Log(b.String())
}
