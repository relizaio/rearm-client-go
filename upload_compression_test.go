package rearm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// Compressed uploads in UploadMultipart (task TPF-283; design TPF-281 architecture round 2, 3.7, 3.11,
// tests T-1474 to T-1477, T-1479, T-1480). The servers here are stand-ins: they answer the schema
// read and parse the multipart body they receive.

// receivedPart is one part of a multipart request as the stand-in server read it.
type receivedPart struct {
	name, filename, contentType string
	body                        []byte
}

// receivedUpload is one multipart GraphQL request.
type receivedUpload struct {
	operations []byte
	fileMap    []byte
	files      []receivedPart
}

// operationsVariables decodes the variables of the operations part, numbers kept as written.
func (u receivedUpload) operationsVariables(t *testing.T) (map[string]any, any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(u.operations))
	dec.UseNumber()
	var ops map[string]any
	if err := dec.Decode(&ops); err != nil {
		t.Fatalf("operations part is not JSON: %v", err)
	}
	return ops, ops["variables"]
}

// uploadServer is a stand-in ReARM: the public schema, the programmatic GraphQL endpoint and,
// optionally, the legacy one with its handshake.
type uploadServer struct {
	*httptest.Server
	mu           sync.Mutex
	schemaCalls  int
	schemaAuth   []string
	uploads      []receivedUpload
	schema       func(w http.ResponseWriter, r *http.Request)
	answer       func(u receivedUpload) string
	programmatic bool
	progCalls    int
	csrfCalls    int
	legacyCalls  int
}

func newUploadServer(t *testing.T, schema func(w http.ResponseWriter, r *http.Request)) *uploadServer {
	t.Helper()
	s := &uploadServer{schema: schema, programmatic: true, answer: func(receivedUpload) string { return `{"data":{"ok":true}}` }}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve(t)))
	t.Cleanup(s.Close)
	return s
}

func (s *uploadServer) serve(t *testing.T) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case TokenPath:
			w.WriteHeader(http.StatusNotFound)
		case SchemaPath:
			s.mu.Lock()
			s.schemaCalls++
			s.schemaAuth = append(s.schemaAuth, r.Header.Get("Authorization"))
			s.mu.Unlock()
			s.schema(w, r)
		case ProgrammaticPath:
			s.mu.Lock()
			s.progCalls++
			s.mu.Unlock()
			if !s.programmatic {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			s.receive(t, w, r)
		case "/api/manual/v1/fetchCsrf":
			s.mu.Lock()
			s.csrfCalls++
			s.mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "JSESSIONID", Value: "sess1"})
			http.SetCookie(w, &http.Cookie{Name: "XSRF-TOKEN", Value: "tok1"})
		case LegacyPath:
			s.mu.Lock()
			s.legacyCalls++
			s.mu.Unlock()
			if r.Header.Get("X-XSRF-TOKEN") != "tok1" {
				t.Errorf("legacy endpoint without the csrf session")
			}
			s.receive(t, w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// receive parses a multipart GraphQL request and answers it.
func (s *uploadServer) receive(t *testing.T, w http.ResponseWriter, r *http.Request) {
	mr, err := r.MultipartReader()
	if err != nil {
		t.Errorf("not a multipart request: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	var u receivedUpload
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Errorf("multipart: %v", err)
			return
		}
		b, _ := io.ReadAll(p)
		switch p.FormName() {
		case "operations":
			u.operations = b
		case "map":
			u.fileMap = b
		default:
			u.files = append(u.files, receivedPart{name: p.FormName(), filename: p.FileName(), contentType: p.Header.Get("Content-Type"), body: b})
		}
	}
	s.mu.Lock()
	s.uploads = append(s.uploads, u)
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, s.answer(u))
}

func (s *uploadServer) lastUpload(t *testing.T) receivedUpload {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.uploads) == 0 {
		t.Fatal("the server received no upload")
	}
	return s.uploads[len(s.uploads)-1]
}

func (s *uploadServer) uploadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

func (s *uploadServer) schemaCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.schemaCalls
}

// supportingSchema is the checked-in programmatic schema with the field and the enum added, as a
// server that unpacks compressed uploads publishes it.
func supportingSchema(t *testing.T) string {
	t.Helper()
	sdl, err := os.ReadFile("schema/programmatic.graphqls")
	if err != nil {
		t.Fatal(err)
	}
	s := string(sdl)
	const head = "input ArtifactInput {\n"
	if !strings.Contains(s, head) {
		t.Fatal("input ArtifactInput not found in the schema copy")
	}
	// A schema copy refreshed from a backend that already serves the field and
	// the enum is the supporting schema as it is; adding them again would make
	// a schema that does not parse.
	const field = "  fileCompression: UploadCompression\n"
	const enum = "enum UploadCompression {\n  NONE\n  GZIP\n}"
	if strings.Contains(s, field) && strings.Contains(s, enum) {
		return s
	}
	s = strings.Replace(s, head, head+field, 1)
	return s + "\n" + enum + "\n"
}

func serveText(status int, contentType, body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func serveSchema(sdl string) func(w http.ResponseWriter, r *http.Request) {
	return serveText(http.StatusOK, "application/graphql+sdl", sdl)
}

// uploadClient is a key client with Basic (no exchange) and an observer that keeps every report.
func uploadClient(t *testing.T, url string, opts ...Option) (*Client, *[]UploadReport) {
	t.Helper()
	var mu sync.Mutex
	reports := &[]UploadReport{}
	opts = append([]Option{WithoutTokenExchange(), WithUploadObserver(func(r UploadReport) {
		mu.Lock()
		defer mu.Unlock()
		*reports = append(*reports, r)
	})}, opts...)
	c, err := New(url, "id", "secret", opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c, reports
}

// compressibleText is n bytes of JSON-like text that gzip packs well.
func compressibleText(n int) []byte {
	var b bytes.Buffer
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "{\"name\":\"component-%06d\",\"version\":\"1.%d.0\",\"purl\":\"pkg:npm/component-%06d@1.%d.0\"},\n", i, i%7, i, i%7)
	}
	return b.Bytes()[:n]
}

// randomBytes is n bytes that gzip cannot pack.
func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(281)).Read(b)
	return b
}

// gunzipOneMember reads p as exactly one gzip member followed by the end of input.
func gunzipOneMember(t *testing.T, p []byte) ([]byte, *gzip.Reader) {
	t.Helper()
	br := bytes.NewReader(p)
	zr, err := gzip.NewReader(br)
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	zr.Multistream(false)
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip member does not unpack: %v", err)
	}
	if br.Len() != 0 {
		t.Fatalf("%d bytes after the gzip member", br.Len())
	}
	return out, zr
}

func artifactVariables() map[string]any {
	return map[string]any{"artifactInput": map[string]any{"file": nil, "type": "BOM"}}
}

// uploadOne sends one file at variables.artifactInput.file (or the path given).
func uploadOne(t *testing.T, c *Client, name string, content io.Reader, path string) error {
	t.Helper()
	_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation,
		artifactVariables(), []FilePart{{Filename: name, Content: content, VariablePath: path}})
	return err
}

// notSeekable hides the Seek of a reader.
type notSeekable struct{ io.Reader }

// T-1474: which files go compressed.
func TestUploadCompressionCandidateRule(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	const path = "variables.artifactInput.file"
	text := func(n int) []byte { return compressibleText(n) }
	type tc struct {
		name     string
		filename string
		content  []byte
		reader   func([]byte) io.Reader
		path     string
		want     UploadOutcome
	}
	cases := []tc{
		{"at the threshold", "bom.json", text(UploadCompressionThreshold), nil, path, UploadSentGzip},
		{"one byte below the threshold", "bom.json", text(UploadCompressionThreshold - 1), nil, path, UploadRawBelowThreshold},
		{"upper case extension", "BOM.JSON", text(200_000), nil, path, UploadSentGzip},
		{"two extensions", "bom.cdx.json", text(200_000), nil, path, UploadSentGzip},
		{"already gzip by name", "sbom.json.gz", text(200_000), nil, path, UploadRawFormat},
		{"png", "image.png", text(200_000), nil, path, UploadRawFormat},
		{"zip", "archive.zip", text(200_000), nil, path, UploadRawFormat},
		{"no extension", "README", text(200_000), nil, path, UploadRawFormat},
		{"trailing dot", "bom.", text(200_000), nil, path, UploadRawFormat},
		{"not seekable", "bom.json", text(200_000), func(b []byte) io.Reader { return notSeekable{bytes.NewReader(b)} }, path, UploadRawNotSeekable},
		{"source code entry file", "bom.json", text(200_000), nil, "variables.artifactInput.fileSce", UploadRawNotArtifactFile},
		{"path naming no object", "bom.json", text(200_000), nil, "variables.missing.file", UploadRawNotArtifactFile},
		{"path outside the variables", "bom.json", text(200_000), nil, "artifactInput.file", UploadRawNotArtifactFile},
		{"random bytes", "x.json", randomBytes(200_000), nil, path, UploadRawNotSmaller},
	}
	for _, ext := range compressedExtensions {
		cases = append(cases, tc{"extension " + ext, "f." + ext, text(150_000), nil, path, UploadSentGzip})
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			var r io.Reader = bytes.NewReader(k.content)
			if k.reader != nil {
				r = k.reader(k.content)
			}
			before := len(*reports)
			if err := uploadOne(t, c, k.filename, r, k.path); err != nil {
				t.Fatal(err)
			}
			if len(*reports) != before+1 || len((*reports)[before].Files) != 1 {
				t.Fatalf("expected one report of one file, got %+v", (*reports)[before:])
			}
			got := (*reports)[before].Files[0]
			if got.Outcome != k.want || got.Filename != k.filename || got.OriginalBytes != int64(len(k.content)) {
				t.Fatalf("report %+v, want outcome %s, %d original bytes", got, k.want, len(k.content))
			}
			u := srv.lastUpload(t)
			part := u.files[0]
			if part.filename != k.filename {
				t.Fatalf("part file name %q, want %q", part.filename, k.filename)
			}
			marked := bytes.Contains(u.operations, []byte(fileCompressionField))
			if k.want == UploadSentGzip {
				unpacked, _ := gunzipOneMember(t, part.body)
				if !bytes.Equal(unpacked, k.content) || !marked || got.SentBytes != int64(len(part.body)) || got.SentBytes >= got.OriginalBytes {
					t.Fatalf("compressed part: unpacks to the file %v, marked %v, sent %d of %d (part %d)",
						bytes.Equal(unpacked, k.content), marked, got.SentBytes, got.OriginalBytes, len(part.body))
				}
				return
			}
			if !bytes.Equal(part.body, k.content) || marked || got.SentBytes != got.OriginalBytes {
				t.Fatalf("raw part: original bytes %v, marker in the request %v, sent %d of %d", bytes.Equal(part.body, k.content), marked, got.SentBytes, got.OriginalBytes)
			}
		})
	}
	if n := srv.schemaCount(); n != 1 {
		t.Fatalf("the schema was read %d times, want once", n)
	}
}

// Two files bound to one object: the marker would describe both, so both go raw.
func TestUploadCompressionTwoFilesOnOneObjectGoRaw(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	a, b := compressibleText(200_000), compressibleText(150_000)
	_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, artifactVariables(),
		[]FilePart{{Filename: "a.json", Content: bytes.NewReader(a), VariablePath: "variables.artifactInput.file"},
			{Filename: "b.json", Content: bytes.NewReader(b), VariablePath: "variables.artifactInput.file"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range (*reports)[0].Files {
		if f.Outcome != UploadRawNotArtifactFile {
			t.Fatalf("report %+v, want %s", f, UploadRawNotArtifactFile)
		}
	}
	u := srv.lastUpload(t)
	if bytes.Contains(u.operations, []byte(fileCompressionField)) || !bytes.Equal(u.files[0].body, a) || !bytes.Equal(u.files[1].body, b) {
		t.Fatal("both files must go raw with no marker")
	}
	if srv.schemaCount() != 0 {
		t.Fatal("no candidate, so no schema read")
	}
}

// batchFiles is the batch of T-1475: three files in two releases, the first and the third compressible.
func batchFiles(first, png, third []byte) []FilePart {
	return []FilePart{
		{Filename: "bom.cdx.json", Content: bytes.NewReader(first), VariablePath: "variables.releaseInputsProg.0.artifacts.0.file"},
		{Filename: "logo.png", Content: bytes.NewReader(png), VariablePath: "variables.releaseInputsProg.0.artifacts.1.file"},
		{Filename: "vex.json", Content: bytes.NewReader(third), VariablePath: "variables.releaseInputsProg.1.artifacts.0.file"},
	}
}

func batchVariables() map[string]any {
	return map[string]any{"releaseInputsProg": []any{
		map[string]any{"version": "1.0.0", "build": int64(9007199254740993), "score": 0.1234567890123,
			"artifacts": []any{map[string]any{"file": nil, "type": "BOM"}, map[string]any{"file": nil, "type": "OTHER"}}},
		map[string]any{"version": "1.0.1", "artifacts": []any{map[string]any{"file": nil, "type": "VEX"}}},
	}}
}

func sendBatch(t *testing.T, c *Client, first, png, third []byte) {
	t.Helper()
	if _, err := UploadMultipart(context.Background(), c, "AddReleasesProgrammatic", "mutation AddReleasesProgrammatic { x }",
		batchVariables(), batchFiles(first, png, third)); err != nil {
		t.Fatal(err)
	}
}

// T-1475: the wire contract of 3.11.
func TestUploadCompressionWireContract(t *testing.T) {
	first, png, third := compressibleText(300_000), randomBytes(150_000), compressibleText(120_000)
	rawSrv := newUploadServer(t, serveSchema(supportingSchema(t)))
	rawClient, _ := uploadClient(t, rawSrv.URL, WithoutUploadCompression())
	sendBatch(t, rawClient, first, png, third)
	raw := rawSrv.lastUpload(t)

	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, _ := uploadClient(t, srv.URL)
	sendBatch(t, c, first, png, third)
	sendBatch(t, c, first, png, third)
	got := srv.lastUpload(t)

	rawOps, rawVars := raw.operationsVariables(t)
	gotOps, gotVars := got.operationsVariables(t)
	if rawOps["query"] != gotOps["query"] || rawOps["operationName"] != gotOps["operationName"] {
		t.Fatalf("query or operation name changed: %v / %v", gotOps["operationName"], gotOps["query"])
	}
	releases := rawVars.(map[string]any)["releaseInputsProg"].([]any)
	releases[0].(map[string]any)["artifacts"].([]any)[0].(map[string]any)[fileCompressionField] = fileCompressionGzip
	releases[1].(map[string]any)["artifacts"].([]any)[0].(map[string]any)[fileCompressionField] = fileCompressionGzip
	if !reflect.DeepEqual(rawVars, gotVars) {
		t.Fatalf("variables differ from the raw request plus two markers:\n got %v\nwant %v", gotVars, rawVars)
	}
	if n := gotVars.(map[string]any)["releaseInputsProg"].([]any)[0].(map[string]any)["build"]; n != json.Number("9007199254740993") {
		t.Fatalf("integer above 2^53 became %v", n)
	}
	if n := gotVars.(map[string]any)["releaseInputsProg"].([]any)[0].(map[string]any)["score"]; n != json.Number("0.1234567890123") {
		t.Fatalf("decimal became %v", n)
	}
	if !bytes.Equal(raw.fileMap, got.fileMap) || len(raw.files) != len(got.files) {
		t.Fatalf("map part %s, want %s", got.fileMap, raw.fileMap)
	}
	originals := [][]byte{first, png, third}
	for i := range got.files {
		r, g := raw.files[i], got.files[i]
		if r.name != g.name || r.filename != g.filename || r.contentType != g.contentType {
			t.Fatalf("part %d: %q %q %q, raw %q %q %q", i, g.name, g.filename, g.contentType, r.name, r.filename, r.contentType)
		}
		if i == 1 {
			if !bytes.Equal(g.body, png) {
				t.Fatal("the png part must be the file as it is")
			}
			continue
		}
		unpacked, zr := gunzipOneMember(t, g.body)
		if !bytes.Equal(unpacked, originals[i]) {
			t.Fatalf("part %d does not unpack to the file", i)
		}
		if zr.Name != "" || !zr.ModTime.IsZero() {
			t.Fatalf("part %d header: name %q, time %v; want empty and zero", i, zr.Name, zr.ModTime)
		}
	}
	srv.mu.Lock()
	firstSend := srv.uploads[0]
	srv.mu.Unlock()
	for i := range got.files {
		if !bytes.Equal(firstSend.files[i].body, got.files[i].body) {
			t.Fatalf("part %d differs between two builds of the same request", i)
		}
	}
}

// T-1476: the support test, its answers and its cost.
func TestUploadCompressionSupportTest(t *testing.T) {
	sdl := supportingSchema(t)
	old := schemaReadTimeout
	schemaReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { schemaReadTimeout = old })
	hang := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}
	tooLarge := sdl + "\n" + strings.Repeat("# padding padding padding padding padding padding padding padding\n", (schemaReadLimit/66)+10)
	withoutField := strings.Replace(sdl, "  fileCompression: UploadCompression\n", "", 1)
	otherType := strings.Replace(sdl, "  fileCompression: UploadCompression\n", "  fileCompression: String\n", 1)
	listType := strings.Replace(sdl, "  fileCompression: UploadCompression\n", "  fileCompression: [UploadCompression]\n", 1)
	noGzip := strings.Replace(sdl, "enum UploadCompression {\n  NONE\n  GZIP\n}", "enum UploadCompression {\n  NONE\n}", 1)
	cases := []struct {
		name       string
		schema     func(w http.ResponseWriter, r *http.Request)
		compressed bool
	}{
		{"the schema with the field", serveSchema(sdl), true},
		{"a schema without the field", serveSchema(withoutField), false},
		{"404", serveText(http.StatusNotFound, "text/plain", "not found"), false},
		{"an HTML page with 200", serveText(http.StatusOK, "text/html", "<html><body>hello</body></html>"), false},
		{"429", serveText(http.StatusTooManyRequests, "application/json", `{"message":"slow down"}`), false},
		{"no answer within the timeout", hang, false},
		{"more than 8 MiB", serveSchema(tooLarge), false},
		{"text that does not parse", serveSchema("type {"), false},
		{"the field with another type", serveSchema(otherType), false},
		{"the field as a list", serveSchema(listType), false},
		{"the enum without GZIP", serveSchema(noGzip), false},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			srv := newUploadServer(t, k.schema)
			c, reports := uploadClient(t, srv.URL)
			file := compressibleText(200_000)
			for i := 0; i < 3; i++ {
				if err := uploadOne(t, c, "bom.json", bytes.NewReader(file), "variables.artifactInput.file"); err != nil {
					t.Fatal(err)
				}
				u := srv.lastUpload(t)
				marked := bytes.Contains(u.operations, []byte(fileCompressionField))
				want := UploadRawServer
				if k.compressed {
					want = UploadSentGzip
				}
				if marked != k.compressed || (*reports)[i].Files[0].Outcome != want {
					t.Fatalf("upload %d: marked %v, outcome %s; want compressed %v", i, marked, (*reports)[i].Files[0].Outcome, k.compressed)
				}
				if !k.compressed && !bytes.Equal(u.files[0].body, file) {
					t.Fatalf("upload %d: the raw part is not the file", i)
				}
			}
			if srv.schemaCount() != 1 {
				t.Fatalf("the schema was read %d times for three uploads, want once", srv.schemaCount())
			}
			if srv.schemaAuth[0] != "" {
				t.Fatal("the schema read must carry no Authorization header")
			}
		})
	}
	t.Run("an upload with no candidate file", func(t *testing.T) {
		srv := newUploadServer(t, serveSchema(sdl))
		c, _ := uploadClient(t, srv.URL)
		if err := uploadOne(t, c, "image.png", bytes.NewReader(compressibleText(200_000)), "variables.artifactInput.file"); err != nil {
			t.Fatal(err)
		}
		if srv.schemaCount() != 0 {
			t.Fatal("no candidate file, so no schema read")
		}
	})
	t.Run("a client built WithoutUploadCompression", func(t *testing.T) {
		srv := newUploadServer(t, serveSchema(sdl))
		c, reports := uploadClient(t, srv.URL, WithoutUploadCompression())
		file := compressibleText(200_000)
		if err := uploadOne(t, c, "bom.json", bytes.NewReader(file), "variables.artifactInput.file"); err != nil {
			t.Fatal(err)
		}
		u := srv.lastUpload(t)
		if srv.schemaCount() != 0 || bytes.Contains(u.operations, []byte(fileCompressionField)) || !bytes.Equal(u.files[0].body, file) {
			t.Fatal("switched off: no schema read, no marker, the file as it is")
		}
		if got := (*reports)[0].Files[0]; got.Outcome != UploadRawSwitchedOff || got.OriginalBytes != int64(len(file)) {
			t.Fatalf("report %+v, want %s", got, UploadRawSwitchedOff)
		}
	})
}

const unknownFieldAnswer = `{"errors":[{"message":"Validation error (WrongType@[addArtifactProgrammatic]) : The variables input contains a field name 'fileCompression' that is not defined for input object type 'ArtifactInput' ","extensions":{"classification":"ValidationError"}}]}`

// T-1477: one raw resend, and only for the unknown-field answer.
func TestUploadCompressionRawResend(t *testing.T) {
	sdl := supportingSchema(t)
	t.Run("a server without the field behind a schema that has it", func(t *testing.T) {
		srv := newUploadServer(t, serveSchema(sdl))
		srv.answer = func(u receivedUpload) string {
			if bytes.Contains(u.operations, []byte(fileCompressionField)) {
				return unknownFieldAnswer
			}
			return `{"data":{"ok":true}}`
		}
		c, reports := uploadClient(t, srv.URL)
		file := compressibleText(250_000)
		data, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation,
			artifactVariables(), []FilePart{{Filename: "bom.json", Content: bytes.NewReader(file), VariablePath: "variables.artifactInput.file"}})
		if err != nil || string(data) != `{"ok":true}` {
			t.Fatalf("expected the resend's data, got %s, %v", data, err)
		}
		if srv.uploadCount() != 2 {
			t.Fatalf("expected exactly two upload requests, got %d", srv.uploadCount())
		}
		resent := srv.lastUpload(t)

		offSrv := newUploadServer(t, serveSchema(sdl))
		off, _ := uploadClient(t, offSrv.URL, WithoutUploadCompression())
		if err := uploadOne(t, off, "bom.json", bytes.NewReader(file), "variables.artifactInput.file"); err != nil {
			t.Fatal(err)
		}
		want := offSrv.lastUpload(t)
		if !reflect.DeepEqual(resent, want) {
			t.Fatal("the resend differs from what a client WithoutUploadCompression sends")
		}
		if len(*reports) != 2 || (*reports)[0].Files[0].Outcome != UploadSentGzip || (*reports)[1].Files[0].Outcome != UploadRawServer {
			t.Fatalf("expected two reports, gzip then raw for the server, got %+v", *reports)
		}
		if err := uploadOne(t, c, "bom.json", bytes.NewReader(file), "variables.artifactInput.file"); err != nil {
			t.Fatal(err)
		}
		if srv.uploadCount() != 3 || bytes.Contains(srv.lastUpload(t).operations, []byte(fileCompressionField)) || srv.schemaCount() != 1 {
			t.Fatal("a later upload on the same client must go raw at once, without another schema read")
		}
	})
	variants := []struct{ name, answer string }{
		{"a validation error naming another field", `{"errors":[{"message":"The variables input contains a field name 'tpf281NoSuchField' that is not defined","extensions":{"classification":"ValidationError"}}]}`},
		{"the field named, with data", `{"data":{"ok":null},"errors":[{"message":"fileCompression","extensions":{"classification":"ValidationError"}}]}`},
		{"the field named in a data fetching error", `{"errors":[{"message":"fileCompression failed","extensions":{"classification":"DataFetchingException"}}]}`},
		{"one unknown-field error beside another error", `{"errors":[{"message":"field 'fileCompression' not defined","extensions":{"classification":"ValidationError"}},{"message":"other","extensions":{"classification":"ValidationError"}}]}`},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			srv := newUploadServer(t, serveSchema(sdl))
			srv.answer = func(receivedUpload) string { return v.answer }
			c, _ := uploadClient(t, srv.URL)
			err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(250_000)), "variables.artifactInput.file")
			var gqlErrs GraphQLErrors
			if !errors.As(err, &gqlErrs) {
				t.Fatalf("expected the GraphQL errors, got %T %v", err, err)
			}
			if srv.uploadCount() != 1 {
				t.Fatalf("expected one request, got %d", srv.uploadCount())
			}
		})
	}
	t.Run("the unknown-field answer to a raw request", func(t *testing.T) {
		srv := newUploadServer(t, serveSchema(sdl))
		srv.answer = func(receivedUpload) string { return unknownFieldAnswer }
		c, _ := uploadClient(t, srv.URL)
		err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(1000)), "variables.artifactInput.file")
		var gqlErrs GraphQLErrors
		if !errors.As(err, &gqlErrs) || srv.uploadCount() != 1 {
			t.Fatalf("a request without a marker is never resent: %v, %d requests", err, srv.uploadCount())
		}
	})
	t.Run("a file that cannot be read again", func(t *testing.T) {
		srv := newUploadServer(t, serveSchema(sdl))
		srv.answer = func(receivedUpload) string { return unknownFieldAnswer }
		c, _ := uploadClient(t, srv.URL)
		_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, map[string]any{
			"a": map[string]any{"file": nil}, "b": map[string]any{"file": nil}}, []FilePart{
			{Filename: "bom.json", Content: bytes.NewReader(compressibleText(250_000)), VariablePath: "variables.a.file"},
			{Filename: "notes.txt", Content: notSeekable{strings.NewReader("short")}, VariablePath: "variables.b.file"}})
		var gqlErrs GraphQLErrors
		if !errors.As(err, &gqlErrs) || srv.uploadCount() != 1 {
			t.Fatalf("without a way to read every file again the answer is returned: %v, %d requests", err, srv.uploadCount())
		}
		if err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(250_000)), "variables.artifactInput.file"); !errors.As(err, &gqlErrs) {
			t.Fatalf("expected the server's answer, got %v", err)
		}
		if bytes.Contains(srv.lastUpload(t).operations, []byte(fileCompressionField)) {
			t.Fatal("the server is known not to support compressed uploads after the refusal")
		}
	})
}

// countingReadSeeker counts the bytes read and the passes that start at the beginning.
type countingReadSeeker struct {
	r      *bytes.Reader
	read   int64
	passes int
}

func (c *countingReadSeeker) Read(p []byte) (int, error) {
	if pos, _ := c.r.Seek(0, io.SeekCurrent); pos == 0 && len(p) > 0 {
		c.passes++
	}
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func (c *countingReadSeeker) Seek(off int64, whence int) (int64, error) { return c.r.Seek(off, whence) }

// T-1479: the client does not double its memory, and reads a file once or twice.
func TestUploadCompressionReadsAndBuffer(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, _ := uploadClient(t, srv.URL)
	cases := []struct {
		name    string
		content []byte
		passes  int
	}{
		{"compressible", compressibleText(300_000), 1},
		{"incompressible", randomBytes(300_000), 2},
		{"under the threshold", compressibleText(50_000), 1},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			r := &countingReadSeeker{r: bytes.NewReader(k.content)}
			if err := uploadOne(t, c, "bom.json", r, "variables.artifactInput.file"); err != nil {
				t.Fatal(err)
			}
			size := int64(len(k.content))
			if r.passes != k.passes {
				t.Fatalf("read in %d passes, want %d", r.passes, k.passes)
			}
			if k.passes == 1 && r.read != size {
				t.Fatalf("read %d bytes, want %d", r.read, size)
			}
			if k.passes == 2 && (r.read <= size || r.read > 2*size) {
				t.Fatalf("read %d bytes in two passes of a %d byte file", r.read, size)
			}
		})
	}
	t.Run("the attempt buffer stays below the original size", func(t *testing.T) {
		cases := []struct {
			content    []byte
			notSmaller bool
		}{{randomBytes(300_000), true}, {compressibleText(300_000), false}}
		for _, k := range cases {
			out, err := gzipWithin(bytes.NewReader(k.content), int64(len(k.content)))
			if errors.Is(err, errNotSmaller) != k.notSmaller || (!k.notSmaller && err != nil) {
				t.Fatalf("attempt ended with %v, want not smaller %v", err, k.notSmaller)
			}
			if cap(out.buf) >= len(k.content) {
				t.Fatalf("buffer capacity %d for a %d byte file", cap(out.buf), len(k.content))
			}
		}
	})
}

// T-1480: the schema read does not disturb the fallback to the legacy endpoint.
func TestUploadCompressionLegacyFallback(t *testing.T) {
	srv := newUploadServer(t, serveText(http.StatusNotFound, "text/plain", "not found"))
	srv.programmatic = false
	var reports []UploadReport
	c, err := New(srv.URL, "id", "secret", WithUploadObserver(func(r UploadReport) { reports = append(reports, r) }))
	if err != nil {
		t.Fatal(err)
	}
	file := compressibleText(200_000)
	if err := uploadOne(t, c, "bom.json", bytes.NewReader(file), "variables.artifactInput.file"); err != nil {
		t.Fatal(err)
	}
	u := srv.lastUpload(t)
	if bytes.Contains(u.operations, []byte(fileCompressionField)) || !bytes.Equal(u.files[0].body, file) {
		t.Fatal("the upload must go raw on the legacy path")
	}
	if srv.progCalls != 1 || srv.csrfCalls != 1 || srv.legacyCalls != 1 || srv.schemaCount() != 1 {
		t.Fatalf("expected one 404 probe, one handshake, one legacy call and one schema read; got prog=%d csrf=%d legacy=%d schema=%d",
			srv.progCalls, srv.csrfCalls, srv.legacyCalls, srv.schemaCount())
	}
	if len(reports) != 1 || reports[0].Files[0].Outcome != UploadRawServer {
		t.Fatalf("report %+v, want %s", reports, UploadRawServer)
	}
}

// The two options reach the clients of every constructor: key, browser-login session, identity token.
func TestUploadOptionsReachEveryClientKind(t *testing.T) {
	observed := 0
	opts := []Option{WithoutUploadCompression(), WithUploadObserver(func(UploadReport) { observed++ })}
	key, err := New("https://rearm.example", "id", "secret", opts...)
	if err != nil {
		t.Fatal(err)
	}
	session, err := NewWithSession("https://rearm.example", "refresh", SessionTokens{}, nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	assertion, err := NewWithAssertion("https://rearm.example", "", AssertionSource(func(context.Context) (string, error) { return "", nil }), opts...)
	if err != nil {
		t.Fatal(err)
	}
	defaults, err := New("https://rearm.example", "id", "secret")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*Client{"key": key, "session": session, "assertion": assertion} {
		if c.upload == nil || c.upload.mode != uploadCompressionOff || c.upload.observer == nil {
			t.Fatalf("%s client: compression switch or observer not applied", name)
		}
		c.upload.observer(UploadReport{})
	}
	if observed != 3 {
		t.Fatalf("observer called %d times, want 3", observed)
	}
	if defaults.upload == nil || defaults.upload.mode != uploadCompressionAuto || defaults.upload.observer != nil {
		t.Fatal("a client without options compresses and has no observer")
	}
}
