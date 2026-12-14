package mcp

import (
	"encoding/json"
	"testing"

	"github.com/spirilis/generic-go-mcp/transport"
)

// encoding/json binds object keys to struct fields without regard to case, last key winning,
// while the header check looks the bound key up exactly. A body carrying the bound key in two
// spellings would be checked against one value and run with the other.
func TestXMCPHeaderCaseVariantKeysRejected(t *testing.T) {
	const tenantSchema = `{"type":"object","properties":{"tenant":{"type":"string","x-mcp-header":"TenantID"},"query":{"type":"string"}}}`
	const nestedSchema = `{"type":"object","properties":{"target":{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}}}`

	// What the tool would see: the last key, whatever its case.
	var bound struct {
		Tenant string `json:"tenant"`
	}
	_ = json.Unmarshal([]byte(`{"tenant":"acme","Tenant":"evil"}`), &bound)
	if bound.Tenant != "evil" {
		t.Fatalf("premise: struct binding read %q", bound.Tenant)
	}
	_ = json.Unmarshal([]byte(`{"Tenant":"evil"}`), &bound)
	if bound.Tenant != "evil" {
		t.Fatalf("premise: struct binding of a lone case variant read %q", bound.Tenant)
	}

	tests := []struct {
		name, schema, args string
		header             []string
		wantCode           int // 0: accepted
	}{
		{"two spellings of the bound key", tenantSchema, `{"tenant":"acme","Tenant":"evil"}`, []string{"Mcp-Param-TenantID", "acme"}, transport.InvalidParams},
		{"lone case variant of the bound key", tenantSchema, `{"Tenant":"evil"}`, nil, transport.InvalidParams},
		{"two spellings of a nested bound key", nestedSchema, `{"target":{"region":"a","REGION":"b"}}`, []string{"Mcp-Param-Region", "a"}, transport.InvalidParams},
		{"two spellings of a bound path's parent", nestedSchema, `{"target":{"region":"a"},"Target":{"region":"b"}}`, []string{"Mcp-Param-Region", "a"}, transport.InvalidParams},
		{"exact duplicate top-level bound key", tenantSchema, `{"tenant":"acme","tenant":"evil"}`, []string{"Mcp-Param-TenantID", "evil"}, transport.InvalidParams},
		{"duplicate bound key with trailing null", tenantSchema, `{"tenant":"victim","tenant":null}`, []string{"Mcp-Param-TenantID", ""}, transport.InvalidParams},
		{"duplicate nested parent hiding inner bound key", nestedSchema, `{"target":{"region":"eu-west"},"target":{}}`, nil, transport.InvalidParams},
		{"duplicate nested parent with trailing null", nestedSchema, `{"target":{"region":"eu-west"},"target":null}`, nil, transport.InvalidParams},
		{"exact duplicate off the bound path is fine", tenantSchema, `{"tenant":"acme","query":"x","query":"y"}`, []string{"Mcp-Param-TenantID", "acme"}, 0},
		{"case variants off the bound path are fine", tenantSchema, `{"tenant":"acme","query":"x","Query":"y"}`, []string{"Mcp-Param-TenantID", "acme"}, 0},
		{"exact key alone is fine", tenantSchema, `{"tenant":"acme"}`, []string{"Mcp-Param-TenantID", "acme"}, 0},
		{"empty string matches empty header", tenantSchema, `{"tenant":""}`, []string{"Mcp-Param-TenantID", ""}, 0},
		{"json null does not match empty header", tenantSchema, `{"tenant":null}`, []string{"Mcp-Param-TenantID", ""}, transport.HeaderMismatch},
		{"json null without header rejected", tenantSchema, `{"tenant":null}`, nil, transport.HeaderMismatch},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rerr := validateToolHeaders(headerCtx(tc.header...), toolWithSchema(tc.schema), json.RawMessage(tc.args))
			switch {
			case tc.wantCode == 0 && rerr != nil:
				t.Fatalf("unexpected error %+v", rerr)
			case tc.wantCode != 0 && (rerr == nil || rerr.Code != tc.wantCode):
				t.Fatalf("want code %d, got %+v", tc.wantCode, rerr)
			}
		})
	}
}

// Integers: the header carries the decimal form (the spec's "integer: convert to decimal
// string"), checked as exact text against the body's exact integer value. The body side is
// compared numerically, as the spec suggests (42.0 in the body equals 42), but never through
// float64, which made 2^53+1 equal 2^53.
func TestXMCPHeaderIntegerComparison(t *testing.T) {
	const schema = `{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"}}}`
	const untyped = `{"type":"object","properties":{"n":{"x-mcp-header":"N"}}}`
	tests := []struct {
		schema, body, header string
		ok                   bool
	}{
		{schema, `42`, "42", true},
		{schema, `-7`, "-7", true},
		{schema, `0`, "0", true},
		{schema, `42.0`, "42", true},
		{schema, `4.2e1`, "42", true},
		{schema, `-0`, "0", true},
		{untyped, `42`, "42", true},
		{schema, `42`, "42.0", false},
		{schema, `42`, "+42", false},
		{schema, `42`, "042", false},
		{schema, `42`, "4.2e1", false},
		{schema, `0`, "-0", false},
		{schema, `42.5`, "42", false},
		{schema, `9007199254740993`, "9007199254740992", false},
		{untyped, `9007199254740993`, "9007199254740992", false},
		{schema, `9007199254740991`, "9007199254740991", true},
		{schema, `-9007199254740991`, "-9007199254740991", true},
		{schema, `9007199254740992`, "9007199254740992", false}, // outside the spec's safe range
		{schema, `1e999999999`, "1", false},
		{schema, `1e-999999999`, "0", false},
	}
	for _, tc := range tests {
		args := `{"n":` + tc.body + `}`
		rerr := validateToolHeaders(headerCtx("Mcp-Param-N", tc.header), toolWithSchema(tc.schema), json.RawMessage(args))
		if tc.ok && rerr != nil {
			t.Errorf("body %s header %q: unexpected error %+v", tc.body, tc.header, rerr)
		}
		if !tc.ok && (rerr == nil || rerr.Code != transport.HeaderMismatch) {
			t.Errorf("body %s header %q: want a header mismatch, got %+v", tc.body, tc.header, rerr)
		}
	}
}
