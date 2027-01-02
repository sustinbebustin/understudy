package s3_test

import (
	"bytes"
	"encoding/xml"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sustinbebustin/understudy/internal/api/s3api"
	"github.com/sustinbebustin/understudy/internal/kernel/kerneltest"
)

// TestUnroutedObjectMethodOverHTTP: a request to an object that no S3 route
// matches answers 405 MethodNotAllowed naming the method and the OBJECT
// resource, with Allow listing the methods an object takes, rather than
// reaching an operation or the edge's unknown-operation answer.
func TestUnroutedObjectMethodOverHTTP(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		t := k.T
		e := newObjectEdge(k)
		if rec := e.send(http.MethodPut, "/edge", strings.NewReader(""), 0, nil); rec.Code != http.StatusOK {
			t.Fatalf("CreateBucket = %d %s", rec.Code, rec.Body)
		}
		const complete = `<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Part><PartNumber>1</PartNumber><ETag>"x"</ETag></Part></CompleteMultipartUpload>`
		xmlBody := http.Header{"Content-Type": {"application/xml"}}
		for _, tc := range []struct {
			name, method string
		}{
			// AWS-recorded: a POST naming none of uploadId, uploads, restore
			// or select (testdata/parity/s3/R12/14-post-without-upload-id.json).
			{"POST without uploadId", http.MethodPost},
			// inferred: another method no object route takes answers in the
			// same form, naming that method.
			{"PATCH", http.MethodPatch},
		} {
			rec := e.send(tc.method, "/edge/r", strings.NewReader(complete), int64(len(complete)), xmlBody)
			var doc struct {
				XMLName      xml.Name `xml:"Error"`
				Code         string   `xml:"Code"`
				Message      string   `xml:"Message"`
				Method       string   `xml:"Method"`
				ResourceType string   `xml:"ResourceType"`
			}
			if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("%s: body %q does not parse as <Error>: %v", tc.name, rec.Body, err)
			}
			if rec.Code != http.StatusMethodNotAllowed || doc.Code != "MethodNotAllowed" ||
				doc.Message != "The specified method is not allowed against this resource." ||
				doc.Method != tc.method || doc.ResourceType != "OBJECT" {
				t.Fatalf("%s: = %d %s, want 405 MethodNotAllowed %q with Method %s and ResourceType OBJECT",
					tc.name, rec.Code, rec.Body, "The specified method is not allowed against this resource.", tc.method)
			}
			if got := rec.Header().Get("Allow"); got != "HEAD, DELETE, GET, PUT" {
				t.Fatalf("%s: Allow = %q, want %q", tc.name, got, "HEAD, DELETE, GET, PUT")
			}
		}

		// With uploadId the POST is still CompleteMultipartUpload, which
		// answers NoSuchUpload for an upload that does not exist.
		rec := e.send(http.MethodPost, "/edge/r?uploadId=missing", strings.NewReader(complete), int64(len(complete)), xmlBody)
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "<Code>NoSuchUpload</Code>") {
			t.Fatalf("CompleteMultipartUpload of a missing upload = %d %s, want 404 NoSuchUpload", rec.Code, rec.Body)
		}
	}, kerneltest.Services(s3api.Service()))
}

// TestFormUploadIsNotImplemented: a browser form upload, a
// multipart/form-data POST to a bucket, answers 501 NotImplemented in S3's
// error envelope naming POST Object, stores nothing, is journaled as
// s3.PostObject and is warned about once (s3.md Implications 16, ADR 0003).
// AWS stores the object
// (https://docs.aws.amazon.com/AmazonS3/latest/developerguide/RESTObjectPOST.html);
// the 501 is understudy's refusal, under the code and status S3 has for what
// it does not implement
// (https://docs.aws.amazon.com/AmazonS3/latest/developerguide/ErrorResponses.html).
// Any other request no S3 route matches keeps its answer.
func TestFormUploadIsNotImplemented(t *testing.T) {
	kerneltest.Run(t, func(k *kerneltest.K) {
		t := k.T
		var logged bytes.Buffer
		e := newLoggedObjectEdge(k, slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn})))
		if rec := e.send(http.MethodPut, "/form", strings.NewReader(""), 0, nil); rec.Code != http.StatusOK {
			t.Fatalf("CreateBucket = %d %s", rec.Code, rec.Body)
		}
		const upload = "--b\r\nContent-Disposition: form-data; name=\"key\"\r\n\r\nk\r\n" +
			"--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\nsomething body\r\n--b--\r\n"
		// A form carries its credentials in its fields, so the request
		// itself is unsigned.
		post := func(method, url, contentType string) (int, http.Header, xmlError) {
			r := httptest.NewRequestWithContext(k.Context(), method, url, strings.NewReader(upload))
			r.Header.Set("Content-Type", contentType)
			rec := httptest.NewRecorder()
			e.front.ServeHTTP(rec, r)
			var doc xmlError
			if err := xml.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatalf("%s %s: body %q does not parse as <Error>: %v", method, url, rec.Body, err)
			}
			return rec.Code, rec.Header(), doc
		}

		const form = "multipart/form-data; boundary=b"
		for _, tc := range []struct{ name, url, contentType string }{
			{"path-style", "http://" + s3Host + "/form", form},
			{"path-style with a trailing slash", "http://" + s3Host + "/form/", form},
			{"virtual-hosted", "http://form." + s3Host + "/", form},
			{"media type in another case", "http://" + s3Host + "/form", "Multipart/Form-Data; boundary=b"},
		} {
			status, header, doc := post(http.MethodPost, tc.url, tc.contentType)
			if status != http.StatusNotImplemented || doc.Code != "NotImplemented" || !strings.Contains(doc.Message, "POST Object") {
				t.Errorf("%s: = %d %+v, want 501 NotImplemented with a message naming POST Object", tc.name, status, doc)
			}
			// The envelope of an S3 error (testdata/parity/s3/R12/14-post-without-upload-id.json).
			if header.Get("Content-Type") != "application/xml" || doc.RequestID == "" || doc.RequestID != header.Get("X-Amz-Request-Id") || doc.HostID == "" {
				t.Errorf("%s: Content-Type %q, x-amz-request-id %q, body %+v; want S3's XML error envelope",
					tc.name, header.Get("Content-Type"), header.Get("X-Amz-Request-Id"), doc)
			}
			journaled(k, "PostObject", doc.RequestID)
		}
		if rec := e.send(http.MethodGet, "/form", strings.NewReader(""), 0, nil); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "<Contents>") {
			t.Errorf("ListObjects = %d %s, want an empty bucket", rec.Code, rec.Body)
		}
		const want = `"msg":"a client called an operation understudy does not implement","operation":"s3.PostObject"`
		if got := logged.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, want) {
			t.Errorf("warnings = %q, want one line with %s", got, want)
		}

		for _, tc := range []struct {
			name, method, url, contentType string
			status                         int
			code                           string
		}{
			{"a form POST to the service", http.MethodPost, "http://" + s3Host + "/", form, http.StatusBadRequest, "UnknownOperationException"},
			{"another body to a bucket", http.MethodPost, "http://" + s3Host + "/form", "application/xml", http.StatusBadRequest, "UnknownOperationException"},
			{"another multipart type to a bucket", http.MethodPost, "http://" + s3Host + "/form", "multipart/mixed; boundary=b", http.StatusBadRequest, "UnknownOperationException"},
			{"another method on a bucket", http.MethodPatch, "http://" + s3Host + "/form", form, http.StatusBadRequest, "UnknownOperationException"},
			{"a form POST to an object", http.MethodPost, "http://" + s3Host + "/form/k", form, http.StatusMethodNotAllowed, "MethodNotAllowed"},
		} {
			if status, _, doc := post(tc.method, tc.url, tc.contentType); status != tc.status || doc.Code != tc.code {
				t.Errorf("%s: = %d %+v, want %d %s", tc.name, status, doc, tc.status, tc.code)
			}
		}
	}, kerneltest.Services(s3api.Service()))
}

// xmlError is an S3 error body.
type xmlError struct {
	XMLName   xml.Name `xml:"Error"`
	Code      string   `xml:"Code"`
	Message   string   `xml:"Message"`
	RequestID string   `xml:"RequestId"`
	HostID    string   `xml:"HostId"`
}
