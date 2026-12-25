package catalog

import (
	"encoding/json"
	"strings"
	"testing"

	rearm "github.com/relizaio/rearm-client-go"
	"github.com/relizaio/rearm-client-go/sessiontest"
)

// Round trip (FDAW-158 architecture-9 test 4.2, rule E): what the export writes, rendered by ToYAML,
// parses again under the strict CATALOG decode, medicalDevice block included.

const fdaw158ExportAnswer = `{"data":{"exportCatalogProgrammatic":{"kind":"CATALOG","version":1,"authoritative":true,"components":[
 {"name":"Infusion Pump","type":"PRODUCT","kind":"GENERIC","versionSchema":"semver","deviceClass":"MEDICAL_UNTRACKED",
  "identifiers":[{"idType":"UDI_DI","idValue":"00812345678901"}],
  "medicalDevice":{"issuingAgency":"GS1","udiBearing":true,
   "gudidDefaults":{"brandName":"Acme Pump","companyName":"Acme Medical","gmdnCode":"12345"},
   "deviceSupportWindow":{"eos":"2034-12-31","eol":"2031-06-30"},"fdaPremarket":"ENABLED","sbomRecipe":"fda-default"},
  "provenance":{"specHash":"h1","appliedAt":"2026-12-25T00:00:00Z","source":{"repo":"r","path":"p","commit":"c"}}},
 {"name":"Pump Firmware","type":"COMPONENT","deviceClass":"MEDICAL_TRACKED",
  "medicalDevice":{"issuingAgency":null,"udiBearing":false,"gudidDefaults":{"brandName":null,"companyName":null,"gmdnCode":null},
   "deviceSupportWindow":null,"fdaPremarket":null,"sbomRecipe":null},"provenance":null},
 {"name":"api","type":"COMPONENT","deviceClass":"NONE","medicalDevice":null,"provenance":null}
]}}}`

func TestTheCatalogExportParsesBackStrictly(t *testing.T) {
	var asked string
	srv := sessiontest.NewServer(t, sessiontest.Options{GraphQL: func(op string, _ json.RawMessage) json.RawMessage {
		asked = op
		return json.RawMessage(fdaw158ExportAnswer)
	}})
	rt, _ := srv.Login()
	c, err := rearm.NewWithSession(srv.URL, rt, rearm.SessionTokens{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	exported, err := ExportCatalog(t.Context(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if asked != "ExportCatalog" {
		t.Fatalf("the export asked %q", asked)
	}
	y, err := ToYAML(exported)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(y), "provenance") || strings.Contains(string(y), "null") {
		t.Fatalf("the file carries no provenance and no nulls:\n%s", y)
	}
	if !strings.Contains(string(y), "medicalDevice:") || !strings.Contains(string(y), "fdaPremarket: ENABLED") {
		t.Fatalf("the medicalDevice block is in the file:\n%s", y)
	}
	again, err := Parse(y)
	if err != nil {
		t.Fatalf("the exported file must parse strictly: %v\n%s", err, y)
	}
	got := again.(*CatalogFile)
	if len(got.Components) != 3 {
		t.Fatalf("components: %+v", got.Components)
	}
	md := got.Components[0].MedicalDevice
	if md == nil || md.IssuingAgency == nil || *md.IssuingAgency != rearm.IssuingAgencyGs1 || md.UdiBearing == nil || !*md.UdiBearing ||
		md.GudidDefaults == nil || *md.GudidDefaults.CompanyName != "Acme Medical" ||
		md.DeviceSupportWindow == nil || *md.DeviceSupportWindow.Eos != "2034-12-31" || *md.DeviceSupportWindow.Eol != "2031-06-30" ||
		md.FdaPremarket == nil || *md.FdaPremarket != rearm.PackageKindStateEnabled || md.SbomRecipe == nil || *md.SbomRecipe != "fda-default" {
		t.Errorf("product block lost in the round trip: %+v", md)
	}
	comp := got.Components[1].MedicalDevice
	if comp == nil || comp.UdiBearing == nil || *comp.UdiBearing || comp.GudidDefaults == nil || comp.FdaPremarket != nil || comp.DeviceSupportWindow != nil {
		t.Errorf("an empty stored profile is written as stored (rule E): %+v", comp)
	}
	if got.Components[2].MedicalDevice != nil {
		t.Errorf("a non-device has no block: %+v", got.Components[2].MedicalDevice)
	}
	if got.Components[0].Identifiers[0].IdValue == nil || *got.Components[0].Identifiers[0].IdValue != "00812345678901" {
		t.Errorf("identifiers lost: %+v", got.Components[0].Identifiers)
	}
}
