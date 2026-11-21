package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// errSchemaKeyword means a contract schema uses a keyword this validator
// does not implement. Compiling fails instead of silently skipping the
// keyword, so a schema change can never weaken LLM output validation.
var errSchemaKeyword = errors.New("unsupported JSON Schema keyword")

// maxProblems caps how many validation problems one document reports.
const maxProblems = 30

// schema is a compiled JSON Schema. It implements the subset of draft
// 2020-12 that contracts/*.schema.json use, nothing more: the stdlib has no
// validator and the core takes no dependencies (CLAUDE.md).
type schema struct {
	types            []string
	properties       map[string]*schema
	required         []string
	closed           bool    // additionalProperties: false
	additional       *schema // additionalProperties: {schema}
	items            *schema
	enum             []any
	minLength        *int
	minItems         *int
	minimum          *float64
	maximum          *float64
	exclusiveMinimum *float64
	ref              string
	defs             map[string]*schema // shared by every node of one document
}

// isAnnotation reports keywords that carry no validation meaning.
func isAnnotation(kw string) bool {
	switch kw {
	case "$schema", "$id", "title", "description":
		return true
	}
	return false
}

func compileSchema(raw []byte) (*schema, error) {
	var doc map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("parse schema: %w", err)
	}
	defs := map[string]*schema{}
	if d, ok := doc["$defs"].(map[string]any); ok {
		for name, v := range d {
			node, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("$defs/%s: not an object", name)
			}
			s, err := compileNode(node, defs, "#/$defs/"+name)
			if err != nil {
				return nil, err
			}
			defs[name] = s
		}
	}
	return compileNode(doc, defs, "#")
}

func compileNode(node map[string]any, defs map[string]*schema, at string) (*schema, error) {
	s := &schema{defs: defs}
	for kw, v := range node {
		var err error
		switch kw {
		case "$defs":
			if at != "#" {
				err = fmt.Errorf("nested $defs")
			}
		case "type":
			s.types, err = stringList(v)
		case "properties":
			s.properties, err = compileMap(v, defs, at+"/properties")
		case "required":
			s.required, err = stringList(v)
		case "additionalProperties":
			switch a := v.(type) {
			case bool:
				s.closed = !a
			case map[string]any:
				s.additional, err = compileNode(a, defs, at+"/additionalProperties")
			default:
				err = fmt.Errorf("want bool or schema")
			}
		case "items":
			n, ok := v.(map[string]any)
			if !ok {
				err = fmt.Errorf("want a schema")
				break
			}
			s.items, err = compileNode(n, defs, at+"/items")
		case "enum":
			list, ok := v.([]any)
			if !ok {
				err = fmt.Errorf("want an array")
			}
			s.enum = list
		case "minLength":
			s.minLength, err = intPtr(v)
		case "minItems":
			s.minItems, err = intPtr(v)
		case "minimum":
			s.minimum, err = floatPtr(v)
		case "maximum":
			s.maximum, err = floatPtr(v)
		case "exclusiveMinimum":
			s.exclusiveMinimum, err = floatPtr(v)
		case "$ref":
			ref, ok := v.(string)
			if !ok || !strings.HasPrefix(ref, "#/$defs/") {
				err = fmt.Errorf("only local #/$defs/ references are supported, got %v", v)
				break
			}
			s.ref = strings.TrimPrefix(ref, "#/$defs/")
		default:
			if !isAnnotation(kw) {
				err = errSchemaKeyword
			}
		}
		if err != nil {
			return nil, fmt.Errorf("%s/%s: %w", at, kw, err)
		}
	}
	return s, nil
}

func compileMap(v any, defs map[string]*schema, at string) (map[string]*schema, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("want an object")
	}
	out := make(map[string]*schema, len(m))
	for name, raw := range m {
		node, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s: want a schema", name)
		}
		s, err := compileNode(node, defs, at+"/"+name)
		if err != nil {
			return nil, err
		}
		out[name] = s
	}
	return out, nil
}

func stringList(v any) ([]string, error) {
	switch t := v.(type) {
	case string:
		return []string{t}, nil
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, fmt.Errorf("want strings")
			}
			out = append(out, s)
		}
		return out, nil
	}
	return nil, fmt.Errorf("want a string or an array of strings")
}

func intPtr(v any) (*int, error) {
	n, ok := v.(json.Number)
	if !ok {
		return nil, fmt.Errorf("want an integer")
	}
	i, err := strconv.Atoi(n.String())
	if err != nil {
		return nil, fmt.Errorf("want an integer: %w", err)
	}
	return &i, nil
}

func floatPtr(v any) (*float64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return nil, fmt.Errorf("want a number")
	}
	f, err := n.Float64()
	if err != nil {
		return nil, fmt.Errorf("want a number: %w", err)
	}
	return &f, nil
}

// validate checks a JSON document and returns readable problems, each
// prefixed with a JSON Pointer to the offending value. Nil means valid.
func (s *schema) validate(doc []byte) []string {
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return []string{"not valid JSON: " + err.Error()}
	}
	if dec.More() {
		return []string{"not a single JSON document: unexpected data after the first value"}
	}
	var problems []string
	s.check(v, "", &problems)
	return problems
}

func (s *schema) check(v any, path string, out *[]string) {
	if len(*out) >= maxProblems {
		return
	}
	report := func(format string, args ...any) {
		if len(*out) < maxProblems {
			p := path
			if p == "" {
				p = "/"
			}
			*out = append(*out, p+": "+fmt.Sprintf(format, args...))
		}
	}
	if s.ref != "" {
		target, ok := s.defs[s.ref]
		if !ok {
			report("schema error: unknown $ref %q", s.ref)
			return
		}
		target.check(v, path, out)
	}
	if len(s.types) > 0 && !hasType(v, s.types) {
		report("want %s, got %s", strings.Join(s.types, " or "), describe(v))
		return
	}
	if len(s.enum) > 0 && !inEnum(v, s.enum) {
		report("%s is not one of %s", describe(v), enumList(s.enum))
	}
	switch t := v.(type) {
	case string:
		if s.minLength != nil && utf8.RuneCountInString(t) < *s.minLength {
			report("string shorter than %d characters", *s.minLength)
		}
	case json.Number:
		f, _ := t.Float64()
		if s.minimum != nil && f < *s.minimum {
			report("%s is less than the minimum %v", t, *s.minimum)
		}
		if s.maximum != nil && f > *s.maximum {
			report("%s is greater than the maximum %v", t, *s.maximum)
		}
		if s.exclusiveMinimum != nil && f <= *s.exclusiveMinimum {
			report("%s must be greater than %v", t, *s.exclusiveMinimum)
		}
	case []any:
		if s.minItems != nil && len(t) < *s.minItems {
			report("want at least %d items, got %d", *s.minItems, len(t))
		}
		if s.items != nil {
			for i, e := range t {
				s.items.check(e, path+"/"+strconv.Itoa(i), out)
			}
		}
	case map[string]any:
		for _, name := range s.required {
			if _, ok := t[name]; !ok {
				report("missing required property %q", name)
			}
		}
		names := make([]string, 0, len(t))
		for name := range t {
			names = append(names, name)
		}
		sort.Strings(names) // stable problem order for the model and for tests
		for _, name := range names {
			child := path + "/" + escapePointer(name)
			switch prop, ok := s.properties[name]; {
			case ok:
				prop.check(t[name], child, out)
			case s.additional != nil:
				s.additional.check(t[name], child, out)
			case s.closed:
				report("property %q is not allowed", name)
			}
		}
	}
}

func hasType(v any, types []string) bool {
	for _, t := range types {
		switch t {
		case "object":
			if _, ok := v.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := v.([]any); ok {
				return true
			}
		case "string":
			if _, ok := v.(string); ok {
				return true
			}
		case "boolean":
			if _, ok := v.(bool); ok {
				return true
			}
		case "null":
			if v == nil {
				return true
			}
		case "number":
			if _, ok := v.(json.Number); ok {
				return true
			}
		case "integer":
			if n, ok := v.(json.Number); ok {
				f, err := n.Float64()
				if err == nil && f == math.Trunc(f) && !math.IsInf(f, 0) {
					return true
				}
			}
		}
	}
	return false
}

func inEnum(v any, enum []any) bool {
	for _, e := range enum {
		switch a := e.(type) {
		case json.Number:
			if b, ok := v.(json.Number); ok {
				fa, _ := a.Float64()
				fb, _ := b.Float64()
				if fa == fb {
					return true
				}
			}
		default:
			if e == v {
				return true
			}
		}
	}
	return false
}

func enumList(enum []any) string {
	parts := make([]string, len(enum))
	for i, e := range enum {
		parts[i] = describe(e)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// describe names a value for a problem message. Strings are clipped: the
// message goes back to the model and into errors, not the whole chapter.
func describe(v any) string {
	switch t := v.(type) {
	case nil:
		return "null"
	case string:
		return strconv.Quote(clip(t, 40))
	case json.Number:
		return t.String()
	case bool:
		return strconv.FormatBool(t)
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	}
	return fmt.Sprintf("%T", v)
}

func escapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~", "~0"), "/", "~1")
}

func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
