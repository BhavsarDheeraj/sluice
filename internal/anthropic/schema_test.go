package anthropic

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSanitizeSchema(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"forces closed objects and required, keeps order",
			`{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"integer"}}}`,
			`{"type":"object","properties":{"z":{"type":"string"},"a":{"type":"integer"}},"additionalProperties":false,"required":["z","a"]}`},
		{"replaces additionalProperties true and partial required in place",
			`{"required":["a"],"additionalProperties":true,"properties":{"a":{},"b":{}}}`,
			`{"required":["a","b"],"additionalProperties":false,"properties":{"a":{},"b":{}}}`},
		{"map schema is closed, value schema described",
			`{"type":"object","additionalProperties":{"type":"string"}}`,
			`{"type":"object","additionalProperties":false,"description":"Constraints: values: {\"type\":\"string\"}."}`},
		{"bare object and type list get closed",
			`{"type":"object","properties":{"meta":{"type":"object"},"opt":{"type":["object","null"]},"any":{"additionalProperties":true}}}`,
			`{"type":"object","properties":{"meta":{"type":"object","additionalProperties":false},"opt":{"type":["object","null"],"additionalProperties":false},"any":{"additionalProperties":false}},"additionalProperties":false,"required":["meta","opt","any"]}`},
		{"set and object constraints move to description",
			`{"type":"array","items":{"type":"string"},"uniqueItems":true,"contains":{"const":"a"}}`,
			`{"type":"array","items":{"type":"string"},"description":"Constraints: uniqueItems: true, contains: {\"const\":\"a\"}."}`},
		{"object keyword constraints move",
			`{"type":"object","minProperties":1,"maxProperties":3,"propertyNames":{"pattern":"^a"},"patternProperties":{"^x":{}},"if":{},"then":{},"else":{},"dependentRequired":{"a":["b"]}}`,
			`{"type":"object","additionalProperties":false,"description":"Constraints: minProperties: 1, maxProperties: 3, propertyNames: {\"pattern\":\"^a\"}, patternProperties: {\"^x\":{}}, if: {}, then: {}, else: {}, dependentRequired: {\"a\":[\"b\"]}."}`},
		{"empty properties gets no required",
			`{"type":"object","properties":{}}`,
			`{"type":"object","properties":{},"additionalProperties":false}`},
		{"numeric and string constraints move to description",
			`{"type":"number","description":"Price","minimum":0,"maximum":10.5,"exclusiveMinimum":0,"exclusiveMaximum":11,"multipleOf":0.5}`,
			`{"type":"number","description":"Price\nConstraints: minimum: 0, maximum: 10.5, exclusiveMinimum: 0, exclusiveMaximum: 11, multipleOf: 0.5."}`},
		{"minItems 0 and 1 stay, larger moves",
			`{"anyOf":[{"type":"array","minItems":0},{"type":"array","minItems":1},{"type":"array","minItems":3,"maxItems":5}]}`,
			`{"anyOf":[{"type":"array","minItems":0},{"type":"array","minItems":1},{"type":"array","description":"Constraints: minItems: 3, maxItems: 5."}]}`},
		{"patterns: simple kept, lookaround and backrefs moved",
			`{"allOf":[{"pattern":"^[a-z]+\\d$"},{"pattern":"^(?=.*x)"},{"pattern":"(?<!a)b"},{"pattern":"(a)\\1"}]}`,
			`{"allOf":[{"pattern":"^[a-z]+\\d$"},{"description":"Constraints: pattern: ^(?=.*x)."},{"description":"Constraints: pattern: (?<!a)b."},{"description":"Constraints: pattern: (a)\\1."}]}`},
		{"formats",
			`{"type":"array","prefixItems":[{"format":"date-time"},{"format":"ipv6"},{"format":"int32"}],"items":{"format":"uuid"}}`,
			`{"type":"array","prefixItems":[{"format":"date-time"},{"format":"ipv6"},{"description":"Constraints: format: int32."}],"items":{"format":"uuid"}}`},
		{"oneOf becomes anyOf in place",
			`{"title":"T","oneOf":[{"type":"string"},{"type":"object","properties":{"x":{"type":"string","maxLength":3}}}],"default":null}`,
			`{"title":"T","anyOf":[{"type":"string"},{"type":"object","properties":{"x":{"type":"string","description":"Constraints: maxLength: 3."}},"additionalProperties":false,"required":["x"]}],"default":null}`},
		{"oneOf next to anyOf goes into allOf",
			`{"anyOf":[{"type":"string"}],"oneOf":[{"type":"null"}]}`,
			`{"anyOf":[{"type":"string"}],"allOf":[{"anyOf":[{"type":"null"}]}]}`},
		{"not moves",
			`{"type":"string","not":{"const":"x"}}`,
			`{"type":"string","description":"Constraints: not: {\"const\":\"x\"}."}`},
		{"refs and defs stay, defs are sanitized",
			`{"$ref":"#/definitions/n","definitions":{"n":{"type":"object","properties":{"k":{"$ref":"#/$defs/s"}}}},"$defs":{"s":{"type":"string"}}}`,
			`{"$ref":"#/definitions/n","definitions":{"n":{"type":"object","properties":{"k":{"$ref":"#/$defs/s"}},"additionalProperties":false,"required":["k"]}},"$defs":{"s":{"type":"string"}}}`},
		{"keywords used as property names are untouched",
			`{"type":"object","properties":{"minimum":{"type":"integer"},"pattern":{"type":"string"}}}`,
			`{"type":"object","properties":{"minimum":{"type":"integer"},"pattern":{"type":"string"}},"additionalProperties":false,"required":["minimum","pattern"]}`},
		{"enum, const and examples values are not walked",
			`{"enum":[{"minimum":1}],"examples":[{"maxLength":2}]}`,
			`{"enum":[{"minimum":1}],"examples":[{"maxLength":2}]}`},
		{"big numbers and html survive",
			`{"const":12345678901234567890,"description":"<a&b>"}`,
			`{"const":12345678901234567890,"description":"<a&b>"}`},
		{"boolean schema", `true`, `true`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := sanitizeSchema(json.RawMessage(c.in))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("\n got  %s\n want %s", got, c.want)
			}
		})
	}
}

func TestSanitizeSchemaInvalid(t *testing.T) {
	for _, in := range []string{`{`, `{"a":1}}`, `{"a":1} {"b":2}`, ``, `[1,]`} {
		if _, err := sanitizeSchema(json.RawMessage(in)); err == nil {
			t.Errorf("sanitizeSchema(%q) succeeded", in)
		}
	}
}

func TestSanitizeSchemaRecursive(t *testing.T) {
	cases := []struct {
		name, in  string
		recursive bool
	}{
		{"root self ref", `{"type":"object","properties":{"children":{"type":"array","items":{"$ref":"#"}}}}`, true},
		{"def refers to itself", `{"$ref":"#/$defs/Node","$defs":{"Node":{"type":"object","properties":{"next":{"$ref":"#/$defs/Node"}}}}}`, true},
		{"mutual defs", `{"$defs":{"A":{"properties":{"b":{"$ref":"#/$defs/B"}}},"B":{"properties":{"a":{"$ref":"#/definitions/A"}}}},"definitions":{"A":{"$ref":"#/$defs/A"}}}`, true},
		{"def back to root", `{"properties":{"x":{"$ref":"#/$defs/X"}},"$defs":{"X":{"properties":{"r":{"$ref":"#"}}}}}`, true},
		{"escaped def name", `{"$defs":{"a/b":{"properties":{"s":{"$ref":"#/$defs/a~1b"}}}}}`, true},
		{"shared def is not a cycle", `{"properties":{"a":{"$ref":"#/$defs/S"},"b":{"$ref":"#/$defs/S"}},"$defs":{"S":{"type":"string"}}}`, false},
		{"chain is not a cycle", `{"$ref":"#/$defs/A","$defs":{"A":{"properties":{"b":{"$ref":"#/$defs/B"}}},"B":{"type":"string"}}}`, false},
		{"external ref ignored", `{"properties":{"a":{"$ref":"https://example.com/s.json"}}}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := sanitizeSchema(json.RawMessage(c.in))
			if got := errors.Is(err, errRecursiveSchema); got != c.recursive {
				t.Errorf("recursive = %v (err %v), want %v", got, err, c.recursive)
			}
		})
	}
}
