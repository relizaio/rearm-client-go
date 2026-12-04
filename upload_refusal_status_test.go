package rearm

import (
	"errors"
	"net/http"
	"testing"
)

// The refusals of a compressed upload reach the caller as data: StatusError carries the `message`
// and `code` of a JSON object body, and its text does not change (task TPF-283; design TPF-281
// architecture round 2, 3.7 and 3.9, test T-1478).

const (
	unpackedLimitBody = `{"message":"Request exceeds the upload limit after unpacking: the limit applies to the unpacked size of the files of one request","code":"UNPACKED_SIZE_LIMIT"}`
	invalidGzipBody   = `{"message":"A file sent with fileCompression GZIP is not one complete gzip stream","code":"INVALID_GZIP"}`
	misplacedBody     = `{"message":"fileCompression must be set in the variables of the request, in the same object as the uploaded file it describes, and a compressed file belongs to one object only","code":"MISPLACED_MARKER"}`
	notVerifiedBody   = `{"message":"A compressed upload needs a verified credential","code":"CALLER_NOT_VERIFIED"}`
	uploadLimitBody   = `{"message":"Request exceeds the upload limit"}`
)

// T-1478
func TestStatusErrorCarriesTheRefusalMessageAndCode(t *testing.T) {
	const htmlPage = "<html><head><title>413 Request Entity Too Large</title></head><body>nginx</body></html>"
	cases := []struct {
		name, contentType, body string
		status                  int
		message, code, text     string
	}{
		{"unpacked size limit", "application/json", unpackedLimitBody, http.StatusRequestEntityTooLarge,
			"Request exceeds the upload limit after unpacking: the limit applies to the unpacked size of the files of one request", "UNPACKED_SIZE_LIMIT",
			"rearm: request failed with status 413"},
		{"invalid gzip on 413", "application/json", invalidGzipBody, http.StatusRequestEntityTooLarge,
			"A file sent with fileCompression GZIP is not one complete gzip stream", "INVALID_GZIP", "rearm: request failed with status 413"},
		{"misplaced marker on 413", "application/json", misplacedBody, http.StatusRequestEntityTooLarge,
			"fileCompression must be set in the variables of the request, in the same object as the uploaded file it describes, and a compressed file belongs to one object only",
			"MISPLACED_MARKER", "rearm: request failed with status 413"},
		{"caller not verified on 413", "application/json", notVerifiedBody, http.StatusRequestEntityTooLarge,
			"A compressed upload needs a verified credential", "CALLER_NOT_VERIFIED", "rearm: request failed with status 413"},
		{"invalid gzip", "application/json", invalidGzipBody, http.StatusBadRequest,
			"A file sent with fileCompression GZIP is not one complete gzip stream", "INVALID_GZIP", "rearm: request failed with status 400"},
		{"misplaced marker", "application/json", misplacedBody, http.StatusBadRequest,
			"fileCompression must be set in the variables of the request, in the same object as the uploaded file it describes, and a compressed file belongs to one object only",
			"MISPLACED_MARKER", "rearm: request failed with status 400"},
		{"the upload limit", "application/json", uploadLimitBody, http.StatusRequestEntityTooLarge,
			"Request exceeds the upload limit", "", "rearm: request failed with status 413"},
		{"members that are not strings", "application/json", `{"message":7,"code":["X"]}`, http.StatusRequestEntityTooLarge,
			"", "", "rearm: request failed with status 413"},
		{"an HTML page", "text/html", htmlPage, http.StatusRequestEntityTooLarge,
			"", "", "rearm: request failed with status 413: " + htmlPage},
	}
	for _, k := range cases {
		t.Run(k.name, func(t *testing.T) {
			s := newStatusServer(t, k.status, k.contentType, k.body)
			err := uploadOneFile(s.client(t))
			var se *StatusError
			if !errors.As(err, &se) {
				t.Fatalf("expected a *StatusError, got %T %v", err, err)
			}
			if se.StatusCode != k.status || se.Message != k.message || se.Code != k.code {
				t.Fatalf("status %d, message %q, code %q; want %d, %q, %q", se.StatusCode, se.Message, se.Code, k.status, k.message, k.code)
			}
			if err.Error() != k.text {
				t.Fatalf("text %q, want %q", err.Error(), k.text)
			}
			assertSentSize(t, se, s)
		})
	}
}
