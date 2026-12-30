package stem

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"
)

// TestWordConcurrent exercises the stem cache from many goroutines at once, with words that are
// cached and words that are new mixed together: every call must return the stem the uncached
// path computes, whatever another goroutine is doing.
func TestWordConcurrent(t *testing.T) {
	// Warm a shared vocabulary, then hit it from all sides alongside fresh words.
	base := []string{"запечатанный", "токены", "vault", "ошибки", "файл", "config", "running", "deploy"}
	for _, w := range base {
		_ = Word(w)
	}
	want := make(map[string]string, len(base))
	for _, w := range base {
		want[w] = word(w)
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(uint64(g), 1))
			for range 2000 {
				w := base[r.IntN(len(base))]
				if got := Word(w); got != want[w] {
					t.Errorf("Word(%q) = %q, want %q", w, got, want[w])
					return
				}
				// A word this goroutine is the first to ask for.
				fresh := fmt.Sprintf("word%dxy", r.IntN(1_000_000))
				if got, want := Word(fresh), word(fresh); got != want {
					t.Errorf("Word(%q) = %q, want %q", fresh, got, want)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestWordCacheKeyDoesNotRetainCallerString(t *testing.T) {
	// The key must be the word alone: a memory's whole text must not stay alive through a
	// suffix of it that happened to be passed to Word. The word is built from the clock so no
	// earlier test can have cached it (then Word would never reach the store).
	marker := uniqueWord(time.Now().UnixNano())
	text := strings.Repeat("padding ", 64) + marker
	w := text[len(text)-len(marker):]
	want := word(w)
	if got := Word(w); got != want {
		t.Fatalf("Word(%q) = %q, want %q", w, got, want)
	}
	lo := uintptr(unsafe.Pointer(unsafe.StringData(text)))
	hi := lo + uintptr(len(text))
	cache.RLock()
	var key string
	found := false
	for k := range cache.m {
		if k == w {
			key, found = k, true
			break
		}
	}
	cache.RUnlock()
	if !found {
		t.Fatalf("stem of %q not cached", w)
	}
	// key is the map's own copy of the key: its data must not lie inside text.
	if p := uintptr(unsafe.Pointer(unsafe.StringData(key))); lo <= p && p < hi {
		t.Fatalf("cache key %q points into the caller's string", key)
	}
	runtime.KeepAlive(text)
}

// uniqueWord spells n in Russian letters: the result is a token the stemmer reduces, unlike a
// token with digits in it.
func uniqueWord(n int64) string {
	letters := []rune("абвгдежзиклмнопрст")
	out := make([]rune, 0, 16)
	for n > 0 {
		out = append(out, letters[n%int64(len(letters))])
		n /= int64(len(letters))
	}
	return string(out)
}
