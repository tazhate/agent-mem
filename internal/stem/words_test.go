package stem

import (
	"strings"
	"testing"
	"unsafe"
)

// A memory body of the size the live database holds: mixed Russian and English, paths, digits.
const benchBody = `Vault токен запечатан в ~/.vault-token: файл читается хуком при старте демона.
The token is sealed at 03:15 every night; see internal/store/store.go:59 and k8s/deploy.yaml.
Отчёт по ошибкам (ёЁ) и конфигу config.toml, commit 8038, checksum 4819.
 vault Vault VAULT токен токена токеном token tokens running runs config configuration
`

// TestWordsMatchesTokens is the contract Words is used under: it yields exactly the runs of
// letters and digits that Tokens splits on, in order, as slices of the input. The engine scores
// a memory by the tokens of its text, so a token Words misses is a query stem that memory would
// stop matching.
func TestWordsMatchesTokens(t *testing.T) {
	cases := map[string]string{
		"empty":        "",
		"separators":   " \t\n\r.,;:!?()[]{}<>\"'`~!@#$%^&*-_=+/\\|",
		"ascii":        "Vault TOKEN tokens running runs k8s config.toml",
		"russian":      "Отчёт по ошибкам: ёлка, Ёлка, запечатанный, токеном",
		"mixed":        "по-русском camelsCase snake_case kebab-case v1.2.3 alpha42 42alpha",
		"digits":       "03:15 8038 4819 1 12 123 1234",
		"unicode sp":   "перед\u00a0после a\u200bb ﬁnal ﬂag",
		"other alph":   "中文 العربية ελληνικά 日本語 한국어 עברית",
		"invalid utf8": "ток\xffdен.token\xfe\xfd",
		"long":         strings.Repeat(benchBody, 20),
	}
	for name, s := range cases {
		// The same text through both paths. The engine scores a memory by the stems of its
		// tokens, so both paths must give the same stems in the same order.
		var want []string
		for _, w := range Tokens(s) {
			want = append(want, Word(w))
		}
		var got []string
		Words(s, func(w string) { got = append(got, Word(w)) })
		if len(got) != len(want) {
			t.Errorf("%s: Words gives %d tokens, Tokens %d", name, len(got), len(want))
			continue
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("%s: token %d: Words gives stem %q, Tokens gives %q", name, i, got[i], want[i])
			}
		}
		// every token must be a slice of s: no copy was made
		base := uintptr(unsafe.Pointer(unsafe.StringData(s)))
		end := base + uintptr(len(s))
		Words(s, func(w string) {
			if p := uintptr(unsafe.Pointer(unsafe.StringData(w))); p < base || p >= end {
				t.Errorf("%s: token %q is not a slice of the input", name, w)
			}
		})
	}
}

// TestWordSplit checks the split itself against a fixed expectation. TestWordsMatchesTokens only
// proves that Words and Tokens agree; they share wordSplit, so a change to it would move both and
// stay invisible there. A token is a run of letters and digits: identifiers like k8s and version
// numbers are single tokens, punctuation and whitespace separate them. Words hands out the tokens
// as they are written (case and "ё" kept); Word normalizes each one.
func TestWordSplit(t *testing.T) {
	s := " k8s v1.2.3 alpha42 42alpha 8038 по-русски\n\tconfig.toml,C++ \"quoted\" ёлка/Ёлка "
	var got []string
	Words(s, func(w string) { got = append(got, w) })
	want := []string{"k8s", "v1", "2", "3", "alpha42", "42alpha", "8038", "по", "русски", "config", "toml", "C", "quoted", "ёлка", "Ёлка"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("Words = %q, want %q", got, want)
	}
}

// TestWordNormalizesRawToken: Word is handed raw tokens by Words (uppercase, "ё"), the same
// stems must come out as for the tokens Tokens produces.
func TestWordNormalizesRawToken(t *testing.T) {
	pairs := [][2]string{
		{"Vault", "vault"}, {"VAULT", "vault"}, {"ЁЛКА", "елка"}, {"ёлка", "елка"}, {"Отчёт", "отчет"},
		{"Запечатанный", "запечатанный"}, {"TOKENS", "tokens"}, {"K8S", "k8s"}, {"Bash", "bash"},
	}
	for _, p := range pairs {
		if a, b := Word(p[0]), Word(p[1]); a != b {
			t.Errorf("Word(%q) = %q, Word(%q) = %q", p[0], a, p[1], b)
		}
	}
}
