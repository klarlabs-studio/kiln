package proofstatement

import (
	_ "embed" // the producer's schema is the format's definition
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"
)

// provenanceV2Schema is the producer's JSON Schema for the payload, copied at
// the commit testdata/statement-v2/PIN names.
//
//go:embed provenance-v2.schema.json
var provenanceV2Schema []byte

// schema is kiln's own reader of the subset of JSON Schema 2020-12 the
// format uses. A keyword it doesn't know is an error when the schema is
// loaded, so a new keyword in the producer's schema fails closed instead of
// being ignored.
type schema struct {
	root     any
	defs     map[string]any
	patterns map[string]*regexp.Regexp
}

// annotations carry no constraint.
var annotations = map[string]bool{"$schema": true, "$id": true, "title": true, "description": true}

var keywords = map[string]bool{
	"type": true, "properties": true, "required": true, "additionalProperties": true, "const": true,
	"enum": true, "items": true, "minItems": true, "maxItems": true, "pattern": true, "minLength": true,
	"minimum": true, "$ref": true, "allOf": true, "if": true, "then": true, "else": true, "$defs": true,
}

func loadSchema(raw []byte) (*schema, error) {
	root, err := decodeStrict(raw)
	if err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	s := &schema{root: root, patterns: map[string]*regexp.Regexp{}}
	if obj, ok := root.(map[string]any); ok {
		if defs, ok := obj["$defs"].(map[string]any); ok {
			s.defs = defs
		}
	}
	if err := s.check(root); err != nil {
		return nil, fmt.Errorf("schema: %w", err)
	}
	return s, nil
}

// check refuses a keyword kiln doesn't know and compiles the patterns.
func (s *schema) check(node any) error {
	switch n := node.(type) {
	case bool:
		return nil
	case map[string]any:
		for k, v := range n {
			switch {
			case annotations[k]:
			case !keywords[k]:
				return fmt.Errorf("keyword %q is not one kiln reads", k)
			case k == "pattern":
				p, ok := v.(string)
				if !ok {
					return errors.New("pattern is not a string")
				}
				re, err := regexp.Compile(p)
				if err != nil {
					return fmt.Errorf("pattern %q: %w", p, err)
				}
				s.patterns[p] = re
			case k == "properties" || k == "$defs":
				m, ok := v.(map[string]any)
				if !ok {
					return fmt.Errorf("%s is not an object", k)
				}
				for _, sub := range m {
					if err := s.check(sub); err != nil {
						return err
					}
				}
			case k == "allOf":
				l, ok := v.([]any)
				if !ok {
					return errors.New("allOf is not a list")
				}
				for _, sub := range l {
					if err := s.check(sub); err != nil {
						return err
					}
				}
			case k == "items" || k == "additionalProperties" || k == "if" || k == "then" || k == "else":
				if err := s.check(v); err != nil {
					return err
				}
			case k == "$ref":
				name, ok := strings.CutPrefix(fmt.Sprint(v), "#/$defs/")
				if _, found := s.defs[name]; !ok || !found {
					return fmt.Errorf("$ref %v is not a local definition", v)
				}
			}
		}
		return nil
	}
	return fmt.Errorf("a schema is an object or a boolean, not %T", node)
}

// valid reports whether v matches node.
func (s *schema) valid(v, node any) bool {
	switch n := node.(type) {
	case bool:
		return n
	case map[string]any:
		for k, kv := range n {
			if !s.keyword(k, kv, n, v) {
				return false
			}
		}
		return true
	}
	return false
}

func (s *schema) keyword(k string, kv any, node map[string]any, v any) bool {
	switch k {
	case "type":
		return hasType(v, fmt.Sprint(kv))
	case "const":
		return jsonEqual(v, kv)
	case "enum":
		for _, e := range kv.([]any) {
			if jsonEqual(v, e) {
				return true
			}
		}
		return false
	case "$ref":
		name, _ := strings.CutPrefix(kv.(string), "#/$defs/")
		return s.valid(v, s.defs[name])
	case "allOf":
		for _, sub := range kv.([]any) {
			if !s.valid(v, sub) {
				return false
			}
		}
		return true
	case "if":
		if s.valid(v, kv) {
			if then, ok := node["then"]; ok {
				return s.valid(v, then)
			}
			return true
		}
		if els, ok := node["else"]; ok {
			return s.valid(v, els)
		}
		return true
	case "then", "else", "$defs":
		return true // read with "if", or definitions only
	}
	if annotations[k] {
		return true
	}
	switch val := v.(type) {
	case map[string]any:
		return s.objectKeyword(k, kv, node, val)
	case []any:
		return s.arrayKeyword(k, kv, val)
	case string:
		return s.stringKeyword(k, kv, val)
	case json.Number:
		if k == "minimum" {
			return compareNumbers(val, kv.(json.Number)) >= 0
		}
	}
	return true // a keyword for another type holds
}

func (s *schema) objectKeyword(k string, kv any, node, obj map[string]any) bool {
	switch k {
	case "properties":
		for name, sub := range kv.(map[string]any) {
			if pv, ok := obj[name]; ok && !s.valid(pv, sub) {
				return false
			}
		}
	case "required":
		for _, name := range kv.([]any) {
			if _, ok := obj[name.(string)]; !ok {
				return false
			}
		}
	case "additionalProperties":
		props, _ := node["properties"].(map[string]any)
		for name, pv := range obj {
			if _, known := props[name]; !known && !s.valid(pv, kv) {
				return false
			}
		}
	}
	return true
}

func (s *schema) arrayKeyword(k string, kv any, list []any) bool {
	switch k {
	case "items":
		for _, item := range list {
			if !s.valid(item, kv) {
				return false
			}
		}
	case "minItems":
		return compareNumbers(json.Number(fmt.Sprint(len(list))), kv.(json.Number)) >= 0
	case "maxItems":
		return compareNumbers(json.Number(fmt.Sprint(len(list))), kv.(json.Number)) <= 0
	}
	return true
}

func (s *schema) stringKeyword(k string, kv any, str string) bool {
	switch k {
	case "pattern":
		return s.patterns[kv.(string)].MatchString(str)
	case "minLength":
		return compareNumbers(json.Number(fmt.Sprint(utf8.RuneCountInString(str))), kv.(json.Number)) >= 0
	}
	return true
}

func hasType(v any, typ string) bool {
	switch typ {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		r, ok := new(big.Rat).SetString(n.String())
		return ok && r.IsInt()
	}
	return false
}

func compareNumbers(a, b json.Number) int {
	x, okA := new(big.Rat).SetString(a.String())
	y, okB := new(big.Rat).SetString(b.String())
	if !okA || !okB {
		return -2
	}
	return x.Cmp(y)
}

// jsonEqual is JSON equality: numbers by value, the rest structurally.
func jsonEqual(a, b any) bool {
	if x, ok := a.(json.Number); ok {
		y, ok := b.(json.Number)
		return ok && compareNumbers(x, y) == 0
	}
	return reflect.DeepEqual(a, b)
}
