package steps

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// Agent messages use the syntax of Python's str.format, as alchemica's first version read them,
// so messages written for it keep their meaning:
//
//	{key}, {title}, …   the job's fields; an unknown {name} stays as written
//	{{ and }}           a literal { and }
//	{title:.40}         a format spec for text: [[fill]align][0][width][.precision][s]
//	{key!s}             the !s conversion (the only one that makes sense for text)
//
// What Python would reject when the step runs (a lone { or }, positional fields like {} and {0},
// a bad spec) is refused when the step is declared instead, and so are the lookups no message
// needs ({key.attr}, {key[0]}, !r, nested fields in a spec).

type piece struct {
	text  string // literal text, escapes resolved; or, for a field, its name
	field bool
	spec  textSpec
}

type textSpec struct {
	fill      rune
	align     rune // '<', '>' or '^'
	width     int  // -1: none
	precision int  // -1: none
}

const maxWidth = 10000

func parseMessage(msg string) ([]piece, error) {
	var out []piece
	var lit strings.Builder
	flush := func() {
		if lit.Len() > 0 {
			out = append(out, piece{text: lit.String()})
			lit.Reset()
		}
	}
	for i := 0; i < len(msg); {
		switch c := msg[i]; {
		case c == '{' && i+1 < len(msg) && msg[i+1] == '{':
			lit.WriteByte('{')
			i += 2
		case c == '}' && i+1 < len(msg) && msg[i+1] == '}':
			lit.WriteByte('}')
			i += 2
		case c == '}':
			return nil, errors.New("Single '}' encountered in format string")
		case c == '{':
			if i+1 == len(msg) {
				return nil, errors.New("Single '{' encountered in format string")
			}
			end := strings.IndexByte(msg[i+1:], '}')
			if end < 0 {
				return nil, errors.New("expected '}' before end of string")
			}
			raw := msg[i+1 : i+1+end]
			f, err := parseField(raw)
			if err != nil {
				return nil, fmt.Errorf("%q: %w", "{"+raw+"}", err)
			}
			flush()
			out = append(out, f)
			i += end + 2
		default:
			lit.WriteByte(c)
			i++
		}
	}
	flush()
	return out, nil
}

func parseField(raw string) (piece, error) {
	if strings.Contains(raw, "{") {
		return piece{}, errors.New("nested fields aren't supported")
	}
	name, rest := raw, ""
	if i := strings.IndexAny(raw, "!:"); i >= 0 {
		name, rest = raw[:i], raw[i:]
	}
	switch {
	case name == "" || allDigits(name):
		return piece{}, errors.New("positional fields aren't supported: name the field, like {key}")
	case strings.ContainsAny(name, ".["):
		return piece{}, errors.New("attribute and index lookups aren't supported")
	}
	if strings.HasPrefix(rest, "!") {
		conv := rest[1:]
		if i := strings.IndexByte(conv, ':'); i >= 0 {
			conv, rest = conv[:i], conv[i:]
		} else {
			rest = ""
		}
		switch conv {
		case "s":
		case "r", "a":
			return piece{}, fmt.Errorf("only the !s conversion is supported, not !%s", conv)
		case "":
			return piece{}, errors.New("end of string while looking for conversion specifier")
		default:
			return piece{}, fmt.Errorf("Unknown conversion specifier %s", conv)
		}
	}
	spec := textSpec{fill: ' ', align: '<', width: -1, precision: -1}
	if strings.HasPrefix(rest, ":") {
		var err error
		if spec, err = parseSpec(rest[1:]); err != nil {
			return piece{}, err
		}
	}
	return piece{text: name, field: true, spec: spec}, nil
}

// parseSpec reads a format spec the way CPython does for text.
func parseSpec(raw string) (textSpec, error) {
	s := []rune(raw)
	sp := textSpec{fill: ' ', align: '<', width: -1, precision: -1}
	isAlign := func(r rune) bool { return r == '<' || r == '>' || r == '^' || r == '=' }
	pos, fillGiven := 0, false
	switch {
	case len(s) >= 2 && isAlign(s[1]):
		sp.fill, sp.align, fillGiven, pos = s[0], s[1], true, 2
	case len(s) >= 1 && isAlign(s[0]):
		sp.align, pos = s[0], 1
	}
	at := func(chars string) bool { return pos < len(s) && strings.ContainsRune(chars, s[pos]) }
	switch {
	case at("+- "):
		return sp, errors.New("Sign not allowed in string format specifier")
	case at("z"):
		return sp, errors.New("Negative zero coercion (z) not allowed in string format specifier")
	case at("#"):
		return sp, errors.New("Alternate form (#) not allowed in string format specifier")
	}
	if !fillGiven && at("0") {
		sp.fill = '0'
		pos++
	}
	number := func() (int, bool) {
		start, n := pos, 0
		for pos < len(s) {
			d, ok := decimalDigit(s[pos])
			if !ok {
				break
			}
			n = n*10 + d
			if n > maxWidth {
				n = maxWidth + 1
			}
			pos++
		}
		return n, pos > start
	}
	if n, ok := number(); ok {
		sp.width = n
	}
	if at(",_") {
		return sp, fmt.Errorf("Cannot specify '%c' with 's'.", s[pos])
	}
	if at(".") {
		pos++
		n, ok := number()
		if !ok {
			return sp, errors.New("Format specifier missing precision")
		}
		sp.precision = n
	}
	switch rest := len(s) - pos; {
	case rest > 1:
		return sp, fmt.Errorf("Invalid format specifier %q for object of type 'str'", raw)
	case rest == 1 && s[pos] != 's':
		return sp, fmt.Errorf("Unknown format code '%c' for object of type 'str'", s[pos])
	}
	if sp.align == '=' {
		return sp, errors.New("'=' alignment not allowed in string format specifier")
	}
	if sp.width > maxWidth || sp.precision > maxWidth {
		return sp, fmt.Errorf("a width or precision above %d isn't supported", maxWidth)
	}
	return sp, nil
}

// decimalDigit is the value of a decimal digit in any script (Unicode Nd: ０-９, ٠-٩, …), as
// CPython reads widths and precisions. Nd digits come in runs of ten starting at zero.
func decimalDigit(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	for _, rg := range unicode.Nd.R16 {
		if lo, hi := rune(rg.Lo), rune(rg.Hi); r >= lo && r <= hi && (r-lo)%rune(rg.Stride) == 0 {
			return int((r-lo)/rune(rg.Stride)) % 10, true
		}
	}
	for _, rg := range unicode.Nd.R32 {
		if lo, hi := rune(rg.Lo), rune(rg.Hi); r >= lo && r <= hi && (r-lo)%rune(rg.Stride) == 0 {
			return int((r-lo)/rune(rg.Stride)) % 10, true
		}
	}
	return 0, false
}

// allDigits reports whether a field name is a number, which makes the field positional.
func allDigits(name string) bool {
	for _, r := range name {
		if _, ok := decimalDigit(r); !ok {
			return false
		}
	}
	return name != ""
}

func (sp textSpec) apply(v string) string {
	r := []rune(v)
	if sp.precision >= 0 && len(r) > sp.precision {
		r = r[:sp.precision]
	}
	if sp.width <= len(r) {
		return string(r)
	}
	pad := sp.width - len(r)
	left := 0
	switch sp.align {
	case '>':
		left = pad
	case '^':
		left = pad / 2
	}
	fill := string(sp.fill)
	return strings.Repeat(fill, left) + string(r) + strings.Repeat(fill, pad-left)
}

func render(pieces []piece, ctx map[string]string) string {
	var b strings.Builder
	for _, p := range pieces {
		if !p.field {
			b.WriteString(p.text)
			continue
		}
		v, ok := ctx[p.text]
		if !ok {
			v = "{" + p.text + "}" // Python's missing-key rule: the field stays as written, then is formatted
		}
		b.WriteString(p.spec.apply(v))
	}
	return b.String()
}
