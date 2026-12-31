// Package pystr gives Go the string rules alchemica's first version (Python) used, where they
// differ from Go's own and the difference would change which setting, token, company or line a
// value matches. JavaScript (the web app) follows the same Unicode rules as Python here.
package pystr

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
)

// Lower is Python's str.lower() and JavaScript's toLowerCase(): the full Unicode mapping, so "İ"
// becomes "i̇" (i and a combining dot) and a word-final "Σ" becomes "ς". Go's strings.ToLower
// uses the simple mapping ("İ" becomes "i"), which would make "İzmir" a different company id.
func Lower(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return cases.Lower(language.Und).String(s) // a Caser keeps state: one per call
		}
	}
	return strings.ToLower(s)
}

// EqualLower is Python's a.lower() == b.lower().
func EqualLower(a, b string) bool { return a == b || Lower(a) == Lower(b) }

// IsSpace is Python's str.isspace() for one character: Go's unicode.IsSpace plus the separators
// U+001C to U+001F.
func IsSpace(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) }

// Strip is Python's str.strip() with no argument.
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// SplitLines is Python's str.splitlines(): a line ends at \n, \r\n, \r, \v, \f, U+001C to U+001E,
// U+0085, U+2028 or U+2029, and the endings aren't kept. A file saved with old Mac line endings
// (\r) is several lines, not one.
func SplitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch r {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, s[start:i])
			i += size
			start = i
		case '\r':
			out = append(out, s[start:i])
			i += size
			if i < len(s) && s[i] == '\n' {
				i++
			}
			start = i
		default:
			i += size
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// Upper is Python's str.upper(): the full Unicode mapping, so "ß" becomes "SS".
func Upper(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return cases.Upper(language.Und).String(s)
		}
	}
	return strings.ToUpper(s)
}

// RStrip is Python's str.rstrip() with no argument.
func RStrip(s string) string { return strings.TrimRightFunc(s, IsSpace) }

// Head is Python's s[:n] for n >= 0: the first n characters (code points), not bytes, so a cut
// never splits a character.
func Head(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n { // n bytes hold at least n characters... or fewer: only then is there nothing to cut
		return s
	}
	i := 0
	for count := 0; i < len(s) && count < n; count++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

// Tail is Python's s[-n:] for n > 0: the last n characters (code points).
func Tail(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if len(s) <= n {
		return s
	}
	i := len(s)
	for count := 0; i > 0 && count < n; count++ {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// Len is Python's len(s): the number of code points.
func Len(s string) int { return utf8.RuneCountInString(s) }

// Repr is Python's repr() of a string, as alchemica's messages quoted values with {value!r}:
// single quotes unless the text holds one (and no double quote), with backslash escapes for the
// quote, backslashes and characters that don't print.
func Repr(s string) string {
	quote := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		quote = '"'
	}
	var b strings.Builder
	b.WriteRune(quote)
	for _, r := range s {
		switch {
		case r == quote || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == utf8.RuneError:
			b.WriteString(`�`)
		case r < 0x20 || r == 0x7f || !unicode.IsPrint(r) && r != ' ':
			switch {
			case r < 0x100:
				fmt.Fprintf(&b, `\x%02x`, r)
			case r < 0x10000:
				fmt.Fprintf(&b, `\u%04x`, r)
			default:
				fmt.Fprintf(&b, `\U%08x`, r)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteRune(quote)
	return b.String()
}

// Fields is Python's str.split() with no argument: the words between runs of whitespace.
func Fields(s string) []string { return strings.FieldsFunc(s, IsSpace) }

// Python's regular-expression classes for text, which RE2's ASCII-only \w, \d and \s don't match:
// put WordChars and SpaceChars inside [...]. Python's \b is a boundary between a WordChars
// character and anything else; see IsWord.
const (
	WordChars  = `\p{L}\p{N}_`
	Digit      = `\p{Nd}`
	SpaceChars = `\t\n\v\f\r\x{1c}-\x{20}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}`
)

// IsWord reports whether r is a character Python's \w matches.
func IsWord(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// DigitValue is the value of a decimal digit in any script (Python's int() reads them all).
func DigitValue(r rune) (int, bool) {
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	// Unicode keeps every script's digits together, 0 to 9 in order, so a run of them starts at a 0
	start := r
	for unicode.Is(unicode.Nd, start-1) {
		start--
	}
	return int(r-start) % 10, true
}
