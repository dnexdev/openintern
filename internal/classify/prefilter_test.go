package classify

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"regexp/syntax"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Marks in a shape, the folded outline of what a match can look like.
const (
	gap      = "\x00" // text the expression says nothing about
	boundary = "\x01" // \b
	nonWord  = "\x02" // one or more characters that are not \w
)

func onlyNonWord(re *syntax.Regexp) bool {
	if re.Op != syntax.OpCharClass {
		return false
	}
	for i := 0; i < len(re.Rune); i += 2 {
		for r := re.Rune[i]; r <= re.Rune[i+1] && r < 0x80; r++ {
			if isWordByte(byte(r)) {
				return false
			}
		}
	}
	return true
}

// shapes lists the outlines a match of re can take.
func shapes(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpLiteral:
		return []string{strings.ToLower(string(re.Rune))}
	case syntax.OpEmptyMatch:
		return []string{""}
	case syntax.OpWordBoundary:
		return []string{boundary}
	case syntax.OpCapture:
		return shapes(re.Sub[0])
	case syntax.OpQuest:
		return append(shapes(re.Sub[0]), "")
	case syntax.OpAlternate:
		var out []string
		for _, sub := range re.Sub {
			out = append(out, shapes(sub)...)
		}
		return out
	case syntax.OpConcat:
		out := []string{""}
		for _, sub := range re.Sub {
			var next []string
			for _, head := range out {
				for _, tail := range shapes(sub) {
					next = append(next, head+tail)
				}
			}
			out = next
		}
		return out
	case syntax.OpCharClass:
		if onlyNonWord(re) {
			return []string{nonWord}
		}
	case syntax.OpPlus:
		if onlyNonWord(re.Sub[0]) {
			return []string{nonWord}
		}
	case syntax.OpRepeat:
		if re.Min >= 1 && onlyNonWord(re.Sub[0]) {
			return []string{nonWord}
		}
	}
	return []string{gap}
}

// covered reports whether every text shaped like shape passes p.possible.
func covered(p *pattern, shape string) bool {
	for _, literal := range p.parts {
		if strings.Contains(shape, literal) {
			return true
		}
	}
	for _, literal := range p.words {
		for i := 1; i+len(literal) <= len(shape); i++ {
			if strings.HasPrefix(shape[i:], literal) && (shape[i-1:i] == boundary || shape[i-1:i] == nonWord) {
				return true
			}
		}
	}
	return false
}

func TestPrefilterLiteralsAreRequired(t *testing.T) {
	if len(patterns) != 25 {
		t.Fatalf("%d patterns, want 25", len(patterns))
	}
	for _, p := range patterns {
		for _, literal := range append(append([]string{}, p.words...), p.parts...) {
			if literal == "" || strings.ToLower(literal) != literal || strings.IndexFunc(literal, func(r rune) bool { return r < ' ' || r > '~' }) >= 0 {
				t.Errorf("%s: literal %q is not lower-case printable ASCII", p.re, literal)
			}
		}
		for _, literal := range p.words {
			if !isWordByte(literal[0]) {
				t.Errorf("%s: literal %q cannot start a word", p.re, literal)
			}
		}
		parsed, err := syntax.Parse(p.re.String(), syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		for _, shape := range shapes(parsed) {
			if !covered(p, shape) {
				shown := strings.NewReplacer(gap, "…", boundary, "|", nonWord, "␣").Replace(shape)
				t.Errorf("%s: a match shaped like %q holds none of the literals", p.re, shown)
			}
		}
	}
}

// The prefilter trusts strings.ToLower to turn only ASCII letters into ASCII
// letters, and (?i) to match ASCII letters only with ASCII letters. foldTraps
// has to name every rune for which that is false.
func TestPrefilterFoldTraps(t *testing.T) {
	var traps []rune
	for r := rune(0x80); r <= unicode.MaxRune; r++ {
		trap := unicode.ToLower(r) < 0x80
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			trap = trap || f < 0x80
		}
		if trap {
			traps = append(traps, r)
		}
	}
	if string(traps) != foldTraps {
		t.Fatalf("fold traps are %+q, the prefilter knows %+q", string(traps), foldTraps)
	}
	assertSlice(t, ExtractRoles("Re\u017fearch Scientist"), []string{"research"})
	assertSlice(t, ExtractDurationMonthsList("13 wee\u212as"), []int{3})
	assertSlice(t, ExtractRoles("\u0130ML intern"), []string{"ml"})
	assertSlice(t, ExtractTerms("SUMMER"), []string{"summer"})
}

func readMaybeGzip(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var reader io.Reader = file
	if strings.HasSuffix(path, ".gz") {
		if reader, err = gzip.NewReader(file); err != nil {
			t.Fatal(err)
		}
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func jsonStrings(value any, add func(string)) {
	switch v := value.(type) {
	case string:
		add(v)
	case []any:
		for _, item := range v {
			jsonStrings(item, add)
		}
	case map[string]any:
		for _, item := range v {
			jsonStrings(item, add)
		}
	}
}

// recordedTexts is every text in the recorded fixtures: the classifier corpus
// as the classifier sees it (title, description, both joined), and each
// string in the board responses and jobs the adapter and ingest tests replay.
func recordedTexts(t *testing.T) []string {
	t.Helper()
	seen := map[string]bool{}
	var texts []string
	add := func(text string) {
		if !seen[text] {
			seen[text] = true
			texts = append(texts, text)
		}
	}
	var golden struct {
		Cases []struct {
			Input classifierGoldenInput `json:"input"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(readMaybeGzip(t, "testdata/goldens.json.gz"), &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range golden.Cases {
		add(c.Input.Title)
		add(c.Input.Description)
		add(c.Input.Title + " " + c.Input.Description)
	}
	files := 0
	for _, dir := range []string{"../ats/testdata", "../ingest/testdata"} {
		err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || !strings.HasSuffix(strings.TrimSuffix(path, ".gz"), ".json") {
				return err
			}
			var value any
			if err := json.Unmarshal(readMaybeGzip(t, path), &value); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			files++
			jsonStrings(value, add)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(golden.Cases) < 6000 || files < 90 {
		t.Fatalf("fixtures went missing: %d classifier cases, %d board files", len(golden.Cases), files)
	}
	return texts
}

// generatedTexts builds titles and descriptions out of the pieces of every
// expression, so that matches, near misses and odd letter cases are common.
func generatedTexts(t *testing.T) (titles, descriptions []string) {
	t.Helper()
	words := []string{
		"the", "and", "of", "to", "in", "engineer", "engineering", "scientist", "developer", "manager", "systems",
		"design", "side", "end", "stack", "native", "learning", "vision", "language", "intelligence", "reliability",
		"2027", "2026", "2031", "1999", "20", "3", "12", "6", "18", "40", "x", "é", "ß", "Σ", "日本", "\xff",
		"class of 2027", "class of 1999", "3 to 6 months", "4-8 months", "6months", "10 – 12 weeks", "12-16 weeks",
		"16 weeks", "summer 2027", "fall 2031", "2027 start", "starting in 2026", "2026 intern", "co-op 2027",
	}
	for _, p := range patterns {
		parsed, err := syntax.Parse(p.re.String(), syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		for _, shape := range shapes(parsed) {
			for _, piece := range strings.FieldsFunc(shape, func(r rune) bool { return r <= 2 || r == ' ' }) {
				words = append(words, piece)
			}
		}
	}
	joins := []string{" ", " ", " ", " ", "", "-", "\n", "\t", "\u00a0", ", ", ". ", "/", "_", " – ", "—", "&nbsp;", "<br>"}
	rng := rand.New(rand.NewPCG(2026, 12))
	respell := func(word string) string {
		switch rng.IntN(10) {
		case 0:
			return strings.ToUpper(word)
		case 1:
			return strings.ToUpper(word[:1]) + word[1:]
		case 2: // each letter in a case of its own, fold traps included
			var b strings.Builder
			for _, r := range word {
				switch n := rng.IntN(8); {
				case n < 3:
					r = unicode.ToUpper(r)
				case n == 3 && r == 's':
					r = '\u017f'
				case n == 3 && r == 'k':
					r = '\u212a'
				case n == 3 && r == 'i':
					r = '\u0130'
				case n == 4 && r == 'i':
					r = '\u0131'
				}
				b.WriteRune(r)
			}
			return b.String()
		case 3: // near miss: a letter short
			return word[:len(word)-1]
		case 4: // near miss: glued to another letter
			return string(rune('a'+rng.IntN(26))) + word
		}
		return word
	}
	text := func(n int) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteString(joins[rng.IntN(len(joins))])
			}
			b.WriteString(respell(words[rng.IntN(len(words))]))
		}
		return b.String()
	}
	for range 3_000 {
		titles = append(titles, text(1+rng.IntN(7)))
	}
	for range 300 {
		descriptions = append(descriptions, text(20+rng.IntN(180)))
	}
	return titles, descriptions
}

// hiddenMatch scans texts with every pattern the prefilter skips and fails
// when one matches. It returns how often each pattern was skipped.
func hiddenMatch(t *testing.T, texts []string) (skipped []int) {
	t.Helper()
	skipped = make([]int, len(patterns))
	for _, text := range texts {
		h := fold(text)
		for i, p := range patterns {
			if p.possible(h) {
				continue
			}
			skipped[i]++
			if at := p.re.FindStringIndex(text); at != nil {
				t.Fatalf("%s matches %q in %q, but the prefilter skips it", p.re, text[at[0]:at[1]], text)
			}
		}
	}
	return skipped
}

// Every scan goes through pattern.possible, and a scan it lets through is
// the scan the code ran before. So answers can only change where possible
// says no and the expression would have matched: there must be no such text.
func TestPrefilterNeverHidesAMatch(t *testing.T) {
	titles, descriptions := generatedTexts(t)
	texts := append(titles, descriptions...)
	skipped := hiddenMatch(t, texts)
	matched, unsure := make([]int, len(patterns)), 0
	for _, text := range texts {
		h := fold(text)
		if h.unsure {
			unsure++
		}
		for i, p := range patterns {
			if p.possible(h) && p.re.MatchString(text) {
				matched[i]++
			}
		}
	}
	for i, p := range patterns {
		if skipped[i] < 500 || matched[i] < 10 {
			t.Errorf("%s: %d texts skipped and %d matched, too few to tell", p.re, skipped[i], matched[i])
		}
	}
	if unsure < 200 {
		t.Errorf("only %d texts with fold traps", unsure)
	}
}

// prefilterSwept names the patterns, literals and classifier corpus for which
// the scan of every recorded fixture below last came out clean. The scan
// costs more than the prefilter saves in a test run, so it runs only when
// one of them has changed, and then asks for the new name to be written here.
const prefilterSwept = "ac6fcbb783e91e59"

func TestPrefilterNeverHidesAMatchInFixtures(t *testing.T) {
	digest := sha256.New()
	for _, p := range patterns {
		fmt.Fprintf(digest, "%s\n%q\n%q\n", p.re, p.words, p.parts)
	}
	digest.Write([]byte(foldTraps))
	digest.Write(readMaybeGzip(t, "testdata/goldens.json.gz"))
	name := hex.EncodeToString(digest.Sum(nil))[:16]
	if name == prefilterSwept {
		return
	}
	texts := recordedTexts(t)
	hiddenMatch(t, texts)
	t.Fatalf("the patterns or the corpus changed; no match is hidden in the %d recorded texts, so set prefilterSwept to %q", len(texts), name)
}

// The same question asked of whole answers: with the prefilter switched off
// (an empty literal is in every text), every extractor returns what it
// returns with it on.
func TestPrefilterKeepsGeneratedAnswers(t *testing.T) {
	titles, descriptions := generatedTexts(t)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	answers := func() []any {
		var out []any
		for i, title := range titles {
			description := titles[len(titles)-1-i]
			if i < len(descriptions) {
				description = descriptions[i]
			}
			text := title + " " + description
			cohort, year := ExtractCohortYear(text, now), 0
			if cohort != nil {
				year = *cohort
			}
			out = append(out, PassesInternshipTitleGate(title), IsTechInternship(title, description),
				ExtractRoles(title, description), ExtractTerms(text), year, ExtractTermYears(text, cohort, now),
				ExtractDurationMonthsList(text))
		}
		return out
	}
	filtered := answers()
	saved := make([]pattern, len(patterns))
	for i, p := range patterns {
		saved[i] = *p
		p.parts = []string{""}
	}
	defer func() {
		for i, p := range patterns {
			*p = saved[i]
		}
	}()
	unfiltered := answers()
	for i := range filtered {
		if !reflect.DeepEqual(filtered[i], unfiltered[i]) {
			t.Fatalf("title %q, answer %d: %v with the prefilter, %v without", titles[i/7], i%7, filtered[i], unfiltered[i])
		}
	}
}
