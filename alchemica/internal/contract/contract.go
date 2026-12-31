// Package contract checks that this server's JSON has the same shape as the fixtures recorded
// from alchemica's Python version (testdata/python): the same fields, with the same types. The
// web app was written against that API, so matching shapes is what keeps it working unchanged.
//
// Values aren't compared, only structure. A fixture is a sample, so:
//   - a null in the fixture says nothing about the type and matches anything;
//   - an array's elements are merged into one shape, and a field that only some elements have is
//     optional, unless Options.Variants names the fields that tell kinds of element apart (an
//     event's "type", a step's "kind"): then each element is checked against the merged shape of
//     its own kind;
//   - objects whose keys are data (company ids, user ids) are named in Options.Dicts and compared
//     value by value.
package contract

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
)

// The recorded responses, in the package (only tests import it), so they're found however the
// tests are built (-trimpath too).
//
//go:embed testdata/python
var fixtures embed.FS

// Options tune a comparison. Paths look like "user.memberships", "items[].repo" or
// "workspaces.*.jira"; an array's elements are "items[]" ("[]" at the top).
type Options struct {
	Dicts []string // objects whose keys are data, not fields
	// Pending are paths this port doesn't fill in yet: there it may send null or leave the field
	// out. Anything else it sends there is checked as usual, and a pending path that is filled in
	// anywhere is reported, so the list can only shrink.
	Pending []string
	Extra   []string // fields this version adds on purpose
	// Variants maps an array element path to the fields that tell kinds of element apart, most
	// general first and separated by commas; nested fields are dotted ("type,data.kind,data.status":
	// a step event's fields depend on its kind and on whether it starts or ends). An element is
	// checked against the samples that share all of those values, or, when the fixture has none,
	// the most leading ones; the first must match some sample.
	Variants map[string]string
}

type shape struct {
	kind     string // null | bool | number | string | array | object | dict | any
	nullable bool
	fields   map[string]*field
	elem     *shape            // array elements, or dict values
	tag      string            // arrays with a Variants entry: the field that tells elements apart
	variants map[string]*shape // … and the merged shape of each kind of element
}

type field struct {
	shape    *shape
	optional bool
}

func kindOf(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case float64, json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return fmt.Sprintf("%T", v)
}

// tagsOf are the values of an element's tag fields, most general first; [] when the first is
// missing (the element is then of no known kind).
func tagsOf(e any, tag string) []string {
	var out []string
	for i, field := range strings.Split(tag, ",") {
		var v any = e
		for _, part := range strings.Split(strings.TrimSpace(field), ".") {
			m, _ := v.(map[string]any)
			v = m[part]
		}
		s, _ := v.(string)
		if i == 0 && s == "" {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// kindKeys are the keys an element's samples are filed under: each leading run of its tags.
func kindKeys(tags []string) []string {
	out := make([]string, len(tags))
	for i := range tags {
		out[i] = strings.Join(tags[:i+1], "\x00")
	}
	return out
}

func build(v any, path string, o *Options, used map[string]bool) *shape {
	s := &shape{kind: kindOf(v)}
	switch x := v.(type) {
	case nil:
		s.nullable = true
	case []any:
		ep := path + "[]"
		s.tag = o.Variants[ep]
		if s.tag != "" {
			used[ep] = true
		}
		for _, e := range x {
			s.elem = merge(s.elem, build(e, ep, o, used))
			for _, k := range kindKeys(tagsOf(e, s.tag)) {
				if s.variants == nil {
					s.variants = map[string]*shape{}
				}
				s.variants[k] = merge(s.variants[k], build(e, ep, o, used))
			}
		}
		for t, v := range s.variants {
			s.variants[t] = backfill(v, s.elem)
		}
	case map[string]any:
		if slices.Contains(o.Dicts, path) {
			s.kind = "dict"
			for _, e := range x {
				s.elem = merge(s.elem, build(e, join(path, "*"), o, used))
			}
			return s
		}
		s.fields = map[string]*field{}
		for k, e := range x {
			s.fields[k] = &field{shape: build(e, join(path, k), o, used)}
		}
	}
	return s
}

// backfill completes what one kind's samples leave open (an empty list, a null) from what the
// samples of all kinds show, keeping the kind's own fields and which of them are optional: one
// kind's needs = [] mustn't make its needs accept anything.
func backfill(v, all *shape) *shape {
	switch {
	case v == nil:
		return all
	case all == nil:
		return v
	case v.kind == "null" && all.kind != "null":
		out := *all
		out.nullable = true
		return &out
	case v.kind != all.kind:
		return v
	}
	out := *v
	out.elem = backfill(v.elem, all.elem)
	if v.fields != nil && all.fields != nil {
		out.fields = map[string]*field{}
		for k, f := range v.fields {
			if g, ok := all.fields[k]; ok {
				out.fields[k] = &field{shape: backfill(f.shape, g.shape), optional: f.optional}
			} else {
				out.fields[k] = f
			}
		}
	}
	return &out
}

func merge(a, b *shape) *shape {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.kind == "null":
		b.nullable = true
		return b
	case b.kind == "null":
		a.nullable = true
		return a
	case a.kind != b.kind:
		return &shape{kind: "any", nullable: a.nullable || b.nullable}
	}
	out := &shape{kind: a.kind, nullable: a.nullable || b.nullable, elem: merge(a.elem, b.elem), tag: a.tag}
	if len(a.variants)+len(b.variants) > 0 {
		out.variants = map[string]*shape{}
		for _, vs := range []map[string]*shape{a.variants, b.variants} {
			for t, v := range vs {
				out.variants[t] = merge(out.variants[t], v)
			}
		}
	}
	if a.kind == "object" {
		out.fields = map[string]*field{}
		for k, f := range a.fields {
			if g, ok := b.fields[k]; ok {
				out.fields[k] = &field{shape: merge(f.shape, g.shape), optional: f.optional || g.optional}
			} else {
				out.fields[k] = &field{shape: f.shape, optional: true}
			}
		}
		for k, g := range b.fields {
			if _, ok := a.fields[k]; !ok {
				out.fields[k] = &field{shape: g.shape, optional: true}
			}
		}
	}
	return out
}

func join(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

type run struct {
	o      *Options
	diffs  []string
	filled map[string]bool // pending paths that came out filled in somewhere
}

func (r *run) add(path, format string, args ...any) {
	if path == "" {
		path = "(top)"
	}
	r.diffs = append(r.diffs, path+": "+fmt.Sprintf(format, args...))
}

// Diff lists where got differs in shape from want (both decoded JSON). An empty result means
// got is a drop-in replacement for want.
func Diff(want, got any, o Options) []string {
	if want == nil {
		return []string{"(top): the fixture is empty, so it can't vouch for anything"}
	}
	r := &run{o: &o, filled: map[string]bool{}}
	used := map[string]bool{}
	r.check(build(want, "", &o, used), got, "")
	for _, p := range o.Pending {
		if r.filled[p] {
			r.add(p, "listed as pending, but it's filled in now: remove it from Pending")
		}
	}
	for _, p := range slices.Sorted(maps.Keys(o.Variants)) {
		if !used[p] {
			r.add(p, "listed in Variants, but the fixture has no list there")
		}
	}
	sort.Strings(r.diffs)
	return r.diffs
}

func (r *run) check(want *shape, got any, path string) {
	if slices.Contains(r.o.Pending, path) {
		if got == nil {
			return // not filled in yet, as expected
		}
		r.filled[path] = true
	}
	if want == nil || want.kind == "null" || want.kind == "any" {
		return // the fixture doesn't say what goes here
	}
	gk := kindOf(got)
	if gk == "null" {
		if !want.nullable {
			r.add(path, "null, but the Python version sends %s", describe(want))
		}
		return
	}
	wk := want.kind
	if wk == "dict" {
		wk = "object"
	}
	if gk != wk {
		r.add(path, "%s, but the Python version sends %s", gk, describe(want))
		return
	}
	switch x := got.(type) {
	case []any:
		ep := path + "[]"
		for _, e := range x { // an empty list is a valid list of anything
			elem := want.elem
			if want.tag != "" {
				keys := kindKeys(tagsOf(e, want.tag))
				var v *shape
				for i := len(keys) - 1; i >= 0 && v == nil; i-- { // the most specific kind the fixture has
					v = want.variants[keys[i]]
				}
				if v == nil {
					first, _, _ := strings.Cut(want.tag, ",")
					t := ""
					if len(keys) > 0 {
						t = keys[0]
					}
					r.add(ep, "%s %q isn't a kind the Python version's fixture has (it has %s)", first, t, strings.Join(sortedKeys(want.variants), ", "))
					continue
				}
				elem = v
			}
			r.check(elem, e, ep)
		}
	case map[string]any:
		if want.kind == "dict" {
			for _, e := range x {
				r.check(want.elem, e, join(path, "*"))
			}
			return
		}
		for k, f := range want.fields {
			e, ok := x[k]
			if !ok {
				if !f.optional && !slices.Contains(r.o.Pending, join(path, k)) {
					r.add(join(path, k), "missing")
				}
				continue
			}
			r.check(f.shape, e, join(path, k))
		}
		for k := range x {
			if _, ok := want.fields[k]; !ok && !slices.Contains(r.o.Extra, join(path, k)) {
				r.add(join(path, k), "not in the Python version (list it in Extra if it's meant to be new)")
			}
		}
	}
}

// sortedKeys are the kinds the fixture has (their first tag only).
func sortedKeys(m map[string]*shape) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		if !strings.Contains(k, "\x00") {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func describe(s *shape) string {
	switch s.kind {
	case "array":
		return "a list"
	case "object", "dict":
		return "an object"
	}
	return "a " + s.kind
}

// Fixture loads a recorded response, e.g. Fixture("personal/config").
func Fixture(name string) (any, error) {
	raw, err := fixtures.ReadFile("testdata/python/" + name + ".json")
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if v == nil {
		return nil, fmt.Errorf("%s: the fixture is null", name)
	}
	return v, nil
}
