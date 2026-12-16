package rearm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Pins for the support test and the refusal of the marker (task TPF-283, mutation round): what is
// sent to read the schema, which schemas and answers count, and what a refusal does.

// schemaProbe is the stand-in schema handler that records the request it was asked with.
type schemaProbe struct {
	mu                            sync.Mutex
	method, path, userAgent, auth string
	calls                         int
	body                          string
	status                        int
	delay                         time.Duration
	inFlight, maxInFlight         int
}

func (p *schemaProbe) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.method, p.path, p.userAgent, p.auth = r.Method, r.URL.Path, r.Header.Get("User-Agent"), r.Header.Get("Authorization")
	p.calls++
	p.inFlight++
	p.maxInFlight = max(p.maxInFlight, p.inFlight)
	p.mu.Unlock()
	time.Sleep(p.delay)
	p.mu.Lock()
	p.inFlight--
	p.mu.Unlock()
	status := p.status
	if status == 0 {
		status = http.StatusOK
	}
	serveText(status, "application/graphql+sdl", p.body)(w, r)
}

func uploadsCompressed(t *testing.T, srv *uploadServer, c *Client) bool {
	t.Helper()
	if err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(200_000)), "variables.artifactInput.file"); err != nil {
		t.Fatal(err)
	}
	return markerOf(t, srv.lastUpload(t)) == "GZIP"
}

func TestUploadCompressionSchemaReadRequest(t *testing.T) {
	sdl := supportingSchema(t)
	for _, k := range []struct {
		name string
		opts []Option
		ua   string
	}{{"default user agent", nil, "rearm-client-go/" + Version}, {"the client's user agent", []Option{WithUserAgent("my-tool/1")}, "my-tool/1"}} {
		t.Run(k.name, func(t *testing.T) {
			probe := &schemaProbe{body: sdl}
			srv := newUploadServer(t, probe.serve)
			c, _ := uploadClient(t, srv.URL, k.opts...)
			if !uploadsCompressed(t, srv, c) {
				t.Fatal("the upload was not compressed")
			}
			if probe.method != "GET" || probe.path != "/api/programmatic/schema" || probe.userAgent != k.ua || probe.auth != "" {
				t.Fatalf("schema read: %s %s, user agent %q, authorization %q; want GET /api/programmatic/schema, %q, none", probe.method, probe.path, probe.userAgent, probe.auth, k.ua)
			}
		})
	}
}

func TestUploadCompressionOnlyAnOKAnswerCounts(t *testing.T) {
	sdl := supportingSchema(t)
	for _, status := range []int{http.StatusAccepted, http.StatusNotFound, http.StatusInternalServerError, http.StatusTooManyRequests} {
		probe := &schemaProbe{body: sdl, status: status}
		srv := newUploadServer(t, probe.serve)
		c, reports := uploadClient(t, srv.URL)
		if uploadsCompressed(t, srv, c) || (*reports)[0].Files[0].Outcome != UploadRawServer {
			t.Errorf("status %d with the supporting schema as its body: the upload was compressed", status)
		}
	}
}

func TestUploadCompressionSchemaSizeLimitIsEightMiB(t *testing.T) {
	sdl := supportingSchema(t)
	const limit = 8 * 1024 * 1024
	padded := func(n int) string { return sdl + "\n#" + strings.Repeat("x", n-len(sdl)-2) }
	for _, k := range []struct {
		size int
		want bool
	}{{limit - 1, true}, {limit, true}, {limit + 1, false}} {
		probe := &schemaProbe{body: padded(k.size)}
		srv := newUploadServer(t, probe.serve)
		c, _ := uploadClient(t, srv.URL)
		if got := uploadsCompressed(t, srv, c); got != k.want {
			t.Errorf("a schema of %d bytes: compressed %v, want %v", k.size, got, k.want)
		}
	}
}

func TestUploadCompressionSchemaExtensionsAndNeighbours(t *testing.T) {
	sdl := supportingSchema(t)
	withoutField := strings.Replace(sdl, "  fileCompression: UploadCompression\n", "", 1)
	noGzip := strings.Replace(sdl, "enum UploadCompression {\n  NONE\n  GZIP\n}", "enum UploadCompression {\n  NONE\n}", 1)
	cases := []struct {
		name string
		sdl  string
		want bool
	}{
		{"the field in an extension of the input", withoutField + "\nextend input ArtifactInput {\n  fileCompression: UploadCompression\n}\n", true},
		{"the value in an extension of the enum", noGzip + "\nextend enum UploadCompression {\n  GZIP\n}\n", true},
		{"the field on another input", withoutField + "\ninput OtherInput {\n  fileCompression: UploadCompression\n}\n", false},
		{"the value in another enum", noGzip + "\nenum OtherCompression {\n  GZIP\n}\n", false},
		{"the field of an object type of that name", withoutField + "\ntype Other {\n  fileCompression: UploadCompression\n}\n", false},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			srv := newUploadServer(t, serveSchema(k.sdl))
			c, _ := uploadClient(t, srv.URL)
			if got := uploadsCompressed(t, srv, c); got != k.want {
				t.Fatalf("compressed %v, want %v", got, k.want)
			}
		})
	}
}

// A server that does not answer is given up on at the timeout, and the upload goes on raw.
func TestUploadCompressionSilentServerIsGivenUpOn(t *testing.T) {
	old := schemaReadTimeout
	schemaReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { schemaReadTimeout = old })
	probe := &schemaProbe{body: supportingSchema(t), delay: 2 * time.Second}
	srv := newUploadServer(t, probe.serve)
	c, _ := uploadClient(t, srv.URL)
	start := time.Now()
	compressed := uploadsCompressed(t, srv, c)
	if elapsed := time.Since(start); compressed || elapsed > 1500*time.Millisecond {
		t.Fatalf("compressed %v after %v, want raw within the timeout", compressed, elapsed)
	}
}

// Uploads that start together on one client wait for the one read of the schema.
func TestUploadCompressionConcurrentUploadsReadTheSchemaOnce(t *testing.T) {
	probe := &schemaProbe{body: supportingSchema(t), delay: 200 * time.Millisecond}
	srv := newUploadServer(t, probe.serve)
	c, _ := uploadClient(t, srv.URL)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(200_000)), "variables.artifactInput.file"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if probe.calls != 1 || len(srv.uploads) != 6 {
		t.Fatalf("%d schema reads, %d uploads; want 1 and 6", probe.calls, len(srv.uploads))
	}
	for i, u := range srv.uploads {
		_, vars := u.operationsVariables(t)
		if vars.(map[string]any)["artifactInput"].(map[string]any)["fileCompression"] != "GZIP" {
			t.Errorf("upload %d was not compressed", i)
		}
	}
}

// Paths into lists: only an index of the list names an object, and a bad path is not a panic.
func TestUploadCompressionListPaths(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	vars := map[string]any{"list": []any{map[string]any{"file": nil}, map[string]any{"file": nil}}, "text": "x"}
	for _, k := range []struct {
		path string
		want UploadOutcome
	}{{"variables.list.0.file", UploadSentGzip}, {"variables.list.1.file", UploadSentGzip}, {"variables.list.2.file", UploadRawNotArtifactFile},
		{"variables.list.-1.file", UploadRawNotArtifactFile}, {"variables.list.x.file", UploadRawNotArtifactFile}, {"variables.list.file", UploadRawNotArtifactFile},
		{"variables.text.file", UploadRawNotArtifactFile}, {"variables.text.x.file", UploadRawNotArtifactFile}} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: panic %v", k.path, r)
				}
			}()
			before := len(*reports)
			_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, vars,
				[]FilePart{{Filename: "a.json", Content: bytes.NewReader(compressibleText(200_000)), VariablePath: k.path}})
			if err != nil {
				t.Errorf("%s: %v", k.path, err)
				return
			}
			if got := (*reports)[before].Files[0].Outcome; got != k.want {
				t.Errorf("%s: outcome %s, want %s", k.path, got, k.want)
			}
		}()
	}
}

// refusesMarker reads one shape of answer and no other.
func TestUploadCompressionRefusalIsRecognisedOnItsOwn(t *testing.T) {
	refusal := GraphQLErrors{{Message: "Variable has a field 'fileCompression' that is not defined", Extensions: map[string]any{"classification": "ValidationError"}}}
	cases := []struct {
		name string
		data json.RawMessage
		err  error
		want bool
	}{
		{"no data", nil, refusal, true},
		{"null data", json.RawMessage("null"), refusal, true},
		{"null data with spaces", json.RawMessage(" null\n"), refusal, true},
		{"an empty object as data", json.RawMessage("{}"), refusal, false},
		{"data", json.RawMessage(`{"ok":true}`), refusal, false},
		{"the errors wrapped", nil, errors.Join(errors.New("context"), refusal), true},
		{"no errors", nil, GraphQLErrors{}, false},
		{"no error", nil, nil, false},
		{"another kind of error", nil, errors.New("fileCompression"), false},
	}
	for _, k := range cases {
		if got := refusesMarker(k.data, k.err); got != k.want {
			t.Errorf("%s: %v, want %v", k.name, got, k.want)
		}
	}
}

// An answer with "data": null and the unknown-field error is the refusal too.
func TestUploadCompressionRefusalWithNullData(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	srv.answer = func(u receivedUpload) string {
		if bytes.Contains(u.operations, []byte("fileCompression")) {
			return `{"data":null,"errors":[{"message":"The variables input contains a field name 'fileCompression' that is not defined","extensions":{"classification":"ValidationError"}}]}`
		}
		return `{"data":{"ok":true}}`
	}
	c, _ := uploadClient(t, srv.URL)
	if err := uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(200_000)), "variables.artifactInput.file"); err != nil || srv.uploadCount() != 2 {
		t.Fatalf("expected the resend to succeed in two requests, got %v and %d", err, srv.uploadCount())
	}
}

// noPanic runs f and reports a panic as a failure of the test.
func noPanic(t *testing.T, what string, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: panic: %v", what, r)
		}
	}()
	f()
}

func TestUploadCompressionFormatByName(t *testing.T) {
	for name, want := range map[string]bool{
		"bom.json": true, "BOM.JSON": true, "report.Sarif": true, "bom.cdx.json": true, "a.tar.txt": true, ".json": true,
		"a.zip": false, "a.zzz": false, "a.png": false, "a.json.gz": false, "a.tar.gz": false, "a.": false, "json": false, "": false, "a.cdx": false, "a.xmlx": false, "a.ts": false,
	} {
		noPanic(t, name, func() {
			if got := compressedFormat(name); got != want {
				t.Errorf("compressedFormat(%q) = %v, want %v", name, got, want)
			}
		})
	}
}

func TestUploadCompressionSchemaThatDoesNotParse(t *testing.T) {
	for _, sdl := range []string{"", "type {", "input ArtifactInput {", "}}}"} {
		noPanic(t, sdl, func() {
			if schemaSupportsCompression(sdl) {
				t.Errorf("%q counts as a schema with support", sdl)
			}
		})
	}
}

// seekFailsAt is a reader whose failOn-th Seek fails.
type seekFailsAt struct {
	r         *bytes.Reader
	n, failOn int
}

func (s *seekFailsAt) Read(p []byte) (int, error) { return s.r.Read(p) }

func (s *seekFailsAt) Seek(off int64, whence int) (int64, error) {
	s.n++
	if s.n == s.failOn {
		return 0, errBoom
	}
	return s.r.Seek(off, whence)
}

// A reader that cannot seek while its size is measured goes raw; one that cannot go back after a
// packing attempt that did not pay ends the call.
func TestUploadCompressionSeekFailures(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	for failOn := 1; failOn <= 3; failOn++ {
		got, _ := uploadReport(t, srv, c, reports, "bom.json", &seekFailsAt{r: bytes.NewReader(compressibleText(200_000)), failOn: failOn}, "variables.artifactInput.file")
		if got.Outcome != UploadRawNotSeekable {
			t.Errorf("seek %d fails: outcome %s, want %s", failOn, got.Outcome, UploadRawNotSeekable)
		}
	}
	before := srv.uploadCount()
	err := uploadOne(t, c, "bom.json", &seekFailsAt{r: bytes.NewReader(randomBytes(200_000)), failOn: 4}, "variables.artifactInput.file")
	if !errors.Is(err, errBoom) || srv.uploadCount() != before {
		t.Fatalf("expected the seek error and no request, got %v and %d requests", err, srv.uploadCount()-before)
	}
}
