package memory

import (
	"strings"
	"unicode"
)

// Tokens splits text for indexing and matching. SQLite's own tokenizers do not
// segment Chinese or Japanese (unicode61 treats a sentence as one word, trigram
// misses two-character words), so CJK runs become overlapping character pairs.
func Tokens(text string) []string {
	var out []string
	var word, run []rune
	flushWord := func() {
		if w := string(word); len(word) > 0 && !stopWords[w] && (len(word) > 1 || unicode.IsDigit(word[0])) {
			out = append(out, w)
		}
		word = word[:0]
	}
	flushRun := func() {
		if len(run) == 1 && !stopRune(run[0]) {
			out = append(out, string(run))
		}
		for i := 0; i+1 < len(run); i++ {
			if !stopRune(run[i]) && !stopRune(run[i+1]) {
				out = append(out, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) || r == 'ー':
			flushWord()
			run = append(run, r)
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			flushRun()
			word = append(word, r)
		default:
			flushWord()
			flushRun()
		}
	}
	flushWord()
	flushRun()
	return out
}

// stopRune marks characters that carry grammar rather than meaning. Hiragana is
// almost entirely inflection and particles.
func stopRune(r rune) bool {
	return unicode.Is(unicode.Hiragana, r) || strings.ContainsRune("的了是在我你他她它这那有和与就不也吗呢吧啊呀请把被让给对从到会能要想很都还再又之其何什么怎哪谁个们着过地得帮为以及或但", r)
}

var stopWords = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`an and are as at be been but by can could did do does for from had has have how if in into is it its
		me my no not of on or our please should so some such than that the their them then there these they this to up us was we were
		what when where which who why will with would you your just also let make use using about any all`) {
		m[w] = true
	}
	return m
}()

func tokenSet(text string) map[string]bool {
	set := map[string]bool{}
	for _, t := range Tokens(text) {
		set[t] = true
	}
	return set
}

// normalize reduces text to its words, without case, punctuation and spacing.
func normalize(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !unicode.IsMark(r) && !unicode.IsSymbol(r)
	}), " ")
}
