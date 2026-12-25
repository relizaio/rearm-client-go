package catalog

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// Output checks on the committed CATALOG schema, read through the embed the CLI uses (FDAW-158
// architecture-9 section 3.4 and test 4.2).

func fdaw158Schema(t *testing.T) map[string]any {
	t.Helper()
	raw, ok := Schema(rearm.DeclarativeKindCatalog)
	if !ok || len(raw) == 0 {
		t.Fatal("Schema(CATALOG) returns the embedded schema")
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// fdaw158Resolve follows a $ref into $defs.
func fdaw158Resolve(t *testing.T, doc, node map[string]any) map[string]any {
	t.Helper()
	ref, ok := node["$ref"].(string)
	if !ok {
		return node
	}
	name := strings.TrimPrefix(ref, "#/$defs/")
	def, ok := doc["$defs"].(map[string]any)[name].(map[string]any)
	if !ok {
		t.Fatalf("dangling %s", ref)
	}
	return def
}

func fdaw158Prop(t *testing.T, doc, obj map[string]any, name string) map[string]any {
	t.Helper()
	p, ok := obj["properties"].(map[string]any)[name].(map[string]any)
	if !ok {
		t.Fatalf("property %s missing", name)
	}
	return p
}

func fdaw158Enum(t *testing.T, node map[string]any) []string {
	t.Helper()
	var out []string
	for _, v := range node["enum"].([]any) {
		out = append(out, v.(string))
	}
	return out
}

func fdaw158MedicalDevice(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	entry := fdaw158Resolve(t, doc, fdaw158Prop(t, doc, doc, "components")["items"].(map[string]any))
	return fdaw158Resolve(t, doc, fdaw158Prop(t, doc, entry, "medicalDevice"))
}

func TestCatalogSchemaEveryObjectIsClosed(t *testing.T) {
	doc := fdaw158Schema(t)
	var objects []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch n := v.(type) {
		case map[string]any:
			if n["type"] == "object" || n["properties"] != nil {
				objects = append(objects, path)
				if n["additionalProperties"] != false {
					t.Errorf("%s: additionalProperties must be false, got %v", path, n["additionalProperties"])
				}
			}
			for k, x := range n {
				walk(path+"."+k, x)
			}
		case []any:
			for i, x := range n {
				walk(path+"["+strconv.Itoa(i)+"]", x)
			}
		}
	}
	walk("$", doc)
	for _, want := range []string{"$", "$.$defs.CatalogComponentInput", "$.$defs.CatalogMedicalDeviceInput",
		"$.$defs.GudidDefaultsInput", "$.$defs.CatalogDeviceSupportWindowInput", "$.$defs.IdentifierInput"} {
		if !slices.Contains(objects, want) {
			t.Errorf("object %s not found among %v", want, objects)
		}
	}
}

func TestCatalogSchemaEnumsAreTheGeneratedOnes(t *testing.T) {
	doc := fdaw158Schema(t)
	md := fdaw158MedicalDevice(t, doc)
	var agencies []string
	for _, a := range rearm.AllIssuingAgency {
		agencies = append(agencies, string(a))
	}
	if got := fdaw158Enum(t, fdaw158Resolve(t, doc, fdaw158Prop(t, doc, md, "issuingAgency"))); !reflect.DeepEqual(got, agencies) {
		t.Errorf("issuingAgency enum %v, AllIssuingAgency %v", got, agencies)
	}
	var states []string
	for _, s := range rearm.AllPackageKindState {
		states = append(states, string(s))
	}
	if got := fdaw158Enum(t, fdaw158Resolve(t, doc, fdaw158Prop(t, doc, md, "fdaPremarket"))); !reflect.DeepEqual(got, states) {
		t.Errorf("fdaPremarket enum %v, AllPackageKindState %v", got, states)
	}
}

func TestCatalogSchemaKindAndVersion(t *testing.T) {
	doc := fdaw158Schema(t)
	if doc["$schema"] != "https://json-schema.org/draft/2020-12/schema" ||
		doc["$id"] != "https://docs.rearmhq.com/schemas/declarative/catalog.v1.schema.json" {
		t.Errorf("$schema %v, $id %v", doc["$schema"], doc["$id"])
	}
	var required []string
	for _, r := range doc["required"].([]any) {
		required = append(required, r.(string))
	}
	if !slices.Contains(required, "kind") || slices.Contains(required, "version") {
		t.Errorf("kind is required and version is not: %v", required)
	}
	if kind := fdaw158Prop(t, doc, doc, "kind"); kind["const"] != "CATALOG" {
		t.Errorf("kind: %v", kind)
	}
	version := fdaw158Prop(t, doc, doc, "version")
	if version["const"] != float64(1) || version["default"] != float64(1) || version["type"] != "integer" {
		t.Errorf("version: %v", version)
	}
}

func TestCatalogSchemaDatesCarryThePattern(t *testing.T) {
	doc := fdaw158Schema(t)
	window := fdaw158Resolve(t, doc, fdaw158Prop(t, doc, fdaw158MedicalDevice(t, doc), "deviceSupportWindow"))
	for _, name := range []string{"eos", "eol"} {
		p := fdaw158Prop(t, doc, window, name)
		if p["pattern"] != `^\d{4}-\d{2}-\d{2}$` || p["format"] != "date" || p["type"] != "string" {
			t.Errorf("%s: %v", name, p)
		}
	}
}

// Nullable SDL fields are optional, never nullable: no "null" type anywhere in the document.
func TestCatalogSchemaHasNoNullType(t *testing.T) {
	raw, _ := Schema(rearm.DeclarativeKindCatalog)
	if strings.Contains(string(raw), `"null"`) {
		t.Error("a nullable SDL field must not be nullable in the schema")
	}
}

func TestSchemaOnlyForCatalog(t *testing.T) {
	for _, k := range []Kind{rearm.DeclarativeKindBranches, rearm.DeclarativeKindBoard, rearm.DeclarativeKindRolePresets, rearm.DeclarativeKindApiKeys} {
		if b, ok := Schema(k); ok || b != nil {
			t.Errorf("Schema(%s) must report none", k)
		}
	}
	a, _ := Schema(rearm.DeclarativeKindCatalog)
	a[0] = 'X'
	if b, _ := Schema(rearm.DeclarativeKindCatalog); b[0] == 'X' {
		t.Error("Schema returns a copy")
	}
}
