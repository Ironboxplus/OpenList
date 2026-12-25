package s3

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMultipartInitXMLRewritesRootElement(t *testing.T) {
	fake := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<InitiateMultipartUpload><Bucket>demo</Bucket><Key>a.bin</Key><UploadId>u-123</UploadId></InitiateMultipartUpload>`))
	})
	h := multipartInitXML(fake)

	req := httptest.NewRequest(http.MethodPost, "/demo/a.bin?uploads=", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var out struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Bucket   string
		Key      string
		UploadId string
	}
	if err := xml.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("xml unmarshal failed: %v (body=%s)", err, rec.Body.String())
	}
	if out.Bucket != "demo" || out.Key != "a.bin" || out.UploadId != "u-123" {
		t.Fatalf("unexpected parsed result: %+v", out)
	}
}

func TestMultipartInitXMLLeavesErrorResponsesUntouched(t *testing.T) {
	fake := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	})
	h := multipartInitXML(fake)

	req := httptest.NewRequest(http.MethodPost, "/missing/a.bin?uploads=", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if got := rec.Body.String(); got != `<Error><Code>NoSuchBucket</Code></Error>` {
		t.Fatalf("unexpected error body: %s", got)
	}
}
