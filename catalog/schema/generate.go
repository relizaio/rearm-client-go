// Package schema generates the JSON Schema of a CATALOG spec file from the programmatic SDL copy
// (task FDAW-504, design FDAW-158 architecture-9 section 3.4): one vocabulary from the SDL to the
// schema to the file, so the schema is never a hand-written copy. The committed
// catalog.v1.schema.json is what the catalog package embeds (catalog.Schema) and the docs publish;
// a drift test regenerates it and compares byte for byte.
package schema

//go:generate go run ../../cmd/specschema -schema ../../schema/programmatic.graphqls -out catalog.v1.schema.json

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// CatalogID is the published URL of the CATALOG v1 schema, the $id of the generated document and
// the address a file names in its yaml-language-server comment.
const CatalogID = "https://docs.rearmhq.com/schemas/declarative/catalog.v1.schema.json"

// CatalogRoot is the SDL input type a CATALOG file is.
const CatalogRoot = "CatalogSpecInput"

// datePattern is the ISO calendar date the server takes for eos and eol (YYYY-MM-DD).
const datePattern = `^\d{4}-\d{2}-\d{2}$`

// GenerateFile reads the SDL at sdlPath and writes the CATALOG schema to outPath: what
// cmd/specschema (go generate) runs, and what the drift test runs into a temporary directory.
func GenerateFile(sdlPath, outPath string) error {
	sdl, err := os.ReadFile(sdlPath)
	if err != nil {
		return err
	}
	out, err := Catalog(sdl)
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, out, 0o644)
}

// Catalog returns the JSON Schema (draft 2020-12) of a CATALOG spec file, version 1, from the
// programmatic SDL: CatalogSpecInput and every input type and enum it reaches.
//
//   - kind is required and const CATALOG; version is const 1, default 1 and not required (a file
//     without version is valid and parses as version 1);
//   - every input object is type object with additionalProperties false, so an editor flags an
//     unknown key as the strict decode of catalog.Parse refuses it;
//   - a non-null field is required; a nullable one is optional but not nullable (a key written with no
//     value is invalid for an editor);
//   - enums are enum lists in SDL order; eos and eol carry format date and the YYYY-MM-DD pattern;
//   - descriptions come from the SDL.
//
// Output is deterministic: properties in SDL order, $defs in the order the walk first reaches them.
func Catalog(sdl []byte) ([]byte, error) {
	doc, err := parser.ParseSchema(&ast.Source{Name: "programmatic.graphqls", Input: string(sdl)})
	if err != nil {
		return nil, fmt.Errorf("specschema: parse the SDL: %w", err)
	}
	g := &generator{defs: map[string]*ast.Definition{}}
	for _, d := range doc.Definitions {
		g.defs[d.Name] = d
	}
	for _, d := range doc.Extensions {
		if base, ok := g.defs[d.Name]; ok {
			base.Fields = append(base.Fields, d.Fields...)
			base.EnumValues = append(base.EnumValues, d.EnumValues...)
		}
	}
	root, ok := g.defs[CatalogRoot]
	if !ok || root.Kind != ast.InputObject {
		return nil, fmt.Errorf("specschema: input %s is not in the SDL", CatalogRoot)
	}
	top, err := g.object(root, true)
	if err != nil {
		return nil, err
	}
	doc0 := ordered{
		{"$schema", "https://json-schema.org/draft/2020-12/schema"},
		{"$id", CatalogID},
		{"title", "ReARM CATALOG spec file, version 1"},
	}
	desc := "A kind: CATALOG declarative spec file: components and products of one organization, as rearm catalog apply and the Terraform provider send it (applyCatalogProgrammatic). Generated from the programmatic SDL by rearm-client-go cmd/specschema; do not edit."
	doc0 = append(doc0, kv{"description", desc})
	doc0 = append(doc0, top...)
	if len(g.order) > 0 {
		defs := ordered{}
		for _, name := range g.order {
			defs = append(defs, kv{name, g.done[name]})
		}
		doc0 = append(doc0, kv{"$defs", defs})
	}
	js, err := doc0.MarshalJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, js, "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

type generator struct {
	defs  map[string]*ast.Definition
	done  map[string]ordered
	order []string
	busy  map[string]bool
}

// object renders an input object's keywords; the root inlines its own and fixes kind and version.
func (g *generator) object(d *ast.Definition, root bool) (ordered, error) {
	out := ordered{{"type", "object"}}
	if !root {
		if s := description(d.Description); s != "" {
			out = append(out, kv{"description", s})
		}
	}
	props := ordered{}
	var required []string
	for _, f := range d.Fields {
		p, err := g.field(d, f, root)
		if err != nil {
			return nil, err
		}
		props = append(props, kv{f.Name, p})
		if f.Type.NonNull && f.DefaultValue == nil && !(root && f.Name == "version") {
			required = append(required, f.Name)
		}
	}
	out = append(out, kv{"additionalProperties", false})
	if len(required) > 0 {
		out = append(out, kv{"required", required})
	}
	out = append(out, kv{"properties", props})
	return out, nil
}

func (g *generator) field(owner *ast.Definition, f *ast.FieldDefinition, root bool) (ordered, error) {
	out := ordered{}
	if s := description(f.Description); s != "" {
		out = append(out, kv{"description", s})
	}
	if root && f.Name == "kind" {
		return append(out, kv{"const", "CATALOG"}), nil
	}
	if root && f.Name == "version" {
		return append(out, kv{"type", "integer"}, kv{"const", 1}, kv{"default", 1}), nil
	}
	t, err := g.typeOf(f.Type)
	if err != nil {
		return nil, fmt.Errorf("specschema: %s.%s: %w", owner.Name, f.Name, err)
	}
	out = append(out, t...)
	if (f.Name == "eos" || f.Name == "eol") && f.Type.Elem == nil && f.Type.NamedType == "String" {
		out = append(out, kv{"format", "date"}, kv{"pattern", datePattern})
	}
	return out, nil
}

func (g *generator) typeOf(t *ast.Type) (ordered, error) {
	if t.Elem != nil {
		items, err := g.typeOf(t.Elem)
		if err != nil {
			return nil, err
		}
		return ordered{{"type", "array"}, {"items", items}}, nil
	}
	switch t.NamedType {
	case "String", "ID", "DateTime":
		return ordered{{"type", "string"}}, nil
	case "Boolean":
		return ordered{{"type", "boolean"}}, nil
	case "Int", "Long":
		return ordered{{"type", "integer"}}, nil
	case "Float":
		return ordered{{"type", "number"}}, nil
	}
	d, ok := g.defs[t.NamedType]
	if !ok {
		return nil, fmt.Errorf("type %s is not in the SDL", t.NamedType)
	}
	switch d.Kind {
	case ast.Enum, ast.InputObject:
		if err := g.define(d); err != nil {
			return nil, err
		}
		return ordered{{"$ref", "#/$defs/" + d.Name}}, nil
	default:
		return nil, fmt.Errorf("type %s (%s) cannot appear in a spec file", d.Name, d.Kind)
	}
}

// define renders d into $defs once, in the order the walk first reaches it.
func (g *generator) define(d *ast.Definition) error {
	if g.done == nil {
		g.done = map[string]ordered{}
		g.busy = map[string]bool{}
	}
	if _, ok := g.done[d.Name]; ok || g.busy[d.Name] {
		return nil
	}
	g.busy[d.Name] = true
	g.order = append(g.order, d.Name)
	var body ordered
	if d.Kind == ast.Enum {
		body = ordered{}
		if s := description(d.Description); s != "" {
			body = append(body, kv{"description", s})
		}
		values := make([]string, 0, len(d.EnumValues))
		for _, v := range d.EnumValues {
			values = append(values, v.Name)
		}
		body = append(body, kv{"type", "string"}, kv{"enum", values})
	} else {
		var err error
		if body, err = g.object(d, false); err != nil {
			return err
		}
	}
	g.done[d.Name] = body
	delete(g.busy, d.Name)
	return nil
}

func description(s string) string { return strings.TrimSpace(s) }

// kv and ordered keep JSON keys in the order they are added (encoding/json sorts map keys).
type kv struct {
	k string
	v any
}

type ordered []kv

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, err := json.Marshal(e.k)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		v, err := marshal(e.v)
		if err != nil {
			return nil, err
		}
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// marshal writes a value without HTML escaping, so descriptions read as written (a > stays >).
func marshal(v any) ([]byte, error) {
	if o, ok := v.(ordered); ok {
		return o.MarshalJSON()
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}
