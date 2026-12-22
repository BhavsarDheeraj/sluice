package testupstream

import (
	"bytes"
	"encoding/json"
	"math"
	"strings"
)

// obj is a JSON object with ordered keys: alternating key, value. The real
// APIs emit fields in a fixed order, and so do we.
type obj []any

func (o obj) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i := 0; i+1 < len(o); i += 2 {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := marshal(o[i].(string))
		if err != nil {
			return nil, err
		}
		v, err := marshal(o[i+1])
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// marshal encodes like the providers do: compact, no HTML escaping.
func marshal(v any) ([]byte, error) {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

func mustJSON(v any) []byte {
	b, err := marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// MinimalJSON returns the JSON text of a small value valid against schema
// (an empty or unparsable schema yields "{}").
func MinimalJSON(schema json.RawMessage) string {
	var root map[string]any
	if json.Unmarshal(schema, &root) != nil || root == nil {
		return "{}"
	}
	return string(mustJSON(minVal(root, root, 0)))
}

// minimalArgs is MinimalJSON forced to an object, as tool input must be.
func minimalArgs(schema json.RawMessage) string {
	s := MinimalJSON(schema)
	if !strings.HasPrefix(s, "{") {
		return "{}"
	}
	return s
}

func minVal(root, s map[string]any, depth int) any {
	if s == nil || depth > 32 {
		return nil
	}
	if ref, ok := s["$ref"].(string); ok {
		return minVal(root, resolveRef(root, ref), depth+1)
	}
	if v, ok := s["const"]; ok {
		return v
	}
	if e, ok := s["enum"].([]any); ok && len(e) > 0 {
		return e[0]
	}
	for _, k := range []string{"anyOf", "oneOf"} {
		if alts, ok := s[k].([]any); ok && len(alts) > 0 {
			m, _ := alts[0].(map[string]any)
			return minVal(root, m, depth+1)
		}
	}
	if all, ok := s["allOf"].([]any); ok && len(all) > 0 {
		return minVal(root, mergeAllOf(root, s, all), depth+1)
	}
	switch schemaType(s) {
	case "object":
		props, _ := s["properties"].(map[string]any)
		req, _ := s["required"].([]any)
		out := obj{}
		for _, r := range req {
			name, _ := r.(string)
			p, _ := props[name].(map[string]any)
			out = append(out, name, minVal(root, p, depth+1))
		}
		return out
	case "array":
		n := int(num(s, "minItems", 0))
		out := make([]any, 0, n)
		prefix, _ := s["prefixItems"].([]any)
		items, _ := s["items"].(map[string]any)
		for i := range n {
			if i < len(prefix) {
				p, _ := prefix[i].(map[string]any)
				out = append(out, minVal(root, p, depth+1))
			} else {
				out = append(out, minVal(root, items, depth+1))
			}
		}
		return out
	case "string":
		return minString(s)
	case "integer":
		return int64(minNumber(s, true))
	case "number":
		return minNumber(s, false)
	case "boolean":
		return false
	}
	return nil
}

func schemaType(s map[string]any) string {
	switch t := s["type"].(type) {
	case string:
		return t
	case []any:
		for _, v := range t {
			if v != "null" {
				str, _ := v.(string)
				return str
			}
		}
		return "null"
	}
	if _, ok := s["properties"]; ok {
		return "object"
	}
	if _, ok := s["required"]; ok {
		return "object"
	}
	if _, ok := s["items"]; ok {
		return "array"
	}
	return ""
}

func resolveRef(root map[string]any, ref string) map[string]any {
	if !strings.HasPrefix(ref, "#") {
		return nil
	}
	var cur any = root
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#"), "/") {
		if part == "" {
			continue
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[part]
	}
	m, _ := cur.(map[string]any)
	return m
}

// mergeAllOf folds the object parts of allOf into one schema.
func mergeAllOf(root, s map[string]any, all []any) map[string]any {
	props, req := map[string]any{}, []any{}
	out := map[string]any{}
	add := func(m map[string]any) {
		for k, v := range m {
			switch k {
			case "allOf":
			case "properties":
				pm, _ := v.(map[string]any)
				for pk, pv := range pm {
					props[pk] = pv
				}
			case "required":
				r, _ := v.([]any)
				req = append(req, r...)
			default:
				out[k] = v
			}
		}
	}
	add(s)
	for _, a := range all {
		m, _ := a.(map[string]any)
		if r, ok := m["$ref"].(string); ok {
			m = resolveRef(root, r)
		}
		add(m)
	}
	if len(props) > 0 {
		out["properties"] = props
	}
	if len(req) > 0 {
		out["required"] = req
	}
	return out
}

func num(s map[string]any, k string, def float64) float64 {
	if v, ok := s[k].(float64); ok {
		return v
	}
	return def
}

func minString(s map[string]any) string {
	v := ""
	switch s["format"] {
	case "date-time":
		v = "2026-01-01T00:00:00Z"
	case "date":
		v = "2026-01-01"
	case "time":
		v = "00:00:00Z"
	case "email":
		v = "a@example.com"
	case "uri", "url":
		v = "https://example.com"
	case "uuid":
		v = "00000000-0000-4000-8000-000000000000"
	case "ipv4":
		v = "127.0.0.1"
	case "ipv6":
		v = "::1"
	case "hostname":
		v = "example.com"
	}
	if n := int(num(s, "minLength", 0)); len(v) < n {
		v += strings.Repeat("a", n-len(v))
	}
	return v
}

func minNumber(s map[string]any, integer bool) float64 {
	v := 0.0
	if lo, ok := s["minimum"].(float64); ok {
		v = lo
	}
	if lo, ok := s["exclusiveMinimum"].(float64); ok && v <= lo {
		v = lo + 1
		if integer {
			v = math.Floor(lo) + 1
		}
	}
	if hi, ok := s["maximum"].(float64); ok && v > hi {
		v = hi
	}
	if hi, ok := s["exclusiveMaximum"].(float64); ok && v >= hi {
		v = hi - 1
	}
	if integer {
		v = math.Ceil(v)
	}
	if m, ok := s["multipleOf"].(float64); ok && m > 0 && math.Mod(v, m) != 0 {
		v = math.Ceil(v/m) * m
	}
	return v
}
