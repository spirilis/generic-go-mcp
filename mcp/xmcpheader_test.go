package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/spirilis/generic-go-mcp/transport"
)

// headerCtx attaches headers the way the Streamable HTTP transport does: names in the
// canonical form net/http stores them in, whatever case the client sent.
func headerCtx(kv ...string) context.Context {
	h := http.Header{}
	for i := 0; i+1 < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	values := make(map[string]string, len(h))
	for name, vals := range h {
		values[name] = vals[0]
	}
	return transport.WithRequestHeaders(context.Background(), transport.RequestHeaders{Values: values})
}

func toolWithSchema(schema string) Tool {
	return Tool{Name: "t", InputSchema: json.RawMessage(schema)}
}

func TestValidateToolHeaders(t *testing.T) {
	const tenantSchema = `{"type":"object","properties":{"tenant":{"type":"string","x-mcp-header":"TenantID"}}}`
	const nestedSchema = `{"type":"object","properties":{"target":{"type":"object","properties":{"region":{"type":"string","x-mcp-header":"Region"}}}}}`
	const typedSchema = `{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"N"},"b":{"type":"boolean","x-mcp-header":"B"}}}`
	const nullableSchema = `{"type":"object","properties":{"tenant":{"type":["string","null"],"x-mcp-header":"TenantID"}}}`
	const nullableNestedSchema = `{"type":"object","properties":{"target":{"type":["object","null"],"properties":{"region":{"type":"string","x-mcp-header":"Region"}}}}}`
	const oddTypeSchema = `{"type":"object","properties":{"tenant":{"type":{"bogus":true},"x-mcp-header":"TenantID"}}}`

	tests := []struct {
		name    string
		schema  string
		args    string
		ctx     context.Context
		wantErr bool
	}{
		// The header name is declared "TenantID"; net/http hands it over as "Mcp-Param-Tenantid".
		{"mixed-case header name matches", tenantSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "acme"), false},
		{"mixed-case header name mismatches", tenantSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "other"), true},
		{"header without argument", tenantSchema, `{}`, headerCtx("Mcp-Param-TenantID", "other"), true},
		{"argument without header", tenantSchema, `{"tenant":"acme"}`, headerCtx(), true},
		{"neither", tenantSchema, `{}`, headerCtx(), false},
		{"base64 sentinel decodes", tenantSchema, `{"tenant":"äcme"}`, headerCtx("Mcp-Param-TenantID", transport.EncodeHeaderValue("äcme")), false},
		{"bad base64 rejected", tenantSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "=?base64?!!!?="), true},
		{"no header layer is a no-op", tenantSchema, `{"tenant":"acme"}`, context.Background(), false},

		{"nested binding matches", nestedSchema, `{"target":{"region":"us-east"}}`, headerCtx("Mcp-Param-Region", "us-east"), false},
		{"nested binding mismatches", nestedSchema, `{"target":{"region":"us-east"}}`, headerCtx("Mcp-Param-Region", "eu-west"), true},

		{"integer and boolean match", typedSchema, `{"n":42,"b":true}`, headerCtx("Mcp-Param-N", "42", "Mcp-Param-B", "true"), false},
		{"boolean mismatch", typedSchema, `{"n":42,"b":false}`, headerCtx("Mcp-Param-N", "42", "Mcp-Param-B", "true"), true},
		{"integer mismatch", typedSchema, `{"n":41,"b":true}`, headerCtx("Mcp-Param-N", "42", "Mcp-Param-B", "true"), true},

		// A type array must not drop the binding: it used to fail the unmarshal and be skipped.
		{"type array matches", nullableSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "acme"), false},
		{"type array mismatches", nullableSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "other"), true},
		{"type array needs the header", nullableSchema, `{"tenant":"acme"}`, headerCtx(), true},
		{"type array on parent keeps nested binding", nullableNestedSchema, `{"target":{"region":"us-east"}}`, headerCtx("Mcp-Param-Region", "eu-west"), true},

		// A type the walker cannot read is still bound, and checked as a string.
		{"unreadable type still bound", oddTypeSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "other"), true},
		{"unreadable type still matches", oddTypeSchema, `{"tenant":"acme"}`, headerCtx("Mcp-Param-TenantID", "acme"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rerr := validateToolHeaders(tc.ctx, toolWithSchema(tc.schema), json.RawMessage(tc.args))
			if tc.wantErr && rerr == nil {
				t.Fatal("want a header-mismatch error, got none")
			}
			if !tc.wantErr && rerr != nil {
				t.Fatalf("unexpected error: %+v", rerr)
			}
			if rerr != nil && rerr.Code != transport.HeaderMismatch {
				t.Fatalf("code = %d, want %d", rerr.Code, transport.HeaderMismatch)
			}
		})
	}
}

// TestXMCPHeaderNumberTypeRejected: the spec forbids x-mcp-header on a "number", whether
// "type" is a string or an array naming it.
func TestXMCPHeaderNumberTypeRejected(t *testing.T) {
	for _, schema := range []string{
		`{"type":"object","properties":{"x":{"type":"number","x-mcp-header":"X"}}}`,
		`{"type":"object","properties":{"x":{"type":["number","null"],"x-mcp-header":"X"}}}`,
	} {
		if _, rerr := extractXMCPHeaderBindings(json.RawMessage(schema)); rerr == nil {
			t.Errorf("schema %s: want an error for x-mcp-header on a number", schema)
		}
	}
}

// TestXMCPHeaderUnreadableNameFailsClosed: an x-mcp-header that is not a string names no
// header, so the tool's binding cannot be checked at all. Every call is refused rather than
// the binding being dropped.
func TestXMCPHeaderUnreadableNameFailsClosed(t *testing.T) {
	for _, schema := range []string{
		`{"type":"object","properties":{"x":{"type":"string","x-mcp-header":7}}}`,
		`{"type":"object","properties":{"x":{"type":"string","x-mcp-header":null}}}`,
	} {
		rerr := validateToolHeaders(headerCtx(), toolWithSchema(schema), json.RawMessage(`{"x":"a"}`))
		if rerr == nil {
			t.Fatalf("schema %s: want an error for a non-string x-mcp-header", schema)
		}
	}
}

// TestXMCPHeaderBindingsAreStaticallyReachableOnly: only chains of "properties" are walked,
// never items or combinators.
func TestXMCPHeaderBindingsAreStaticallyReachableOnly(t *testing.T) {
	schema := `{"type":"object","properties":{
		"list":{"type":"array","items":{"type":"string","x-mcp-header":"Item"}},
		"any":{"anyOf":[{"type":"string","x-mcp-header":"Any"}]},
		"top":{"type":"string","x-mcp-header":"Top"}}}`
	bindings, rerr := extractXMCPHeaderBindings(json.RawMessage(schema))
	if rerr != nil {
		t.Fatalf("unexpected error: %+v", rerr)
	}
	if len(bindings) != 1 || bindings[0].header != transport.ParamHeaderPrefix+"Top" {
		t.Fatalf("bindings = %+v, want only Mcp-Param-Top", bindings)
	}
}
