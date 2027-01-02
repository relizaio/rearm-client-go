package rearm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
)

// FilePart is one file of a multipart GraphQL request (github.com/jaydenseric/graphql-multipart-request-spec):
// the bytes land in the variable at VariablePath, e.g. "variables.releaseInputProg.artifacts.0.file".
type FilePart struct {
	Filename     string
	Content      io.Reader
	VariablePath string
}

// UploadMultipart sends an operation whose variables carry files. Returns the raw `data` member like Raw.
//
// A text file of at least UploadCompressionThreshold bytes, bound to the `file` of an object of the
// variables and given as an io.ReadSeeker, goes as one gzip stream with "fileCompression":"GZIP" in
// that object when the server supports it and the stream is smaller (see WithoutUploadCompression
// and WithUploadObserver). If a server refuses the marker as an unknown field, the request is sent
// once more with every file as it is.
func UploadMultipart(ctx context.Context, c *Client, opName, query string, variables any, files []FilePart) (json.RawMessage, error) {
	ctx = c.beginCall(ctx, false) // one call for both of its sends
	p, err := c.planUpload(ctx, opName, query, variables, files)
	if err != nil {
		return nil, err
	}
	data, err := c.sendUpload(ctx, p)
	if !p.marked || !refusesMarker(data, err) {
		return data, err
	}
	// a server without the field (an older pod behind a newer schema): nothing executed, send raw
	c.upload.markUnsupported()
	if !p.rewind() {
		return data, err
	}
	if p, err = c.planUpload(ctx, opName, query, variables, files); err != nil {
		return nil, err
	}
	return c.sendUpload(ctx, p)
}

// sendUpload builds the multipart body of a plan, reports it and sends it.
func (c *Client) sendUpload(ctx context.Context, p *uploadPlan) (json.RawMessage, error) {
	if p.marked {
		p.recordStarts()
	}
	fileMap := map[string][]string{}
	for i, f := range p.files {
		fileMap[fmt.Sprint(i)] = []string{f.VariablePath}
	}
	mapJSON, _ := json.Marshal(fileMap)
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if err := w.WriteField("operations", string(p.ops)); err != nil {
		return nil, err
	}
	if err := w.WriteField("map", string(mapJSON)); err != nil {
		return nil, err
	}
	for i, f := range p.files {
		part, err := w.CreateFormFile(fmt.Sprint(i), f.Filename)
		if err != nil {
			return nil, err
		}
		if f.outcome == UploadSentGzip {
			_, err = part.Write(f.packed)
			f.packed = nil // the body holds it now
			if err != nil {
				return nil, err
			}
			continue
		}
		n, err := io.Copy(part, f.Content)
		if err != nil {
			return nil, err
		}
		f.original, f.sentBytes = n, n
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if obs := c.upload.observer; obs != nil {
		obs(p.report())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	// the CSRF-prevention preflight header the multipart handler requires
	req.Header.Set("Apollo-Require-Preflight", "true")
	return c.exchange(req)
}
