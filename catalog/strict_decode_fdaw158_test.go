package catalog

import (
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
)

// Strict decode of CATALOG files (FDAW-158 architecture-9 section 3.4 O1, test 4.2): a key the input
// does not have is refused with an error naming it; the other kinds read extra keys as before.

// The 3.2 example of the design, as a user writes it.
const fdaw158Example = `# yaml-language-server: $schema=https://docs.rearmhq.com/schemas/declarative/catalog.v1.schema.json
kind: CATALOG
version: 1
components:
  - name: Infusion Pump
    type: PRODUCT
    deviceClass: MEDICAL_UNTRACKED
    medicalDevice:
      issuingAgency: GS1
      udiBearing: true
      gudidDefaults: { brandName: Acme Pump, companyName: Acme Medical, gmdnCode: "12345" }
      deviceSupportWindow: { eos: "2034-12-31", eol: "2031-06-30" }
      fdaPremarket: ENABLED
`

func TestStrictCatalogRefusesAMisspeltMedicalDeviceKey(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(fdaw158Example, "issuingAgency:", "issuingAgncy:", 1)))
	if err == nil {
		t.Fatal("a misspelt key inside medicalDevice must be refused")
	}
	if !strings.Contains(err.Error(), `unknown field "issuingAgncy"`) || !strings.HasPrefix(err.Error(), "catalog: ") {
		t.Fatalf("the error names the field: %v", err)
	}
}

func TestStrictCatalogRefusesAMisspeltEntryKey(t *testing.T) {
	_, err := Parse([]byte(strings.Replace(fdaw158Example, "deviceClass:", "deviceClas:", 1)))
	if err == nil || !strings.Contains(err.Error(), `unknown field "deviceClas"`) {
		t.Fatalf("a misspelt entry key must be refused naming it, got %v", err)
	}
}

func TestStrictCatalogRefusesAnUnknownTopLevelKey(t *testing.T) {
	_, err := Parse([]byte("kind: CATALOG\nauthoritativ: true\ncomponents: []\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown field "authoritativ"`) {
		t.Fatalf("a misspelt top-level key must be refused naming it, got %v", err)
	}
}

func TestTheDesignExampleParses(t *testing.T) {
	f, err := Parse([]byte(fdaw158Example))
	if err != nil {
		t.Fatal(err)
	}
	c := f.(*CatalogFile)
	if c.Version != 1 || len(c.Components) != 1 {
		t.Fatalf("unexpected catalog: %+v", c.CatalogSpecInput)
	}
	md := c.Components[0].MedicalDevice
	if md == nil {
		t.Fatal("medicalDevice not parsed")
	}
	if md.IssuingAgency == nil || *md.IssuingAgency != rearm.IssuingAgencyGs1 || md.UdiBearing == nil || !*md.UdiBearing {
		t.Errorf("profile: %+v", md)
	}
	if md.GudidDefaults == nil || md.GudidDefaults.GmdnCode == nil || *md.GudidDefaults.GmdnCode != "12345" ||
		md.GudidDefaults.BrandName == nil || *md.GudidDefaults.BrandName != "Acme Pump" {
		t.Errorf("gudidDefaults: %+v", md.GudidDefaults)
	}
	if w := md.DeviceSupportWindow; w == nil || w.Eos == nil || *w.Eos != "2034-12-31" || w.Eol == nil || *w.Eol != "2031-06-30" {
		t.Errorf("window: %+v", md.DeviceSupportWindow)
	}
	if md.FdaPremarket == nil || *md.FdaPremarket != rearm.PackageKindStateEnabled || md.SbomRecipe != nil || md.ClearDeviceSupportWindow != nil {
		t.Errorf("fda part: %+v", md)
	}
}

func TestAVersionlessCatalogIsVersionOne(t *testing.T) {
	f, err := Parse([]byte(strings.Replace(fdaw158Example, "version: 1\n", "", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if v := f.(*CatalogFile).Version; v != 1 {
		t.Fatalf("version defaults to 1, got %d", v)
	}
}

// The other kinds keep today's reading: an extra key is no error (architecture-9 5.9).
func TestOtherKindsStillReadExtraKeys(t *testing.T) {
	for name, doc := range map[string]string{
		"BRANCHES":     "kind: BRANCHES\ncomponent: platform\nextraKey: 1\nbranches:\n  - name: stable\n    type: FEATURE\n    alsoExtra: x\n",
		"BOARD":        "kind: BOARD\nname: b\nextraKey: 1\n",
		"ROLE_PRESETS": "kind: ROLE_PRESETS\npresets: []\nextraKey: 1\n",
		"API_KEYS":     "kind: API_KEYS\nkeys: []\nextraKey: 1\n",
	} {
		f, err := Parse([]byte(doc))
		if err != nil {
			t.Errorf("%s with an extra key: %v", name, err)
			continue
		}
		switch v := f.(type) {
		case *BranchesFile:
			if v.Component != "platform" || len(v.Branches) != 1 {
				t.Errorf("BRANCHES read: %+v", v.BranchesSpecInput)
			}
		case *BoardFile:
			if v.Spec["extraKey"] == nil {
				t.Errorf("BOARD keeps the key in its map: %v", v.Spec)
			}
		case *RolePresetsFile:
			if v.Spec["extraKey"] == nil {
				t.Errorf("ROLE_PRESETS keeps the key in its map: %v", v.Spec)
			}
		case *ApiKeysFile:
			if v.Spec["extraKey"] == nil {
				t.Errorf("API_KEYS keeps the key in its map: %v", v.Spec)
			}
		}
	}
}
