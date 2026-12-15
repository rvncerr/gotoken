package gotoken

// Corpus benchmarks: the measurements behind the paper's evaluation section.
//
// They read the directory named by GOTOKEN_CORPUS, treating every regular file
// as one document (GOTOKEN_CORPUS_SUFFIX, if set, keeps only files whose name
// ends in it), and are skipped when the variable is unset. The paper's first
// corpus is the src directory of the Go 1.26.4 source archive:
//
//	curl -LO https://go.dev/dl/go1.26.4.src.tar.gz
//	tar -xzf go1.26.4.src.tar.gz
//	export GOTOKEN_CORPUS=$PWD/go/src GOTOKEN_CORPUS_SUFFIX=.go
//	go test -run '^$' -bench 'Corpus(Cost|Segments|Scripts)' -benchtime 1x
//	go test -run '^$' -bench CorpusThroughput -cpu 1 -count 5
//
// Its second is the Russian locale of MDN Web Docs, the files/ru directory of
// github.com/mdn/translated-content at commit
// c6aa46c7b555a6a5bf98cc4b816329754cca7598, read with the same commands and
//
//	export GOTOKEN_CORPUS=$PWD/translated-content-c6aa46c7b555a6a5bf98cc4b816329754cca7598/files/ru
//	export GOTOKEN_CORPUS_SUFFIX=.md
//
// Use the archive, not the src directory of an installed toolchain
// ($(go env GOROOT)/src). Building Go adds generated files to that tree, among
// them time/tzdata/zzipdata.go, a 1.4 MB string literal that forms one token
// of some sixteen thousand segments, and a packager may remove others, so the
// counts differ.
//
// CorpusCost, CorpusSegments and CorpusScripts report deterministic counts as
// custom metrics; their ns/op is the duration of the counting pass and carries
// no meaning. CorpusThroughput is the timed one: the paper reports the median of
// its five runs, and -cpu 1 keeps the garbage collector on the same core as
// the tokenizer. The whole corpus is held in memory so that no measurement
// includes file I/O.

import (
	"hash/maphash"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode"
)

// flooredPolicy is the floored count policy of the paper: it never drops below
// depth one, so a token with more segments than the budget keeps its
// single-segment sub-tokens instead of collapsing to the whole token alone.
type flooredPolicy struct{ Policy }

func (p flooredPolicy) Depth(segments int) int {
	return max(1, p.Policy.Depth(segments))
}

// corpusPolicies is the fixed grid of SmartToken configurations: the depths
// and the default the paper already discusses, plus a power-of-two budget
// grid. Nothing here is tuned on a corpus, and every row is reported.
var corpusPolicies = []struct {
	name   string
	policy Policy
}{
	{"whole", NewFixedPolicy(0)},
	{"fixed1", NewFixedPolicy(1)},
	{"fixed2", NewFixedPolicy(2)},
	{"fixed3", NewFixedPolicy(3)},
	{"fixed5", NewFixedPolicy(5)},
	{"linear", NewLinearPolicy(10, 10, 18, 2)},
	{"count8", NewCountPolicy(8)},
	{"count16", NewCountPolicy(16)},
	{"count32", NewCountPolicy(32)},
	{"count64", NewCountPolicy(64)},
	{"count16floor", flooredPolicy{NewCountPolicy(16)}},
}

// corpusBudgets are the count-policy caps whose cliff CorpusSegments reports.
var corpusBudgets = []int{8, 16, 32, 64}

func newCorpusTokenizer(p Policy) *Tokenizer {
	return New(WithLanguages(unicode.Latin, unicode.Cyrillic), WithPolicy(p))
}

type corpus struct {
	docs  []string
	bytes int64
}

var loadCorpus = sync.OnceValues(func() (*corpus, error) {
	root, suffix := os.Getenv("GOTOKEN_CORPUS"), os.Getenv("GOTOKEN_CORPUS_SUFFIX")
	if root == "" {
		return nil, nil
	}
	c := &corpus{}
	// WalkDir visits in lexical order, so the document order is reproducible.
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(d.Name(), suffix) {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if len(data) > 0 {
			c.docs = append(c.docs, string(data))
			c.bytes += int64(len(data))
		}
		return nil
	})
	return c, err
})

func benchCorpus(b *testing.B) *corpus {
	b.Helper()
	c, err := loadCorpus()
	if err != nil {
		b.Fatalf("loading GOTOKEN_CORPUS: %v", err)
	}
	if c == nil {
		b.Skip("GOTOKEN_CORPUS is not set")
	}
	if len(c.docs) == 0 {
		b.Fatal("GOTOKEN_CORPUS matched no documents")
	}
	return c
}

// prepare applies the passes Tokenize applies before segmentation, so the
// harness sees exactly the tokens the library does.
func prepare(t *Tokenizer, doc string) string {
	return caseFolder.String(t.form.String(doc))
}

func isAlnum(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func hasAlnum(s string) bool { return strings.ContainsFunc(s, isAlnum) }

// --- baselines ---------------------------------------------------------------
//
// A baseline turns a raw document into index features, reported through emit;
// duplicates are fine, the caller counts distinct ones. All of them normalize
// and case-fold as SmartToken does, so the comparison is of tokenization alone.

var baselineTokenizer = newCorpusTokenizer(nil)

// wordFeatures emits the maximal letter-or-digit runs: plain whole-word
// indexing with punctuation stripped. It is the denominator of every expansion
// factor.
func wordFeatures(doc string, emit func(string)) {
	eachWord(prepare(baselineTokenizer, doc), emit)
}

func eachWord(text string, emit func(string)) {
	start := -1
	for i, r := range text {
		switch {
		case isAlnum(r):
			if start < 0 {
				start = i
			}
		case start >= 0:
			emit(text[start:i])
			start = -1
		}
	}
	if start >= 0 {
		emit(text[start:])
	}
}

// Character types of the word-delimiter emulation, as bit flags so that a
// caseless letter (wdLower|wdUpper) never breaks against a cased one.
const (
	wdLower = 1 << iota
	wdUpper
	wdDigit
	wdDelim
)

func wdType(r rune) int {
	switch {
	case unicode.IsLower(r):
		return wdLower
	case unicode.IsUpper(r):
		return wdUpper
	case unicode.IsLetter(r):
		return wdLower | wdUpper
	case unicode.IsDigit(r):
		return wdDigit
	}
	return wdDelim
}

// wordDelimiterFeatures emulates Lucene's WordDelimiterGraphFilter behind a
// whitespace tokenizer and a lowercase filter, configured to split on
// non-alphanumerics, letter-digit transitions and lower-to-upper case changes
// and to emit the parts, all parts catenated, and the original token. It is
// written from the filter's documented behavior and has not been checked
// against Lucene's output; English possessive stripping is not emulated.
func wordDelimiterFeatures(doc string, emit func(string)) {
	var parts []string
	// Case changes must be seen before folding, so only normalize here.
	for _, tok := range strings.FieldsFunc(baselineTokenizer.form.String(doc), unicode.IsSpace) {
		parts = parts[:0]
		start, last := -1, wdDelim
		for i, r := range tok {
			typ := wdType(r)
			if start >= 0 && wdBreak(last, typ) {
				parts = append(parts, tok[start:i])
				start = -1
			}
			if start < 0 && typ != wdDelim {
				start = i
			}
			last = typ
		}
		if start >= 0 {
			parts = append(parts, tok[start:])
		}
		emit(caseFolder.String(tok))
		for _, p := range parts {
			emit(caseFolder.String(p))
		}
		if len(parts) > 1 {
			emit(caseFolder.String(strings.Join(parts, "")))
		}
	}
}

// wdBreak reports whether a part ends between two adjacent characters.
func wdBreak(last, typ int) bool {
	switch {
	case typ&last != 0:
		return false // same type
	case typ == wdDelim || last == wdDelim:
		return true
	case last&wdUpper != 0 && typ&(wdLower|wdUpper) != 0:
		return false // upper-to-lower is not a case-change boundary
	}
	return true
}

// gramFeatures emits every character trigram of each whitespace-delimited
// token, the classical n-gram index. A token shorter than three characters is
// emitted whole so that it does not vanish from the index.
func gramFeatures(doc string, emit func(string)) {
	const n = 3
	var offs []int
	for _, tok := range strings.FieldsFunc(prepare(baselineTokenizer, doc), unicode.IsSpace) {
		offs = runeOffsets(offs[:0], tok)
		if len(offs)-1 < n {
			emit(tok)
			continue
		}
		for i := 0; i+n < len(offs); i++ {
			emit(tok[offs[i]:offs[i+n]])
		}
	}
}

// infixMaxRunes bounds the quadratic infix baseline: only the first
// infixMaxRunes characters of a word contribute infixes. The guard can only
// lower that baseline's feature count.
const infixMaxRunes = 64

// infixFeatures emits each word together with every substring of it that is at
// least three characters long, which is what Sphinx stores under
// min_infix_len = 3.
func infixFeatures(doc string, emit func(string)) {
	const minLen = 3
	var offs []int
	eachWord(prepare(baselineTokenizer, doc), func(word string) {
		emit(word)
		offs = runeOffsets(offs[:0], word)
		if len(offs)-1 > infixMaxRunes {
			offs = offs[:infixMaxRunes+1]
		}
		for i := 0; i+minLen < len(offs); i++ {
			for j := i + minLen; j < len(offs); j++ {
				emit(word[offs[i]:offs[j]])
			}
		}
	})
}

// runeOffsets appends the byte offset of every rune of s, then len(s).
func runeOffsets(offs []int, s string) []int {
	for i := range s {
		offs = append(offs, i)
	}
	return append(offs, len(s))
}

var corpusBaselines = []struct {
	name     string
	features func(doc string, emit func(string))
}{
	{"word", wordFeatures},
	{"worddelim", wordDelimiterFeatures},
	{"gram3", gramFeatures},
	{"infix3", infixFeatures},
}

// postings returns the number of distinct features per document, summed over
// the corpus: the number of postings, or of Bloom-filter insertions, the
// baseline costs. Features are deduplicated by a 64-bit hash.
func postings(c *corpus, features func(string, func(string))) int64 {
	var total int64
	seed := maphash.MakeSeed()
	seen := make(map[uint64]struct{})
	add := func(s string) { seen[maphash.String(seed, s)] = struct{}{} }
	for _, doc := range c.docs {
		clear(seen)
		features(doc, add)
		total += int64(len(seen))
	}
	return total
}

var wordPostings = sync.OnceValue(func() int64 {
	c, _ := loadCorpus()
	return postings(c, wordFeatures)
})

// --- SmartToken --------------------------------------------------------------

type costStats struct {
	postings    int64 // distinct features per document, summed
	filtered    int64 // the same after the punctuation filter
	tokens      int64 // token occurrences
	features    int64 // distinct features per token occurrence, summed
	maxFeatures int   // largest feature set of any one token
}

// smartTokenCost measures one policy. Document-level counts go through the
// public Tokenize; per-token counts drive the scanner directly, one token at a
// time.
func smartTokenCost(c *corpus, p Policy) costStats {
	var st costStats
	tok := newCorpusTokenizer(p)
	sc := newScanner(tok.languages, tok.policy)
	perToken := make(map[string]TokenInfo)
	bare := make(map[string]struct{})

	for _, doc := range c.docs {
		features := tok.Tokenize(doc)
		st.postings += int64(len(features))

		// The filter the paper recommends drops every sub-token with neither
		// a letter nor a digit, but keeps whole tokens, so a token made of
		// symbols alone stays reachable by exact match.
		for f := range features {
			if hasAlnum(f) {
				st.filtered++
			}
		}
		clear(bare)
		for _, w := range strings.FieldsFunc(prepare(tok, doc), unicode.IsSpace) {
			if !hasAlnum(w) {
				bare[w] = struct{}{}
			}
			clear(perToken)
			sc.extractSubtokens(w, perToken)
			st.tokens++
			st.features += int64(len(perToken))
			st.maxFeatures = max(st.maxFeatures, len(perToken))
		}
		st.filtered += int64(len(bare))
	}
	return st
}

// --- benchmarks --------------------------------------------------------------

// BenchmarkCorpusCost reports what each tokenizer costs the index.
//
//	x-words           postings relative to plain whole-word indexing
//	x-words-filtered  the same with punctuation-only sub-tokens dropped
//	feat/token        mean distinct features per token occurrence
//	max-feat/token    the largest feature set any single token produced
func BenchmarkCorpusCost(b *testing.B) {
	c := benchCorpus(b)
	words := float64(wordPostings())

	for _, base := range corpusBaselines {
		b.Run(base.name, func(b *testing.B) {
			var n int64
			for b.Loop() {
				n = postings(c, base.features)
			}
			b.ReportMetric(float64(n)/words, "x-words")
		})
	}
	for _, sys := range corpusPolicies {
		b.Run(sys.name, func(b *testing.B) {
			var st costStats
			for b.Loop() {
				st = smartTokenCost(c, sys.policy)
			}
			b.ReportMetric(float64(st.postings)/words, "x-words")
			b.ReportMetric(float64(st.filtered)/words, "x-words-filtered")
			b.ReportMetric(float64(st.features)/float64(st.tokens), "feat/token")
			b.ReportMetric(float64(st.maxFeatures), "max-feat/token")
		})
	}
}

// BenchmarkCorpusSegments reports the distribution of the segment count n over
// token occurrences, and for each count-policy cap C the share of tokens past
// its cliff: those with more than C-1 segments, which keep the whole token
// only.
func BenchmarkCorpusSegments(b *testing.B) {
	c := benchCorpus(b)
	tok := newCorpusTokenizer(nil)
	sc := newScanner(tok.languages, tok.policy)

	var hist map[int]int64
	var tokens int64
	for b.Loop() {
		hist, tokens = make(map[int]int64), 0
		for _, doc := range c.docs {
			for _, w := range strings.FieldsFunc(prepare(tok, doc), unicode.IsSpace) {
				hist[sc.countSegments(w)]++
				tokens++
			}
		}
	}

	ns := make([]int, 0, len(hist))
	for n := range hist {
		ns = append(ns, n)
	}
	sort.Ints(ns)
	quantile := func(q float64) float64 {
		var cum int64
		for _, n := range ns {
			if cum += hist[n]; float64(cum) >= q*float64(tokens) {
				return float64(n)
			}
		}
		return float64(ns[len(ns)-1])
	}
	shareOver := func(limit int) float64 {
		var over int64
		for _, n := range ns {
			if n > limit {
				over += hist[n]
			}
		}
		return 100 * float64(over) / float64(tokens)
	}

	b.ReportMetric(float64(tokens), "tokens")
	b.ReportMetric(shareOver(1), "%multiseg")
	b.ReportMetric(quantile(0.50), "n-p50")
	b.ReportMetric(quantile(0.90), "n-p90")
	b.ReportMetric(quantile(0.99), "n-p99")
	b.ReportMetric(float64(ns[len(ns)-1]), "n-max")
	for _, budget := range corpusBudgets {
		b.ReportMetric(shareOver(budget-1), "%cliff"+itoa(budget))
	}
}

// scriptStats says how far a corpus exercises script boundaries and language
// labels under the corpus tokenizer's two tables, Latin (0) and Cyrillic (1).
type scriptStats struct {
	letters     [3]int64 // letters by label: Latin, Cyrillic, neither table
	tokens      int64    // token occurrences
	bothScripts int64    // tokens holding letters of both configured scripts
	fused       int64    // tokens with two adjacent letter runs: a script change with no separator
	features    [4]int64 // postings by label: Latin, Cyrillic, other script, undetermined
}

// corpusScripts measures scriptStats. Letters and tokens are classified with
// the scanner's own rules; features are the postings of p, split by the label
// Tokenize attached to them. "Other script" is a label of -1 with a real base,
// "undetermined" the sentinel base.
func corpusScripts(c *corpus, p Policy) scriptStats {
	var st scriptStats
	tok := newCorpusTokenizer(p)
	sc := newScanner(tok.languages, tok.policy)

	for _, doc := range c.docs {
		for _, w := range strings.FieldsFunc(prepare(tok, doc), unicode.IsSpace) {
			var seen [2]bool
			fused, prevLetter, prevLang := false, false, -1
			for _, r := range w {
				letter := sc.classifyRune(r) == ClassLetter
				lang := -1
				if letter {
					lang = sc.detectLangIndex(r)
					if lang >= 0 {
						st.letters[lang]++
						seen[lang] = true
					} else {
						st.letters[2]++
					}
					if prevLetter && lang != prevLang {
						fused = true
					}
				}
				prevLetter, prevLang = letter, lang
			}
			st.tokens++
			if seen[0] && seen[1] {
				st.bothScripts++
			}
			if fused {
				st.fused++
			}
		}

		for _, info := range tok.Tokenize(doc) {
			switch {
			case info.Language >= 0:
				st.features[info.Language]++
			case info.Base != [2]int{}:
				st.features[2]++
			default:
				st.features[3]++
			}
		}
	}
	return st
}

// BenchmarkCorpusScripts reports the script mix of the corpus and what the
// language attribution makes of it, with features counted as postings under
// the count policy at a cap of 16.
//
//	%letters-*      share of letters in the Latin table, the Cyrillic table, neither
//	%tok-2scripts   token occurrences holding letters of both scripts
//	%tok-fused      token occurrences in which two scripts meet with no separator
//	%feat-*         postings labeled Latin, Cyrillic, other script, undetermined
func BenchmarkCorpusScripts(b *testing.B) {
	c := benchCorpus(b)
	var st scriptStats
	for b.Loop() {
		st = corpusScripts(c, NewCountPolicy(16))
	}

	pct := func(n, of int64) float64 { return 100 * float64(n) / float64(of) }
	letters := st.letters[0] + st.letters[1] + st.letters[2]
	features := st.features[0] + st.features[1] + st.features[2] + st.features[3]

	b.ReportMetric(pct(st.letters[0], letters), "%letters-latin")
	b.ReportMetric(pct(st.letters[1], letters), "%letters-cyrillic")
	b.ReportMetric(pct(st.letters[2], letters), "%letters-other")
	b.ReportMetric(pct(st.bothScripts, st.tokens), "%tok-2scripts")
	b.ReportMetric(pct(st.fused, st.tokens), "%tok-fused")
	b.ReportMetric(pct(st.features[0], features), "%feat-latin")
	b.ReportMetric(pct(st.features[1], features), "%feat-cyrillic")
	b.ReportMetric(pct(st.features[2], features), "%feat-other")
	b.ReportMetric(pct(st.features[3], features), "%feat-undetermined")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for ; n > 0; n /= 10 {
		i--
		buf[i] = byte('0' + n%10)
	}
	return string(buf[i:])
}

var corpusSink int

// BenchmarkCorpusThroughput times Tokenize over the whole corpus, one document
// per call, on one goroutine. MB/s is input bytes per second.
func BenchmarkCorpusThroughput(b *testing.B) {
	c := benchCorpus(b)
	for _, sys := range corpusPolicies {
		b.Run(sys.name, func(b *testing.B) {
			tok := newCorpusTokenizer(sys.policy)
			b.SetBytes(c.bytes)
			b.ReportAllocs()
			for b.Loop() {
				for _, doc := range c.docs {
					corpusSink += len(tok.Tokenize(doc))
				}
			}
		})
	}
}

// --- tests of the harness itself ---------------------------------------------

func collect(features func(string, func(string)), doc string) map[string]bool {
	got := make(map[string]bool)
	features(doc, func(s string) { got[s] = true })
	return got
}

func TestCorpusBaselines(t *testing.T) {
	tests := []struct {
		name     string
		features func(string, func(string))
		doc      string
		want     []string
	}{
		{"word", wordFeatures, "Hello, img2pdf! a.b", []string{"hello", "img2pdf", "a", "b"}},
		{"worddelim", wordDelimiterFeatures, "PowerShot500-42 Wi-Fi HTTPResponse plain", []string{
			"powershot500-42", "power", "shot", "500", "42", "powershot50042",
			"wi-fi", "wi", "fi", "wifi",
			"httpresponse", "plain",
		}},
		{"gram3", gramFeatures, "abcd AB", []string{"abc", "bcd", "ab"}},
		{"infix3", infixFeatures, "abcde, xy", []string{"abcde", "abc", "bcd", "cde", "abcd", "bcde", "xy"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := collect(tt.features, tt.doc)
			for _, w := range tt.want {
				if !got[w] {
					t.Errorf("missing feature %q", w)
				}
				delete(got, w)
			}
			for extra := range got {
				t.Errorf("unexpected feature %q", extra)
			}
		})
	}
}

func TestCorpusInfixGuard(t *testing.T) {
	word := strings.Repeat("a", infixMaxRunes) + "bcd"
	got := collect(infixFeatures, word)
	if !got[word] {
		t.Error("the whole word must survive the guard")
	}
	if got["bcd"] {
		t.Error("infixes past the guard must not be emitted")
	}
}

func TestCorpusSmartTokenCost(t *testing.T) {
	c := &corpus{docs: []string{"rvncerr@rvncerr.org --- Hello, hello,"}}

	// Depth zero keeps the three distinct whole tokens and nothing else.
	whole := smartTokenCost(c, NewFixedPolicy(0))
	if whole.postings != 3 || whole.filtered != 3 || whole.tokens != 4 || whole.maxFeatures != 1 {
		t.Errorf("whole: got %+v", whole)
	}

	// Depth two: the address gives 8 distinct spans plus itself, "---" gives
	// itself, and "hello," gives "hello", "," and itself: 13 features, of
	// which the filter drops "@", "." and "," but keeps the whole "---".
	two := smartTokenCost(c, NewFixedPolicy(2))
	if two.postings != 13 || two.filtered != 10 || two.features != 9+1+3+3 || two.maxFeatures != 9 {
		t.Errorf("fixed2: got %+v", two)
	}
}

func TestCorpusScripts(t *testing.T) {
	c := &corpus{docs: []string{"hello привет helloпривет 123 π", "html-элемент"}}
	got := corpusScripts(c, NewCountPolicy(16))

	// Letters: hello twice and html are Latin, привет twice and элемент are
	// Cyrillic, π is in neither table. Both scripts meet in helloпривет and
	// in html-элемент, but only the former fuses them without a separator.
	//
	// Features: the first document gives hello (Latin), привет and the fused
	// token (Cyrillic, the rightmost run), π (another script) and 123
	// (undetermined); the second gives html and html- (Latin), элемент,
	// -элемент and the whole token (Cyrillic) and the hyphen (undetermined).
	want := scriptStats{
		letters:     [3]int64{14, 19, 1},
		tokens:      6,
		bothScripts: 2,
		fused:       1,
		features:    [4]int64{3, 5, 1, 2},
	}
	if got != want {
		t.Errorf("corpusScripts = %+v, want %+v", got, want)
	}
}

func TestFlooredPolicy(t *testing.T) {
	p := flooredPolicy{NewCountPolicy(16)}
	if got := p.Depth(40); got != 1 {
		t.Errorf("Depth(40) = %d, want 1 (the unfloored policy returns 0)", got)
	}
	if got, want := p.Depth(5), NewCountPolicy(16).Depth(5); got != want {
		t.Errorf("Depth(5) = %d, want %d", got, want)
	}
}
