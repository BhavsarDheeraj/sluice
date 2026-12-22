package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
)

// object is a JSON object that keeps key order. Property order steers the
// order in which the model writes fields, so the sanitizer must not shuffle it.
type object struct {
	keys []string
	vals map[string]any
}

func (o *object) get(k string) (any, bool) { v, ok := o.vals[k]; return v, ok }

func (o *object) set(k string, v any) {
	if _, ok := o.vals[k]; !ok {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *object) del(k string) {
	if _, ok := o.vals[k]; !ok {
		return
	}
	delete(o.vals, k)
	for i, key := range o.keys {
		if key == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

func (o *object) rename(from, to string) {
	for i, key := range o.keys {
		if key == from {
			o.keys[i] = to
		}
	}
	o.vals[to] = o.vals[from]
	delete(o.vals, from)
}

func (o *object) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		kb, _ := marshalNoEscape(k)
		vb, err := marshalNoEscape(o.vals[k])
		if err != nil {
			return nil, err
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func decodeOrdered(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

func decodeValue(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return tok, nil
	}
	switch d {
	case '{':
		o := &object{vals: map[string]any{}}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := decodeValue(dec)
			if err != nil {
				return nil, err
			}
			o.set(kt.(string), v)
		}
		_, err := dec.Token()
		return o, err
	case '[':
		arr := []any{}
		for dec.More() {
			v, err := decodeValue(dec)
			if err != nil {
				return nil, err
			}
			arr = append(arr, v)
		}
		_, err := dec.Token()
		return arr, err
	}
	return nil, errors.New("unexpected delimiter")
}

var supportedFormats = map[string]bool{
	"date-time": true, "time": true, "date": true, "duration": true, "email": true,
	"hostname": true, "uri": true, "ipv4": true, "ipv6": true, "uuid": true,
}

// Lookaround and backreferences are outside Anthropic's regex subset.
var unsupportedRegex = regexp.MustCompile(`\(\?<?[=!]|\\[1-9]|\\k<`)

// errRecursiveSchema means the schema refers to itself through a local $ref.
// Anthropic can't compile recursive schemas, so callers fall back to plain
// instructions (response_format) or a non-strict tool.
var errRecursiveSchema = errors.New("recursive schemas are not supported")

// sanitizeSchema rewrites a JSON Schema into the subset Anthropic's structured
// outputs accept: every object gets additionalProperties:false and, when it
// has properties, all of them required; unsupported constraints (including a
// map-style additionalProperties schema) move into description; oneOf becomes
// anyOf. Local $ref/$defs/definitions stay, unless they form a cycle.
func sanitizeSchema(raw json.RawMessage) (json.RawMessage, error) {
	v, err := decodeOrdered(raw)
	if err != nil {
		return nil, err
	}
	if recursive(v) {
		return nil, errRecursiveSchema
	}
	sanitizeNode(v)
	return marshalNoEscape(v)
}

// noted keywords are outside Anthropic's schema subset; their value is kept
// as a hint in the description instead.
var noted = map[string]bool{
	"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	"minLength": true, "maxLength": true, "maxItems": true, "uniqueItems": true, "contains": true,
	"minContains": true, "maxContains": true, "minProperties": true, "maxProperties": true, "propertyNames": true,
	"patternProperties": true, "dependentRequired": true, "dependentSchemas": true, "dependencies": true,
	"if": true, "then": true, "else": true, "not": true, "unevaluatedProperties": true, "unevaluatedItems": true,
}

func sanitizeNode(v any) {
	o, ok := v.(*object)
	if !ok {
		return
	}
	_, hadAP := o.vals["additionalProperties"]
	var notes []string
	note := func(k, label string) {
		val := o.vals[k]
		s, isStr := val.(string)
		if !isStr {
			b, _ := marshalNoEscape(val)
			s = string(b)
		}
		notes = append(notes, label+": "+s)
		o.del(k)
	}
	for _, k := range append([]string(nil), o.keys...) {
		val := o.vals[k]
		switch {
		case k == "properties" || k == "$defs" || k == "definitions":
			if m, ok := val.(*object); ok {
				for _, pk := range m.keys {
					sanitizeNode(m.vals[pk])
				}
			}
		case k == "items" || k == "anyOf" || k == "allOf" || k == "oneOf" || k == "prefixItems":
			if arr, ok := val.([]any); ok {
				for _, s := range arr {
					sanitizeNode(s)
				}
			} else {
				sanitizeNode(val)
			}
		case k == "additionalProperties":
			if _, ok := val.(bool); !ok {
				note(k, "values") // a map: only false is accepted, so describe the value schema
			}
		case noted[k]:
			note(k, k)
		case k == "minItems":
			if n, ok := val.(json.Number); !ok || (n.String() != "0" && n.String() != "1") {
				note(k, k)
			}
		case k == "pattern":
			if s, ok := val.(string); ok && unsupportedRegex.MatchString(s) {
				note(k, k)
			}
		case k == "format":
			if s, ok := val.(string); ok && !supportedFormats[s] {
				note(k, k)
			}
		}
	}
	if oneOf, ok := o.get("oneOf"); ok {
		if _, has := o.get("anyOf"); !has {
			o.rename("oneOf", "anyOf")
		} else {
			allOf, _ := o.vals["allOf"].([]any)
			sub := &object{vals: map[string]any{}}
			sub.set("anyOf", oneOf)
			o.set("allOf", append(allOf, sub))
			o.del("oneOf")
		}
	}
	props, hasProps := o.vals["properties"].(*object)
	if hasProps || hadAP || isObjectType(o.vals["type"]) {
		o.set("additionalProperties", false)
	}
	if hasProps && len(props.keys) > 0 {
		req := make([]any, len(props.keys))
		for i, k := range props.keys {
			req[i] = k
		}
		o.set("required", req)
	}
	if len(notes) > 0 {
		desc, _ := o.vals["description"].(string)
		extra := "Constraints: " + strings.Join(notes, ", ") + "."
		if desc != "" {
			extra = desc + "\n" + extra
		}
		o.set("description", extra)
	}
}

// isObjectType reports whether a "type" value is or includes "object".
func isObjectType(t any) bool {
	switch t := t.(type) {
	case string:
		return t == "object"
	case []any:
		return slices.Contains(t, any("object"))
	}
	return false
}

// recursive reports whether any local $ref cycle exists. Nodes are the root
// ("#") and each $defs/definitions entry; a ref to anything else under the
// root conservatively counts as a ref to the root.
func recursive(root any) bool {
	edges := map[string][]string{}
	var walk func(v any, from string, top bool)
	walk = func(v any, from string, top bool) {
		switch v := v.(type) {
		case []any:
			for _, x := range v {
				walk(x, from, false)
			}
		case *object:
			for _, k := range v.keys {
				val := v.vals[k]
				if s, ok := val.(string); ok && k == "$ref" {
					edges[from] = append(edges[from], refTarget(s))
					continue
				}
				if defs, ok := val.(*object); ok && top && (k == "$defs" || k == "definitions") {
					for _, name := range defs.keys {
						walk(defs.vals[name], "#/"+k+"/"+name, false)
					}
					continue
				}
				walk(val, from, false)
			}
		}
	}
	walk(root, "#", true)
	state := map[string]int{} // 1 = on the DFS stack, 2 = done
	var cyclic func(n string) bool
	cyclic = func(n string) bool {
		switch state[n] {
		case 1:
			return true
		case 2:
			return false
		}
		state[n] = 1
		for _, m := range edges[n] {
			if cyclic(m) {
				return true
			}
		}
		state[n] = 2
		return false
	}
	for n := range edges {
		if cyclic(n) {
			return true
		}
	}
	return false
}

// refTarget maps a local $ref to its graph node; external refs map to "".
func refTarget(ref string) string {
	if !strings.HasPrefix(ref, "#") {
		return ""
	}
	parts := strings.Split(strings.TrimPrefix(ref, "#"), "/")
	if len(parts) >= 3 && parts[0] == "" && (parts[1] == "$defs" || parts[1] == "definitions") {
		name := strings.NewReplacer("~1", "/", "~0", "~").Replace(parts[2])
		return "#/" + parts[1] + "/" + name
	}
	return "#"
}
