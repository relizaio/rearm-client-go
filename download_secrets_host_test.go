package rearm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// The registry host of the download secrets (task TPF-370): DeliverableDownloadSecrets selects
// registryHost, DeliverableDownloadSecretsWithoutHost is the same operation without it for a server
// that does not have the field, and the schema copy gains only the answer type and the return type
// of deliverableDownloadSecrets.

var downloadSecretsBlanks = regexp.MustCompile(`\s+`)

func downloadSecretsFold(s string) string {
	return strings.TrimSpace(downloadSecretsBlanks.ReplaceAllString(s, " "))
}

// T-4082: the two operation texts, and the type and return type in the schema copy.
func TestTheDownloadSecretsOperationsSelectTheHostOrNot(t *testing.T) {
	const withHost = "query DeliverableDownloadSecrets ($instanceUuid: ID, $instanceUri: String, $deliverableDigest: String!, $namespace: String) { deliverableDownloadSecrets(instanceUuid: $instanceUuid, instanceUri: $instanceUri, deliverableDigest: $deliverableDigest, namespace: $namespace) { login password type registryHost } }"
	const withoutHost = "query DeliverableDownloadSecretsWithoutHost ($instanceUuid: ID, $instanceUri: String, $deliverableDigest: String!, $namespace: String) { deliverableDownloadSecrets(instanceUuid: $instanceUuid, instanceUri: $instanceUri, deliverableDigest: $deliverableDigest, namespace: $namespace) { login password type } }"
	if got := downloadSecretsFold(DeliverableDownloadSecrets_Operation); got != withHost {
		t.Fatalf("DeliverableDownloadSecrets_Operation, got %q", got)
	}
	if got := downloadSecretsFold(DeliverableDownloadSecretsWithoutHost_Operation); got != withoutHost {
		t.Fatalf("DeliverableDownloadSecretsWithoutHost_Operation, got %q", got)
	}

	doc := downloadSecretsSchema(t)
	fields := func(name string) []string {
		t.Helper()
		var out []string
		found := false
		for _, d := range doc.Definitions {
			if d.Name != name {
				continue
			}
			found = true
			for _, f := range d.Fields {
				out = append(out, f.Name+": "+f.Type.String())
			}
		}
		if !found {
			t.Fatalf("type %s not found in the schema copy", name)
		}
		return out
	}
	if got, want := fields("DeliverableDownloadSecrets"), []string{"login: String", "password: String", "type: String", "registryHost: String"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("type DeliverableDownloadSecrets, got %v want %v", got, want)
	}
	if got, want := fields("ComponentAuthentication"), []string{"login: String", "password: String", "type: String"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("type ComponentAuthentication, got %v want %v", got, want)
	}
	var root *ast.FieldDefinition
	for _, d := range doc.Definitions {
		if d.Name == "Query" {
			if f := d.Fields.ForName("deliverableDownloadSecrets"); f != nil {
				root = f
			}
		}
	}
	if root == nil {
		t.Fatal("Query.deliverableDownloadSecrets not found in the schema copy")
	}
	if got := root.Type.String(); got != "DeliverableDownloadSecrets" {
		t.Fatalf("Query.deliverableDownloadSecrets returns %s", got)
	}
}

// T-4083: the typed functions read the host, a null host and the three texts of a server without
// the field, each sending its own operation name.
func TestTheTypedDownloadSecretsReadTheHost(t *testing.T) {
	const aHost = `{"data":{"deliverableDownloadSecrets":{"login":"LOGIN-MARKER-370","password":"PASSWORD-MARKER-370","type":"CREDS","registryHost":"registry.example.com:8443"}}}`
	const aNullHost = `{"data":{"deliverableDownloadSecrets":{"login":"LOGIN-MARKER-370","password":"PASSWORD-MARKER-370","type":"CREDS","registryHost":null}}}`
	const aThree = `{"data":{"deliverableDownloadSecrets":{"login":"LOGIN-MARKER-370","password":"PASSWORD-MARKER-370","type":"CREDS"}}}`
	digest := "sha256:" + strings.Repeat("a", 64)
	ctx := context.Background()

	c, names := downloadSecretsServer(t, aHost)
	resp, err := DeliverableDownloadSecrets(ctx, c, nil, nil, digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := resp.GetDeliverableDownloadSecrets()
	if got == nil || got.GetRegistryHost() == nil || *got.GetRegistryHost() != "registry.example.com:8443" {
		t.Fatalf("the host, got %+v", got)
	}
	downloadSecretsWantNames(t, names, "DeliverableDownloadSecrets")

	c, names = downloadSecretsServer(t, aNullHost)
	resp, err = DeliverableDownloadSecrets(ctx, c, nil, nil, digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	got = resp.GetDeliverableDownloadSecrets()
	if got == nil || got.GetRegistryHost() != nil {
		t.Fatalf("a null host is nil, got %+v", got)
	}
	downloadSecretsWantNames(t, names, "DeliverableDownloadSecrets")

	c, names = downloadSecretsServer(t, aThree)
	three, err := DeliverableDownloadSecretsWithoutHost(ctx, c, nil, nil, digest, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := three.GetDeliverableDownloadSecrets()
	if g == nil || g.GetLogin() == nil || *g.GetLogin() != "LOGIN-MARKER-370" ||
		g.GetPassword() == nil || *g.GetPassword() != "PASSWORD-MARKER-370" ||
		g.GetType() == nil || *g.GetType() != "CREDS" {
		t.Fatalf("the three texts, got %+v", g)
	}
	downloadSecretsWantNames(t, names, "DeliverableDownloadSecretsWithoutHost")
}

// T-4089: no input struct moved with the copy, and the copy holds nothing of compressed uploads.
// The README paragraph that starts "As checked in, the copy is a whole bundle plus the type
// DeliverableDownloadSecrets" says why: the next refresh is whole again, gives the new input fields
// omitempty, and changes this test.
func TestTheSchemaCopyMovedNoInputType(t *testing.T) {
	want := []string{"type", "displayIdentifier", "downloadLinks,omitempty", "inventoryTypes", "bomFormat", "storedIn",
		"tags,omitempty", "status", "version", "file", "fileSce", "stripBom", "digestRecords,omitempty",
		"artifacts,omitempty", "importScope", "importMode", "vexScope", "vexImportMode", "userIssuerClassOverride"}
	art := reflect.TypeOf(ArtifactInput{})
	var got []string
	for i := 0; i < art.NumField(); i++ {
		got = append(got, art.Field(i).Tag.Get("json"))
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("the JSON tags of ArtifactInput, got %v want %v", got, want)
	}

	cc := reflect.TypeOf(CreateComponentInput{})
	if cc.NumField() != 24 {
		t.Fatalf("CreateComponentInput has %d fields, want 24", cc.NumField())
	}
	for i := 0; i < cc.NumField(); i++ {
		if name, _, _ := strings.Cut(cc.Field(i).Tag.Get("json"), ","); name == "kind" {
			t.Fatalf("CreateComponentInput has a field tagged kind: %s", cc.Field(i).Name)
		}
	}

	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"fileCompression", "UploadCompression"} {
		if strings.Contains(string(sdl), text) {
			t.Fatalf("the schema copy holds %s", text)
		}
	}
}

func downloadSecretsSchema(t *testing.T) *ast.SchemaDocument {
	t.Helper()
	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	doc, gerr := parser.ParseSchema(&ast.Source{Name: "programmatic.graphqls", Input: string(sdl)})
	if gerr != nil {
		t.Fatal(gerr)
	}
	return doc
}

// downloadSecretsServer answers every request with answer and records each operation name.
func downloadSecretsServer(t *testing.T, answer string) (*Client, *[]string) {
	t.Helper()
	var mu sync.Mutex
	names := &[]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != ProgrammaticPath {
			w.WriteHeader(404)
			return
		}
		var req struct {
			OperationName string `json:"operationName"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		*names = append(*names, req.OperationName)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, "id", "secret", WithoutTokenExchange())
	if err != nil {
		t.Fatal(err)
	}
	return c, names
}

func downloadSecretsWantNames(t *testing.T, names *[]string, want string) {
	t.Helper()
	if len(*names) != 1 || (*names)[0] != want {
		t.Fatalf("one request named %s, got %v", want, *names)
	}
}
