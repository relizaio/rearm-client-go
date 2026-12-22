package rearm

import (
	"os"
	"strings"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// The schema copy refreshed from rearm-saas main (task FDAW-351, design architecture-2 section 4 test 1,
// which also carries FDAW-371). These assertions pin the additions no operation reaches, which the
// generate check of CI cannot see.

func fdaw351Schema(t *testing.T) (*ast.SchemaDocument, string) {
	t.Helper()
	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	doc, gerr := parser.ParseSchema(&ast.Source{Name: "programmatic.graphqls", Input: string(sdl)})
	if gerr != nil {
		t.Fatal(gerr)
	}
	return doc, string(sdl)
}

func fdaw351Def(t *testing.T, doc *ast.SchemaDocument, name string) *ast.Definition {
	t.Helper()
	for _, d := range doc.Definitions {
		if d.Name == name {
			return d
		}
	}
	t.Fatalf("type %s is not defined in the schema copy", name)
	return nil
}

func fdaw351EnumHas(t *testing.T, doc *ast.SchemaDocument, enum string, want ...string) {
	t.Helper()
	d := fdaw351Def(t, doc, enum)
	have := map[string]bool{}
	for _, v := range d.EnumValues {
		have[v.Name] = true
	}
	for _, w := range want {
		if !have[w] {
			t.Errorf("enum %s lacks %s", enum, w)
		}
	}
}

func fdaw351FieldType(t *testing.T, doc *ast.SchemaDocument, typ, name string) string {
	t.Helper()
	d := fdaw351Def(t, doc, typ)
	for _, f := range d.Fields {
		if f.Name == name {
			return f.Type.String()
		}
	}
	t.Errorf("type %s lacks field %s", typ, name)
	return ""
}

func TestSchemaCopyImportDemotionReasonHasJustificationRequired(t *testing.T) {
	doc, _ := fdaw351Schema(t)
	fdaw351EnumHas(t, doc, "ImportDemotionReason",
		"NO_FINDING_ANALYSIS_WRITE", "SAME_SCOPE_CONFLICT", "BROADER_SCOPE_CONFLICT", "SEVERITY_MISSING",
		"SEVERITY_CHANGE", "UNCONTROLLED_RISK_CONFLICT", "PERSON_DECISION_REQUIRED", "JUSTIFICATION_REQUIRED")
}

func TestSchemaCopyPackagePartHasMethodsStatementAndOverlaySnapshot(t *testing.T) {
	doc, _ := fdaw351Schema(t)
	fdaw351EnumHas(t, doc, "PackagePart", "METHODS_STATEMENT", "OVERLAY_SNAPSHOT")
}

func TestSchemaCopyReleaseHasDiscardedDrafts(t *testing.T) {
	doc, _ := fdaw351Schema(t)
	if got := fdaw351FieldType(t, doc, "Release", "discardedDrafts"); got != "[DiscardedDraft!]!" {
		t.Errorf("Release.discardedDrafts is %q", got)
	}
	fdaw351Def(t, doc, "DiscardedDraft")
}

func TestSchemaCopyDraftDiffHasValueChanges(t *testing.T) {
	doc, _ := fdaw351Schema(t)
	if got := fdaw351FieldType(t, doc, "DraftDiff", "valuesChanged"); got != "[DraftDiffValueChange!]!" {
		t.Errorf("DraftDiff.valuesChanged is %q", got)
	}
	fdaw351FieldType(t, doc, "DraftDiff", "valuesCompared")
	fdaw351FieldType(t, doc, "DraftDiff", "valuesChangedCount")
	fdaw351Def(t, doc, "DraftDiffValueChange")
}

func TestSchemaCopySubmissionPartAndAutoIntegrateInclusion(t *testing.T) {
	doc, _ := fdaw351Schema(t)
	fdaw351FieldType(t, doc, "SubmissionPart", "zipEntryName")
	fdaw351FieldType(t, doc, "SubmissionPart", "pinnedSize")
	fdaw351FieldType(t, doc, "ChildComponent", "autoIntegrateInclusion")
	fdaw351FieldType(t, doc, "EffectiveDependency", "autoIntegrateInclusion")
	fdaw351Def(t, doc, "AutoIntegrateInclusion")
}

func TestSchemaCopyKeepsTheBundleHeader(t *testing.T) {
	_, sdl := fdaw351Schema(t)
	if !strings.HasPrefix(sdl, "# ReARM programmatic API contract") {
		t.Errorf("the schema copy does not start with the bundle header: %.60q", sdl)
	}
}
