package classify

import (
	"regexp"
	"strings"
)

// pattern is a regexp plus the literals a match cannot do without. regexp
// tries an expression like `(?i)\b(a|b|c)\b` at every byte of a description,
// so looking for the literals first makes the common "no match" answer
// cheap. The literals only decide whether re runs, never what it finds.
//
// TestPrefilterLiteralsAreRequired checks each list against its expression,
// and the TestPrefilterNeverHidesAMatch tests against generated and recorded
// text.
type pattern struct {
	re *regexp.Regexp
	// Every match holds, in any letter case, one of words where a word
	// starts or one of parts anywhere. Both are lower-case ASCII.
	words, parts []string
}

// patterns holds every compiled pattern so the tests can reach them all.
var patterns []*pattern

func compile(expr string) *pattern {
	p := &pattern{re: regexp.MustCompile(expr)}
	patterns = append(patterns, p)
	return p
}

func (p *pattern) word(literals ...string) *pattern {
	p.words = literals
	return p
}

func (p *pattern) part(literals ...string) *pattern {
	p.parts = literals
	return p
}

// haystack is a text prepared for literal search.
type haystack struct {
	lower string
	// unsure means lower is no guide to what (?i) matches in the text, so
	// the regexp has to run.
	unsure bool
}

// foldTraps are the runes outside ASCII that strings.ToLower or (?i) turn
// into an ASCII letter: capital I with dot above lowers to i, and (?i)
// matches long s as s and the Kelvin sign as k. To \b none of the three is
// a word character. A text holding one is not prefiltered.
// TestPrefilterFoldTraps checks the list against the Unicode tables.
const foldTraps = "\u0130\u017f\u212a"

func fold(text string) haystack {
	if strings.ContainsAny(text, foldTraps) {
		return haystack{unsure: true}
	}
	return haystack{lower: strings.ToLower(text)}
}

// isWordByte is \w, the characters \b tells apart from the rest.
func isWordByte(b byte) bool {
	return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

func startsWord(s, literal string) bool {
	for from := 0; ; {
		i := strings.Index(s[from:], literal)
		if i < 0 {
			return false
		}
		i += from
		if i == 0 || !isWordByte(s[i-1]) {
			return true
		}
		from = i + 1
	}
}

// possible reports whether re can match the text h was made from.
func (p *pattern) possible(h haystack) bool {
	if h.unsure {
		return true
	}
	for _, literal := range p.parts {
		if strings.Contains(h.lower, literal) {
			return true
		}
	}
	for _, literal := range p.words {
		if startsWord(h.lower, literal) {
			return true
		}
	}
	return false
}

func (p *pattern) match(text string, h haystack) bool {
	return p.possible(h) && p.re.MatchString(text)
}

func (p *pattern) findSubmatch(text string, h haystack) []string {
	if !p.possible(h) {
		return nil
	}
	return p.re.FindStringSubmatch(text)
}

func (p *pattern) findAllSubmatch(text string, h haystack) [][]string {
	if !p.possible(h) {
		return nil
	}
	return p.re.FindAllStringSubmatch(text, -1)
}

func (p *pattern) findAllSubmatchIndex(text string, h haystack) [][]int {
	if !p.possible(h) {
		return nil
	}
	return p.re.FindAllStringSubmatchIndex(text, -1)
}
