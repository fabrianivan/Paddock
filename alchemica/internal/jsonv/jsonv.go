// Package jsonv reads decoded JSON values (from Jira, GitHub, the database) the way alchemica's
// first version (Python) read them: whole numbers stay whole, missing objects read as empty
// ones, and values print as Python's str() printed them.
package jsonv

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"strconv"
	"strings"
)

// Decode reads one JSON value. Numbers come back as json.Number, so a whole number is still
// whole when it's printed or sent on (Python kept ints as ints).
func Decode(r io.Reader) (any, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("extra data after the JSON value")
	}
	return v, nil
}

// DecodeBytes is Decode for a byte slice.
func DecodeBytes(raw []byte) (any, error) { return Decode(bytes.NewReader(raw)) }

// Obj is v as an object, or an empty one (Python's `v or {}`).
func Obj(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

// List is v as a list, or nil.
func List(v any) []any {
	l, _ := v.([]any)
	return l
}

// Text is v when it's a string, otherwise def.
func Text(v any, def string) string {
	if s, ok := v.(string); ok {
		return s
	}
	return def
}

// Truthy is Python's truth test for a JSON value: null, false, 0, "", [] and {} are false.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Or is Python's `a or b`.
func Or(a, b any) any {
	if Truthy(a) {
		return a
	}
	return b
}

// Str is a value as Python's str() (and f-strings) wrote it.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case json.Number:
		return Number(string(x))
	case float64:
		return FloatRepr(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Number writes a JSON number as Python printed it after json.loads: whole numbers as ints,
// anything with a fraction or an exponent as a float.
func Number(literal string) string {
	if !strings.ContainsAny(literal, ".eE") {
		if n, ok := new(big.Int).SetString(literal, 10); ok {
			return n.String()
		}
	}
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return literal
	}
	return FloatRepr(f)
}

// FloatRepr is Python's repr(float): the shortest digits that read back the same, in exponent
// form below 1e-4 and from 1e16, with ".0" on whole numbers.
func FloatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	digits := strconv.FormatFloat(f, 'e', -1, 64) // d.ddde±xx
	mantissa, exp, _ := strings.Cut(digits, "e")
	e, _ := strconv.Atoi(exp)
	if e < -4 || e >= 16 {
		sign := "+"
		if e < 0 {
			sign, e = "-", -e
		}
		ex := strconv.Itoa(e)
		if len(ex) < 2 {
			ex = "0" + ex
		}
		return mantissa + "e" + sign + ex
	}
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

// Int reads a whole number (a JSON number without a fraction).
func Int(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x), true
		}
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}
