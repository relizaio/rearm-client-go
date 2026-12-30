package schema

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The committed schema is what the generator writes from the committed SDL copy, byte for byte
// (FDAW-158 architecture-9 test 4.2, drift): a schema copy refreshed without go generate fails here.
func TestTheCommittedCatalogSchemaIsTheGeneratorOutput(t *testing.T) {
	out := filepath.Join(t.TempDir(), "catalog.v1.schema.json")
	if err := GenerateFile("../../schema/programmatic.graphqls", out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile("catalog.v1.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, committed) {
		t.Fatalf("catalog/schema/catalog.v1.schema.json is stale: run go generate ./... (generated %d bytes, committed %d)",
			len(got), len(committed))
	}
}

// The drift check sees an SDL change: a new field on the catalog entry input changes the output.
func TestTheGeneratorFollowsTheSDL(t *testing.T) {
	sdl, err := os.ReadFile("../../schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	base, err := Catalog(sdl)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(string(sdl), "input CatalogComponentInput {\n", "input CatalogComponentInput {\n  driftProbe: String\n", 1)
	if changed == string(sdl) {
		t.Fatal("input CatalogComponentInput not found in the SDL copy")
	}
	next, err := Catalog([]byte(changed))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(base, next) || !bytes.Contains(next, []byte(`"driftProbe"`)) {
		t.Fatal("a field added to CatalogComponentInput must appear in the generated schema")
	}
}

func TestTheGeneratorNeedsCatalogSpecInput(t *testing.T) {
	if _, err := Catalog([]byte("input Other { a: String }")); err == nil || !strings.Contains(err.Error(), "CatalogSpecInput") {
		t.Fatalf("an SDL without CatalogSpecInput must be refused, got %v", err)
	}
}
