package rearm

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
)

// Pins for the compression decision of UploadMultipart (task TPF-283, mutation round). The sizes,
// the extensions and the names in the request are written out here, never read from the constants
// of the package, so that a changed constant fails a test.

// positioned is a reader of b whose position is at.
func positioned(b []byte, at int64) *bytes.Reader {
	r := bytes.NewReader(b)
	_, _ = r.Seek(at, io.SeekStart)
	return r
}

// uploadReport sends one file and returns its report and what the server received.
func uploadReport(t *testing.T, srv *uploadServer, c *Client, reports *[]UploadReport, name string, content io.Reader, path string) (UploadedFile, receivedUpload) {
	t.Helper()
	before := len(*reports)
	if err := uploadOne(t, c, name, content, path); err != nil {
		t.Fatal(err)
	}
	if len(*reports) != before+1 || len((*reports)[before].Files) != 1 {
		t.Fatalf("expected one report of one file, got %+v", (*reports)[before:])
	}
	return (*reports)[before].Files[0], srv.lastUpload(t)
}

// markerOf is the fileCompression member of variables.artifactInput in the operations part, "" when absent.
func markerOf(t *testing.T, u receivedUpload) string {
	t.Helper()
	_, vars := u.operationsVariables(t)
	input, _ := vars.(map[string]any)["artifactInput"].(map[string]any)
	s, _ := input["fileCompression"].(string)
	return s
}

func TestUploadCompressionSizesAndExtensionsAsWritten(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	const path = "variables.artifactInput.file"
	type tc struct {
		filename string
		size     int
		want     UploadOutcome
	}
	cases := []tc{{"a.json", 102399, UploadRawBelowThreshold}, {"a.json", 102400, UploadSentGzip}, {"a.json", 102401, UploadSentGzip}}
	for _, ext := range []string{"csv", "htm", "html", "json", "jsonl", "log", "md", "ndjson", "rdf", "sarif", "spdx", "svg", "tsv", "txt", "xml", "yaml", "yml"} {
		cases = append(cases, tc{"f." + ext, 102400, UploadSentGzip})
	}
	for _, ext := range []string{"png", "zip", "gz", "jpg", "pdf", "bin", "c", "js", "cs", "jso", "jsonx", "xm", "xmlx", "ym", "ymlx", "mdx", "tx", "ts", "txtx",
		"ht", "htmlx", "rd", "sar", "spd", "sv", "lo", "ndjso", "ya", "yamlx", "cdx", "tar", "tgz", "z", "zz"} {
		cases = append(cases, tc{"f." + ext, 102400, UploadRawFormat})
	}
	for _, k := range cases {
		content := compressibleText(k.size)
		got, u := uploadReport(t, srv, c, reports, k.filename, bytes.NewReader(content), path)
		if got.Outcome != k.want {
			t.Errorf("%s of %d bytes: outcome %s, want %s", k.filename, k.size, got.Outcome, k.want)
			continue
		}
		wantMarker := ""
		if k.want == UploadSentGzip {
			wantMarker = "GZIP"
			if unpacked, _ := gunzipOneMember(t, u.files[0].body); !bytes.Equal(unpacked, content) {
				t.Errorf("%s: the part does not unpack to the file", k.filename)
			}
		} else if !bytes.Equal(u.files[0].body, content) {
			t.Errorf("%s: the part is not the file as it is", k.filename)
		}
		if m := markerOf(t, u); m != wantMarker {
			t.Errorf("%s: fileCompression %q in the variables, want %q", k.filename, m, wantMarker)
		}
	}
}

// What is sent is the stream the standard library's default writer makes, with no name, no time and
// no comment in its header.
func TestUploadCompressionPartIsTheDefaultLevelStream(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	for _, content := range [][]byte{compressibleText(300_000), bytes.Repeat([]byte("abcdefgh\n"), 30_000)} {
		var want bytes.Buffer
		zw := gzip.NewWriter(&want)
		_, _ = zw.Write(content)
		_ = zw.Close()
		got, u := uploadReport(t, srv, c, reports, "bom.json", bytes.NewReader(content), "variables.artifactInput.file")
		if got.Outcome != UploadSentGzip || !bytes.Equal(u.files[0].body, want.Bytes()) {
			t.Fatalf("%d byte file: outcome %s, part of %d bytes equals the default stream (%d bytes): %v",
				len(content), got.Outcome, len(u.files[0].body), want.Len(), bytes.Equal(u.files[0].body, want.Bytes()))
		}
	}
}

// contentWithGain is text of at least 102400 bytes whose gzip is gain bytes shorter than it.
func contentWithGain(t *testing.T, gain int) []byte {
	t.Helper()
	gzLen := func(b []byte) int {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(b)
		_ = zw.Close()
		return buf.Len()
	}
	base := randomBytes(102400)
	with := func(z int) []byte { return append(append([]byte{}, base...), make([]byte, z)...) }
	guess := gain - (len(base) - gzLen(base))
	for z := max(0, guess-30); z < guess+60; z++ {
		if b := with(z); len(b)-gzLen(b) == gain {
			return b
		}
	}
	t.Fatalf("no content found whose gzip is %d bytes shorter", gain)
	return nil
}

// A stream as long as the file is not smaller; one byte shorter is.
func TestUploadCompressionNotSmallerBoundary(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	for _, k := range []struct {
		gain int
		want UploadOutcome
	}{{2, UploadSentGzip}, {1, UploadSentGzip}, {0, UploadRawNotSmaller}, {-1, UploadRawNotSmaller}} {
		content := contentWithGain(t, k.gain)
		got, u := uploadReport(t, srv, c, reports, "bom.json", bytes.NewReader(content), "variables.artifactInput.file")
		if got.Outcome != k.want || got.OriginalBytes != int64(len(content)) {
			t.Fatalf("gain %d: outcome %s with %d original bytes, want %s and %d", k.gain, got.Outcome, got.OriginalBytes, k.want, len(content))
		}
		if k.want == UploadSentGzip {
			if unpacked, _ := gunzipOneMember(t, u.files[0].body); !bytes.Equal(unpacked, content) || got.SentBytes != int64(len(content)-k.gain) {
				t.Fatalf("gain %d: sent %d bytes, unpacks to the file %v", k.gain, got.SentBytes, bytes.Equal(unpacked, content))
			}
		} else if !bytes.Equal(u.files[0].body, content) || got.SentBytes != int64(len(content)) || markerOf(t, u) != "" {
			t.Fatalf("gain %d: the part must be the file as it is, with no marker", k.gain)
		}
	}
}

// When several reasons apply to a file, the first of the design's order is the one reported.
func TestUploadCompressionOutcomeOrder(t *testing.T) {
	text := compressibleText(200_000)
	cases := []struct {
		name     string
		filename string
		content  func() io.Reader
		path     string
		opts     []Option
		support  bool
		want     UploadOutcome
		schemas  int
	}{
		{"no object and a binary name", "image.png", func() io.Reader { return bytes.NewReader(text) }, "variables.missing.file", nil, true, UploadRawNotArtifactFile, 0},
		{"a binary name that cannot seek", "image.png", func() io.Reader { return notSeekable{bytes.NewReader(text)} }, "variables.artifactInput.file", nil, true, UploadRawFormat, 0},
		{"a small file that cannot seek", "bom.json", func() io.Reader { return notSeekable{bytes.NewReader(text[:500])} }, "variables.artifactInput.file", nil, true, UploadRawNotSeekable, 0},
		{"a binary name on a server without support", "image.png", func() io.Reader { return bytes.NewReader(text) }, "variables.artifactInput.file", nil, false, UploadRawFormat, 0},
		{"a small file on a server without support", "bom.json", func() io.Reader { return bytes.NewReader(text[:500]) }, "variables.artifactInput.file", nil, false, UploadRawBelowThreshold, 0},
		{"incompressible bytes on a server without support", "bom.json", func() io.Reader { return bytes.NewReader(randomBytes(200_000)) }, "variables.artifactInput.file", nil, false, UploadRawServer, 1},
		{"switched off with no object", "image.png", func() io.Reader { return bytes.NewReader(text) }, "variables.missing.file", []Option{WithoutUploadCompression()}, true, UploadRawSwitchedOff, 0},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			schema := supportingSchema(t)
			if !k.support {
				schema = "type Query { x: Int }"
			}
			srv := newUploadServer(t, serveSchema(schema))
			c, reports := uploadClient(t, srv.URL, k.opts...)
			got, _ := uploadReport(t, srv, c, reports, k.filename, k.content(), k.path)
			if got.Outcome != k.want || srv.schemaCount() != k.schemas {
				t.Fatalf("outcome %s after %d schema reads, want %s after %d", got.Outcome, srv.schemaCount(), k.want, k.schemas)
			}
		})
	}
}

// A file the caller has already advanced is sent from where it is, and goes back to where it was.
func TestUploadCompressionFilesStartingPartWay(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	const path = "variables.artifactInput.file"
	big, nearThreshold, random, small := compressibleText(150_010), compressibleText(102_405), randomBytes(200_010), compressibleText(5_010)
	got, u := uploadReport(t, srv, c, reports, "a.json", positioned(big, 10), path)
	if unpacked, _ := gunzipOneMember(t, u.files[0].body); got.Outcome != UploadSentGzip || got.OriginalBytes != 150_000 || !bytes.Equal(unpacked, big[10:]) {
		t.Fatalf("compressed from the position: %+v", got)
	}
	got, u = uploadReport(t, srv, c, reports, "a.json", positioned(nearThreshold, 10), path)
	if got.Outcome != UploadRawBelowThreshold || got.OriginalBytes != 102_395 || !bytes.Equal(u.files[0].body, nearThreshold[10:]) {
		t.Fatalf("the size is counted from the position: %+v", got)
	}
	got, u = uploadReport(t, srv, c, reports, "a.json", positioned(random, 10), path)
	if got.Outcome != UploadRawNotSmaller || !bytes.Equal(u.files[0].body, random[10:]) {
		t.Fatalf("not smaller goes back to the position: %+v", got)
	}
	got, u = uploadReport(t, srv, c, reports, "a.json", positioned(small, 10), path)
	if got.Outcome != UploadRawBelowThreshold || !bytes.Equal(u.files[0].body, small[10:]) {
		t.Fatalf("a small file goes back to the position: %+v", got)
	}
	got, u = uploadReport(t, srv, c, reports, "a.png", positioned(big, 10), path)
	if got.Outcome != UploadRawFormat || !bytes.Equal(u.files[0].body, big[10:]) {
		t.Fatalf("a binary file is sent from the position: %+v", got)
	}
}

// The raw resend sends every file from where it started, including those never measured.
func TestUploadCompressionRawResendFromTheStartingPositions(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	srv.answer = func(u receivedUpload) string {
		if bytes.Contains(u.operations, []byte("fileCompression")) {
			return unknownFieldAnswer
		}
		return `{"data":{"ok":true}}`
	}
	c, reports := uploadClient(t, srv.URL)
	big, png, small := compressibleText(250_007), randomBytes(150_000), compressibleText(3_000)
	vars := map[string]any{"a": map[string]any{"file": nil}, "b": map[string]any{"file": nil}, "c": map[string]any{"file": nil}}
	_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, vars, []FilePart{
		{Filename: "a.json", Content: positioned(big, 7), VariablePath: "variables.a.file"},
		{Filename: "b.png", Content: positioned(png, 11), VariablePath: "variables.b.file"},
		{Filename: "c.txt", Content: positioned(small, 3), VariablePath: "variables.c.file"}})
	if err != nil || srv.uploadCount() != 2 {
		t.Fatalf("expected the resend's data and two requests, got %v and %d", err, srv.uploadCount())
	}
	resent := srv.lastUpload(t)
	if bytes.Contains(resent.operations, []byte("fileCompression")) {
		t.Fatal("the resend carries a marker")
	}
	for i, want := range [][]byte{big[7:], png[11:], small[3:]} {
		if !bytes.Equal(resent.files[i].body, want) {
			t.Errorf("part %d of the resend is not the file from its starting position (%d bytes, want %d)", i, len(resent.files[i].body), len(want))
		}
	}
	if len(*reports) != 2 || (*reports)[1].Files[0].Outcome != UploadRawServer || (*reports)[1].Files[1].Outcome != UploadRawFormat || (*reports)[1].Files[2].Outcome != UploadRawBelowThreshold {
		t.Fatalf("reports of the two requests: %+v", *reports)
	}
}

var errBoom = errors.New("boom")

// flakyReader fails once, after failAt bytes, then reads on.
type flakyReader struct {
	r      *bytes.Reader
	failAt int64
	failed bool
}

func (f *flakyReader) Read(p []byte) (int, error) {
	pos, _ := f.r.Seek(0, io.SeekCurrent)
	if !f.failed && pos >= f.failAt {
		f.failed = true
		return 0, errBoom
	}
	if !f.failed && int64(len(p)) > f.failAt-pos {
		p = p[:f.failAt-pos]
	}
	return f.r.Read(p)
}

func (f *flakyReader) Seek(off int64, whence int) (int64, error) { return f.r.Seek(off, whence) }

// A file that cannot be read while it is packed ends the call; nothing is sent.
func TestUploadCompressionReadErrorEndsTheCall(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, _ := uploadClient(t, srv.URL)
	err := uploadOne(t, c, "bom.json", &flakyReader{r: bytes.NewReader(compressibleText(200_000)), failAt: 50_000}, "variables.artifactInput.file")
	if !errors.Is(err, errBoom) || srv.uploadCount() != 0 {
		t.Fatalf("expected the read error and no request, got %v and %d requests", err, srv.uploadCount())
	}
}

// A marker would stand beside a second file of the same object, whatever that file is.
func TestUploadCompressionSharedObjectWithAnUncompressedFile(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, reports := uploadClient(t, srv.URL)
	text, png := compressibleText(200_000), randomBytes(2_000)
	_, err := UploadMultipart(context.Background(), c, "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, artifactVariables(),
		[]FilePart{{Filename: "a.json", Content: bytes.NewReader(text), VariablePath: "variables.artifactInput.file"},
			{Filename: "b.png", Content: bytes.NewReader(png), VariablePath: "variables.artifactInput.file"}})
	if err != nil {
		t.Fatal(err)
	}
	u := srv.lastUpload(t)
	if got := (*reports)[0].Files[0].Outcome; got != UploadRawNotArtifactFile || markerOf(t, u) != "" || !bytes.Equal(u.files[0].body, text) || !bytes.Equal(u.files[1].body, png) {
		t.Fatalf("the json file must go raw with no marker, got %s", got)
	}
}

// The observer is told before the request leaves, and also when the server then refuses it.
func TestUploadCompressionObserverRunsBeforeTheRequest(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	var told, toldOnArrival atomic.Int32
	srv.answer = func(receivedUpload) string {
		toldOnArrival.Store(told.Load())
		return `{"errors":[{"message":"refused for another reason"}]}`
	}
	c, err := New(srv.URL, "id", "secret", WithoutTokenExchange(), WithUploadObserver(func(UploadReport) { told.Add(1) }))
	if err != nil {
		t.Fatal(err)
	}
	err = uploadOne(t, c, "bom.json", bytes.NewReader(compressibleText(200_000)), "variables.artifactInput.file")
	var gqlErrs GraphQLErrors
	if !errors.As(err, &gqlErrs) || told.Load() != 1 || toldOnArrival.Load() != 1 {
		t.Fatalf("expected the server's errors, one report, and the report made before the request arrived; got %v, %d, %d", err, told.Load(), toldOnArrival.Load())
	}
}

// The packed bytes are written into the body and let go of at once.
func TestUploadCompressionPackedBytesAreReleased(t *testing.T) {
	srv := newUploadServer(t, serveSchema(supportingSchema(t)))
	c, _ := uploadClient(t, srv.URL)
	p, err := c.planUpload(context.Background(), "AddArtifactProgrammatic", AddArtifactProgrammatic_Operation, artifactVariables(),
		[]FilePart{{Filename: "a.json", Content: bytes.NewReader(compressibleText(200_000)), VariablePath: "variables.artifactInput.file"}})
	if err != nil || p.files[0].outcome != UploadSentGzip || len(p.files[0].packed) == 0 {
		t.Fatalf("expected a packed file, got %v %+v", err, p.files[0])
	}
	if _, err := c.sendUpload(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	if p.files[0].packed != nil {
		t.Fatal("the packed bytes are still held after the body was built")
	}
}
