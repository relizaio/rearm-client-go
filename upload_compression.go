package rearm

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"
)

// Compressed uploads. UploadMultipart sends a large text file of an artifact as one gzip stream
// inside its multipart part and marks the artifact object with "fileCompression":"GZIP" in the
// variables; the server unpacks the part before anything reads the file and stores the original.
// The client does so only when the server's public schema says it can, and falls back to the raw
// file once when a server refuses the marker.

// SchemaPath is the public schema of the programmatic endpoint. It needs no credential.
const SchemaPath = "/api/programmatic/schema"

// UploadCompressionThreshold is the smallest file, in bytes, that UploadMultipart tries to compress.
const UploadCompressionThreshold = 102400

// The names the client writes and reads in a request and in the server's schema.
const (
	fileVariableField     = "file"
	fileCompressionField  = "fileCompression"
	fileCompressionGzip   = "GZIP"
	artifactInputType     = "ArtifactInput"
	uploadCompressionEnum = "UploadCompression"
)

// compressedExtensions are the last extensions (lower case, sorted) of the files that are tried.
var compressedExtensions = []string{
	"csv", "htm", "html", "json", "jsonl", "log", "md", "ndjson", "rdf", "sarif", "spdx", "svg", "tsv", "txt", "xml", "yaml", "yml",
}

// schemaReadTimeout and schemaReadLimit bound the one read of the server's schema.
var schemaReadTimeout = 15 * time.Second

const schemaReadLimit = 8 << 20

// UploadOutcome is how UploadMultipart sent one file.
type UploadOutcome string

// The outcomes, in the order of precedence when several reasons apply to one file.
const (
	// UploadSentGzip: the file went as one gzip stream, marked in the variables.
	UploadSentGzip UploadOutcome = "SENT_GZIP"
	// UploadRawSwitchedOff: the client was built WithoutUploadCompression.
	UploadRawSwitchedOff UploadOutcome = "RAW_SWITCHED_OFF"
	// UploadRawNotArtifactFile: the variable path does not end in .file, or names no object of the
	// variables, or another file of the request is bound to the same object.
	UploadRawNotArtifactFile UploadOutcome = "RAW_NOT_ARTIFACT_FILE"
	// UploadRawFormat: the file name's last extension is not one of the text formats tried.
	UploadRawFormat UploadOutcome = "RAW_FORMAT"
	// UploadRawNotSeekable: the content is not an io.ReadSeeker.
	UploadRawNotSeekable UploadOutcome = "RAW_NOT_SEEKABLE"
	// UploadRawBelowThreshold: the file is smaller than UploadCompressionThreshold.
	UploadRawBelowThreshold UploadOutcome = "RAW_BELOW_THRESHOLD"
	// UploadRawServer: the server does not support compressed uploads.
	UploadRawServer UploadOutcome = "RAW_SERVER"
	// UploadRawNotSmaller: the file is not smaller compressed.
	UploadRawNotSmaller UploadOutcome = "RAW_NOT_SMALLER"
)

// UploadedFile is one file part of an upload as it is about to be sent.
type UploadedFile struct {
	Filename      string
	OriginalBytes int64
	SentBytes     int64
	Outcome       UploadOutcome
}

// UploadReport is what one request of UploadMultipart carries.
type UploadReport struct {
	Files []UploadedFile
}

// uploadCompressionMode is the client's switch.
type uploadCompressionMode int

const (
	uploadCompressionAuto uploadCompressionMode = iota
	uploadCompressionOff
)

// serverSupport is what the client learned about the server.
type serverSupport int

const (
	supportUnknown serverSupport = iota
	supportYes
	supportNo
)

// WithoutUploadCompression makes UploadMultipart send every file as it is, and never read the
// server's schema.
func WithoutUploadCompression() Option {
	return func(o *options) { o.uploadCompression = uploadCompressionOff }
}

// WithUploadObserver has f called with the report of each request UploadMultipart is about to
// send: once per call, and once more before a raw resend.
func WithUploadObserver(f func(UploadReport)) Option {
	return func(o *options) { o.uploadObserver = f }
}

// uploadState is a client's compression switch, observer and what it learned about the server
// (kept in memory for the life of the client).
type uploadState struct {
	mode     uploadCompressionMode
	observer func(UploadReport)
	mu       sync.Mutex
	support  serverSupport
}

func newUploadState(o *options) *uploadState {
	return &uploadState{mode: o.uploadCompression, observer: o.uploadObserver}
}

func (s *uploadState) markUnsupported() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.support = supportNo
}

// serverSupports reads the server's schema once per client; any failure means no.
func (c *Client) serverSupports(ctx context.Context) bool {
	s := c.upload
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.support == supportUnknown {
		s.support = supportNo
		if c.readSchemaSupport(ctx) {
			s.support = supportYes
		}
	}
	return s.support == supportYes
}

// readSchemaSupport fetches the public schema without a credential, below the client's
// authentication layer, and looks for the field and the enum value.
func (c *Client) readSchemaSupport(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, schemaReadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.root+SchemaPath, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", c.transport.userAgent)
	resp, err := c.transport.next.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, schemaReadLimit+1))
	if err != nil || len(raw) > schemaReadLimit {
		return false
	}
	return schemaSupportsCompression(string(raw))
}

// schemaSupportsCompression: input ArtifactInput has fileCompression of type UploadCompression and
// enum UploadCompression has GZIP.
func schemaSupportsCompression(sdl string) bool {
	doc, err := parser.ParseSchema(&ast.Source{Name: "schema", Input: sdl})
	if err != nil {
		return false
	}
	defs := append(append(ast.DefinitionList{}, doc.Definitions...), doc.Extensions...)
	field, gzipValue := false, false
	for _, d := range defs {
		switch {
		case d.Kind == ast.InputObject && d.Name == artifactInputType:
			if f := d.Fields.ForName(fileCompressionField); f != nil && f.Type != nil &&
				f.Type.Elem == nil && f.Type.NamedType == uploadCompressionEnum {
				field = true
			}
		case d.Kind == ast.Enum && d.Name == uploadCompressionEnum:
			if d.EnumValues.ForName(fileCompressionGzip) != nil {
				gzipValue = true
			}
		}
	}
	return field && gzipValue
}

// uploadFile is the plan for one file part.
type uploadFile struct {
	FilePart
	outcome   UploadOutcome
	holder    map[string]any // the object of the variables that holds the file, when found
	start     int64          // the content's position before anything was read; -1 when not seekable
	original  int64          // the file's size, when known before sending
	packed    []byte         // the gzip stream, for UploadSentGzip, until it is written into the body
	sentBytes int64          // the bytes of the part
}

// uploadPlan decides how each file goes and builds the operations part.
type uploadPlan struct {
	ops    []byte
	files  []*uploadFile
	marked bool
}

// planUpload decides each file's outcome, compresses what goes compressed and builds the operations
// part. Without a compressed file the operations are exactly what they always were.
func (c *Client) planUpload(ctx context.Context, opName, query string, variables any, files []FilePart) (*uploadPlan, error) {
	ops, err := json.Marshal(map[string]any{"operationName": opName, "query": query, "variables": variables})
	if err != nil {
		return nil, err
	}
	p := &uploadPlan{ops: ops}
	for _, f := range files {
		p.files = append(p.files, &uploadFile{FilePart: f, start: -1, original: -1})
	}
	if c.upload.mode == uploadCompressionOff {
		for _, f := range p.files {
			f.outcome = UploadRawSwitchedOff
		}
		return p, nil
	}
	tree, err := decodeVariables(variables)
	if err != nil {
		return nil, err
	}
	var candidates []*uploadFile
	for _, f := range p.files {
		if !candidateBeforeServer(f, tree) {
			continue
		}
		candidates = append(candidates, f)
	}
	markSharedHolders(p.files)
	candidates = keepCandidates(candidates)
	if len(candidates) == 0 {
		return p, nil
	}
	if !c.serverSupports(ctx) {
		for _, f := range candidates {
			f.outcome = UploadRawServer
		}
		return p, nil
	}
	for _, f := range candidates {
		if err := f.compress(); err != nil {
			return nil, err
		}
		if f.outcome == UploadSentGzip {
			f.holder[fileCompressionField] = fileCompressionGzip
			p.marked = true
		}
	}
	if !p.marked {
		return p, nil
	}
	if p.ops, err = json.Marshal(map[string]any{"operationName": opName, "query": query, "variables": tree}); err != nil {
		return nil, err
	}
	return p, nil
}

// decodeVariables is the variables as generic JSON, numbers kept as written.
func decodeVariables(variables any) (any, error) {
	raw, err := json.Marshal(variables)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var tree any
	if err := dec.Decode(&tree); err != nil {
		return nil, err
	}
	return tree, nil
}

// candidateBeforeServer applies the rules that need no server, in their order, and records the
// first that sends the file raw. It returns whether the file is still a candidate.
func candidateBeforeServer(f *uploadFile, tree any) bool {
	f.holder = holderOf(tree, f.VariablePath)
	if f.holder == nil {
		f.outcome = UploadRawNotArtifactFile
		return false
	}
	if !compressedFormat(f.Filename) {
		f.outcome = UploadRawFormat
		return false
	}
	rs, ok := f.Content.(io.ReadSeeker)
	if !ok {
		f.outcome = UploadRawNotSeekable
		return false
	}
	start, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		f.outcome = UploadRawNotSeekable
		return false
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = rs.Seek(start, io.SeekStart)
	}
	if err != nil {
		f.outcome = UploadRawNotSeekable
		return false
	}
	f.start, f.original = start, end-start
	if f.original < UploadCompressionThreshold {
		f.outcome = UploadRawBelowThreshold
		return false
	}
	return true
}

// markSharedHolders sends raw every file whose object another file of the request is bound to: the
// marker describes an object, so it must not stand beside a second, raw file.
func markSharedHolders(files []*uploadFile) {
	for i, f := range files {
		if f.holder == nil {
			continue
		}
		for j, g := range files {
			if i != j && g.holder != nil && sameObject(f.holder, g.holder) {
				f.outcome = UploadRawNotArtifactFile
			}
		}
	}
}

func sameObject(a, b map[string]any) bool {
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// keepCandidates drops the candidates a later rule sent raw.
func keepCandidates(candidates []*uploadFile) []*uploadFile {
	kept := candidates[:0]
	for _, f := range candidates {
		if f.outcome == "" {
			kept = append(kept, f)
		}
	}
	return kept
}

// holderOf walks a path of the multipart request specification ("variables.a.0.file") and returns
// the object that holds the last segment, when the path ends in .file and the object exists.
func holderOf(tree any, variablePath string) map[string]any {
	segs := strings.Split(variablePath, ".")
	if len(segs) < 2 || segs[0] != "variables" || segs[len(segs)-1] != fileVariableField {
		return nil
	}
	node := tree
	for _, s := range segs[1 : len(segs)-1] {
		switch n := node.(type) {
		case map[string]any:
			node = n[s]
		case []any:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(n) {
				return nil
			}
			node = n[i]
		default:
			return nil
		}
	}
	holder, _ := node.(map[string]any)
	return holder
}

// compressedFormat: the last extension of the name, without case, is one of the listed text formats.
func compressedFormat(filename string) bool {
	ext := strings.ToLower(strings.TrimPrefix(path.Ext(filename), "."))
	if ext == "" {
		return false
	}
	i := sort.SearchStrings(compressedExtensions, ext)
	return i < len(compressedExtensions) && compressedExtensions[i] == ext
}

// errNotSmaller ends a compression attempt whose output reached the original size.
var errNotSmaller = errors.New("rearm: compressed file is not smaller")

// cappedBuffer collects output and refuses to grow to limit bytes or more.
type cappedBuffer struct {
	buf   []byte
	limit int64
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	need := int64(len(b.buf)) + int64(len(p))
	if need >= b.limit {
		return 0, errNotSmaller
	}
	if need > int64(cap(b.buf)) {
		grown := max(need, min(2*int64(cap(b.buf)), b.limit-1))
		nb := make([]byte, len(b.buf), grown)
		copy(nb, b.buf)
		b.buf = nb
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// gzipWithin packs content as one gzip member (default level, no name, zero time) and gives up
// with errNotSmaller as soon as the output reaches limit bytes.
func gzipWithin(content io.Reader, limit int64) (*cappedBuffer, error) {
	out := &cappedBuffer{limit: limit}
	zw := gzip.NewWriter(out)
	if _, err := io.Copy(zw, content); err != nil {
		return out, err
	}
	return out, zw.Close()
}

// compress tries the file; not smaller rewinds the content and sends it raw.
func (f *uploadFile) compress() error {
	out, err := gzipWithin(f.Content, f.original)
	if errors.Is(err, errNotSmaller) {
		f.outcome = UploadRawNotSmaller
		_, err = f.Content.(io.Seeker).Seek(f.start, io.SeekStart)
		return err
	}
	if err != nil {
		return err
	}
	f.outcome = UploadSentGzip
	f.packed, f.sentBytes = out.buf, int64(len(out.buf))
	return nil
}

// rewind puts every file back where it started, for a raw resend; false when one cannot be.
func (p *uploadPlan) rewind() bool {
	for _, f := range p.files {
		if f.start < 0 {
			return false
		}
		if _, err := f.Content.(io.Seeker).Seek(f.start, io.SeekStart); err != nil {
			return false
		}
	}
	return true
}

// recordStarts notes where each seekable file starts before any raw file is read, so a marked
// request can be built again raw.
func (p *uploadPlan) recordStarts() {
	for _, f := range p.files {
		if f.start >= 0 {
			continue
		}
		if s, ok := f.Content.(io.Seeker); ok {
			if pos, err := s.Seek(0, io.SeekCurrent); err == nil {
				f.start = pos
			}
		}
	}
}

// report is the plan as the observer sees it, after the body was built.
func (p *uploadPlan) report() UploadReport {
	r := UploadReport{Files: make([]UploadedFile, 0, len(p.files))}
	for _, f := range p.files {
		r.Files = append(r.Files, UploadedFile{Filename: f.Filename, OriginalBytes: f.original, SentBytes: f.sentBytes, Outcome: f.outcome})
	}
	return r
}

// refusesMarker reads an answer as a server without the field: no data, and only validation errors
// that name the field.
func refusesMarker(data json.RawMessage, err error) bool {
	var gqlErrs GraphQLErrors
	if !errors.As(err, &gqlErrs) || len(gqlErrs) == 0 {
		return false
	}
	if d := bytes.TrimSpace(data); len(d) > 0 && !bytes.Equal(d, []byte("null")) {
		return false
	}
	for _, e := range gqlErrs {
		if e.Classification() != ClassificationValidationError || !strings.Contains(e.Message, fileCompressionField) {
			return false
		}
	}
	return true
}
