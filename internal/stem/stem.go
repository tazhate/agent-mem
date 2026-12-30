// Package stem reduces Russian and English words to snowball stems so FTS5 matches word forms
// ("запечатан" finds "запечатанный").
package stem

import (
	"strings"
	"sync"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/kljensen/snowball/english"
	"github.com/kljensen/snowball/russian"
)

// fold maps "ё" to "е": Russian text uses both spellings for the same word.
var fold = strings.NewReplacer("ё", "е", "Ё", "е")

// Tokens splits text into lowercase words of letters and digits.
func Tokens(s string) []string {
	return strings.FieldsFunc(fold.Replace(strings.ToLower(s)), wordSplit)
}

func wordSplit(r rune) bool {
	return !unicode.IsLetter(r) && !unicode.IsDigit(r)
}

// Words calls fn for every token of s in order, as a slice of s: the text is not copied, put in
// lowercase or folded, unlike Tokens. A token is what Tokens splits on (letters and digits), so
// fn sees the same words in the same order, written as in s. Word takes such a token as it is
// and normalizes it itself; anything else that expects a lowercase token needs Tokens.
func Words(s string, fn func(word string)) {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if wordSplit(r) {
			i += size
			continue
		}
		start := i
		for i < len(s) {
			r, size = utf8.DecodeRuneInString(s[i:])
			if wordSplit(r) {
				break
			}
			i += size
		}
		fn(s[start:i])
	}
}

// cache memoizes stems: vocabulary is small compared to how often words repeat, and snowball
// dominates recall CPU without it. A plain map under an RWMutex: the lookups of one search are
// single-goroutine and key-boxing in a sync.Map cost more than the lock does.
var cache = struct {
	sync.RWMutex
	m map[string]string
}{m: map[string]string{}}

var cached atomic.Int64

// normalize returns the token in lowercase with "ё" folded to "е", as Tokens does for a whole
// text. It returns the string itself when it is already in that form, which is most tokens: no
// copy is made for them. A token only has to be built when it is spelled with "ё", so the
// Replacer that handles whole texts is not used here (it allocates its own buffer per call).
func normalize(s string) string {
	yo := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 'ё' || r == 'Ё' {
			yo = true
			break
		}
		i += size
	}
	if !yo {
		return strings.ToLower(s) // the same string when nothing changes
	}
	b := make([]byte, 0, len(s)+utf8.UTFMax)
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case 'ё', 'Ё':
			r = 'е'
		default:
			r = unicode.ToLower(r)
		}
		b = utf8.AppendRune(b, r)
		i += size
	}
	return string(b)
}

// Word stems one token, whatever its case and whether it is spelled with "ё" or "е": the token is
// lowercased and folded first, so a raw token cut out of a text by Words gives the same stem as
// the token Tokens produces from it. Mixed tokens (identifiers with digits) stay as they are.
func Word(w string) string {
	if w != "" {
		w = normalize(w)
	}
	cache.RLock()
	v, ok := cache.m[w]
	cache.RUnlock()
	if ok {
		return v
	}
	st := word(w)
	if cached.Load() < 500_000 {
		cache.Lock()
		if _, loaded := cache.m[w]; !loaded {
			cache.m[strings.Clone(w)] = st
			cached.Add(1)
		}
		cache.Unlock()
	}
	return st
}

func word(w string) string {
	if len(w) < 3 {
		return w
	}
	cyr, lat := false, false
	for _, r := range w {
		switch {
		case unicode.Is(unicode.Cyrillic, r):
			cyr = true
		case r < unicode.MaxASCII && unicode.IsLetter(r):
			lat = true
		case unicode.IsDigit(r):
			return w
		}
	}
	switch {
	case cyr && !lat:
		return russian.Stem(w, true)
	case lat && !cyr:
		return english.Stem(w, true)
	}
	return w
}

// Text returns the space-joined stems of every token in s.
func Text(s string) string {
	toks := Tokens(s)
	for i, t := range toks {
		toks[i] = Word(t)
	}
	return strings.Join(toks, " ")
}

// Query returns unique stems of s, dropping stop words, for building an FTS5 OR query.
func Query(s string) []string {
	seen := map[string]bool{}
	var out []string
	for _, t := range Tokens(s) {
		if stop[t] {
			continue
		}
		st := Word(t)
		if len(st) < 2 || seen[st] {
			continue
		}
		seen[st] = true
		out = append(out, st)
	}
	return out
}

var stop = func() map[string]bool {
	m := map[string]bool{}
	for w := range strings.FieldsSeq(`the a an and or of to in on for with is are was were be been it this that these those
	at by from as but not no do does did have has had i you we they he she my your our can could should would will
	what how why when where which who please just also about into than then there here so if
	и в во не что он на я с со как а то все она так его но да ты к у же вы за бы по только ее мне было
	вот от меня еще нет о из ему теперь когда даже ну вдруг ли если уже или ни быть был него до вас нибудь
	опять уж вам ведь там потом себя ничего ей может они тут где есть надо ней для мы тебя их чем была сам
	чтоб без будто чего раз тоже себе под будет ж тогда кто этот того потому этого какой совсем ним здесь
	этом один почти мой тем чтобы нее сейчас были куда зачем всех никогда можно при наконец два об другой
	хоть после над больше тот через эти нас про всего них какая много разве три эту моя впрочем хорошо
	свою этой перед иногда лучше чуть том нельзя такой им более всегда конечно всю между это давай сделай`) {
		m[w] = true
	}
	return m
}()
