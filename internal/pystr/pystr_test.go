package pystr

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Each function gives what Python gave, on thousands of random strings mixing Turkish and Greek
// letters, combining marks, and every line ending and space Python knows
// (testdata/python_strings.json, made by testdata/gen_python_strings.py).
func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "python_strings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		S     string   `json:"s"`
		Lower string   `json:"lower"`
		Lines []string `json:"lines"`
		Strip string   `json:"strip"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 3000 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		if got := Lower(c.S); got != c.Lower {
			t.Errorf("Lower(%q) = %q, Python %q", c.S, got, c.Lower)
		}
		if got := SplitLines(c.S); !slices.Equal(got, c.Lines) && !(len(got) == 0 && len(c.Lines) == 0) {
			t.Errorf("SplitLines(%q) = %q, Python %q", c.S, got, c.Lines)
		}
		if got := Strip(c.S); got != c.Strip {
			t.Errorf("Strip(%q) = %q, Python %q", c.S, got, c.Strip)
		}
	}
	if !EqualLower("İstanbul", "i̇stanbul") || EqualLower("İstanbul", "istanbul") {
		t.Error("EqualLower")
	}
}

func TestHeadTailUpper(t *testing.T) {
	for _, c := range []struct {
		s          string
		n          int
		head, tail string
	}{
		{"hello", 3, "hel", "llo"}, {"hello", 10, "hello", "hello"}, {"hello", 0, "", ""},
		{"héllo wörld", 4, "héll", "örld"}, {"日本語テキスト", 2, "日本", "スト"}, {"", 3, "", ""},
	} {
		if got := Head(c.s, c.n); got != c.head {
			t.Errorf("Head(%q, %d) = %q, want %q", c.s, c.n, got, c.head)
		}
		if got := Tail(c.s, c.n); got != c.tail {
			t.Errorf("Tail(%q, %d) = %q, want %q", c.s, c.n, got, c.tail)
		}
	}
	if Upper("straße info") != "STRASSE INFO" || Upper("warning") != "WARNING" {
		t.Error("Upper")
	}
	if RStrip("  x \t\r\n\x1f") != "  x" || Len("日本") != 2 {
		t.Error("RStrip / Len")
	}
}

// repr() and the regular-expression classes give what Python gave (testdata/python_re.json, made
// by testdata/gen_python_re.py).
func TestRegexClassesMatchPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "python_re.json"))
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Repr []struct {
			S    string `json:"s"`
			Repr string `json:"repr"`
		} `json:"repr"`
		Word, Digits, Spaces string
		DigitValues          []int `json:"digit_values"`
	}
	want.Word = ""
	var m map[string]json.RawMessage
	json.Unmarshal(raw, &m)
	json.Unmarshal(m["repr"], &want.Repr)
	json.Unmarshal(m["word_upto_3100"], &want.Word)
	json.Unmarshal(m["digits"], &want.Digits)
	json.Unmarshal(m["spaces"], &want.Spaces)
	json.Unmarshal(m["digit_values"], &want.DigitValues)
	for _, c := range want.Repr {
		if got := Repr(c.S); got != c.Repr {
			t.Errorf("Repr(%q) = %s, Python %s", c.S, got, c.Repr)
		}
	}
	class := func(chars string, limit rune) string {
		re := regexp.MustCompile(`^[` + chars + `]$`)
		var b strings.Builder
		for r := rune(0); r < limit; r++ {
			if r >= 0xd800 && r < 0xe000 {
				continue // surrogates aren't text
			}
			if re.MatchString(string(r)) {
				b.WriteRune(r)
			}
		}
		return b.String()
	}
	strip := func(s string) string {
		return strings.Map(func(r rune) rune {
			if r >= 0xd800 && r < 0xe000 {
				return -1
			}
			return r
		}, s)
	}
	compare := func(name, got, want string) {
		if got == want {
			return
		}
		g, w := map[rune]bool{}, map[rune]bool{}
		for _, r := range got {
			g[r] = true
		}
		for _, r := range want {
			w[r] = true
		}
		var extra, missing []string
		for r := range g {
			if !w[r] {
				extra = append(extra, fmt.Sprintf("U+%04X", r))
			}
		}
		for r := range w {
			if !g[r] {
				missing = append(missing, fmt.Sprintf("U+%04X", r))
			}
		}
		slices.Sort(extra)
		slices.Sort(missing)
		t.Errorf("%s: Go also matches %v; misses %v", name, extra, missing)
	}
	compare(`\w`, class(WordChars, 0x3100), strip(want.Word))
	compare(`\d`, class(Digit, 0x20000), want.Digits)
	compare(`\s`, class(SpaceChars, 0x20000), want.Spaces)
	var isWord strings.Builder
	for r := rune(0); r < 0x3100; r++ {
		if IsWord(r) && (r < 0xd800 || r >= 0xe000) {
			isWord.WriteRune(r)
		}
	}
	compare("IsWord", isWord.String(), strip(want.Word))
	i := 0
	for _, r := range want.Digits {
		if v, ok := DigitValue(r); !ok || v != want.DigitValues[i] {
			t.Errorf("DigitValue(U+%04X) = %d %v, Python %d", r, v, ok, want.DigitValues[i])
		}
		i++
	}
	if got := Fields(" a　b\x1fc  "); !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Errorf("Fields: %q", got)
	}
}
