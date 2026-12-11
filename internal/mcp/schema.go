package mcp

import (
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// schemaFor is the input schema of T with enums for some of its
// properties, so that a model sees the allowed values before it calls.
func schemaFor[T any](enums map[string][]any) *jsonschema.Schema {
	s, err := jsonschema.For[T](nil)
	if err != nil {
		panic(err)
	}
	for name, values := range enums {
		if p := s.Properties[name]; p != nil {
			p.Enum = values
		}
	}
	return s
}

var (
	falseValue = false
	trueValue  = true
)

// readOnly marks a tool that changes nothing.
func readOnly() *mcp.ToolAnnotations {
	return &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: &falseValue}
}

// writes marks a tool that adds something; destructive marks one that
// deletes or turns something off.
func writes(destructive bool) *mcp.ToolAnnotations {
	d := falseValue
	if destructive {
		d = trueValue
	}
	return &mcp.ToolAnnotations{DestructiveHint: &d, OpenWorldHint: &falseValue}
}
