package main

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type rangeTransport func(*http.Request) (*http.Response, error)

func (f rangeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

const rangeURL = "https://files.example/download.bin?signature=secret"

func rangeResponse(req *http.Request) *http.Response {
	body, bounds := "a", "bytes 0-0/3"
	if req.Header.Get("Range") == "bytes=1-2" {
		body, bounds = "bc", "bytes 1-2/3"
	}
	h := make(http.Header)
	h.Set("Content-Range", bounds)
	h.Set("ETag", `"v1"`)
	return &http.Response{
		Request: req, StatusCode: 206, Header: h, ContentLength: int64(len(body)),
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func TestRangeDownload(t *testing.T) {
	const modified = "Mon, 02 Jan 2006 15:04:05 GMT"
	for _, byDate := range []bool{false, true} {
		client := &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
			r := rangeResponse(req)
			if req.Header.Get("Accept-Encoding") != "identity" {
				t.Fatal("missing identity encoding")
			}
			r.Header.Set("Content-Disposition", "attachment; filename*=utf-8''..%5Cdir%2Ffi%0Ale.txt")
			condition, expected := "If-Match", `"v1"`
			if byDate {
				r.Header.Del("ETag")
				r.Header.Set("Last-Modified", modified)
				r.Header.Set("Date", "Mon, 02 Jan 2006 15:05:05 GMT")
				condition, expected = "If-Unmodified-Since", modified
			}
			if req.Header.Get("Range") != "bytes=0-0" && req.Header.Get(condition) != expected {
				t.Fatalf("incorrect %s", condition)
			}
			return r, nil
		})}
		f, err := probe(t.Context(), client, rangeURL)
		if err != nil || f.size != 3 || f.name != "file.txt" {
			t.Fatalf("probe got size %d, name %q, error %v", f.size, f.name, err)
		}
		var dst strings.Builder
		if err := f.fetch(t.Context(), client, 1, 2, &dst); err != nil || dst.String() != "bc" {
			t.Fatalf("download got %q, error %v", dst.String(), err)
		}
	}
}

func TestRejectInvalidProbe(t *testing.T) {
	for name, change := range map[string]func(*http.Response){
		"ignored range":     func(r *http.Response) { r.StatusCode = 200 },
		"no validator":      func(r *http.Response) { r.Header.Del("ETag") },
		"weak validator":    func(r *http.Response) { r.Header.Set("ETag", `W/"v1"`) },
		"invalid validator": func(r *http.Response) { r.Header.Set("ETag", `"a", "b"`) },
		"bad range":         func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-0/3oops") },
		"single byte":       func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-0/1") },
		"web page":          func(r *http.Response) { r.Header.Set("Content-Type", "Text/HTML; charset=utf-8") },
		"oversized total":   func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-0/9223372036854775808") },
		"recent modification": func(r *http.Response) {
			r.Header.Del("ETag")
			r.Header.Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			r.Header.Set("Date", "Mon, 02 Jan 2006 15:05:04 GMT")
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
				r := rangeResponse(req)
				change(r)
				return r, nil
			})}
			if _, err := probe(t.Context(), client, rangeURL); err == nil {
				t.Fatal("accepted invalid probe")
			}
		})
	}
}

func TestRejectInvalidChunk(t *testing.T) {
	for name, change := range map[string]func(*http.Response){
		"ignored range":  func(r *http.Response) { r.StatusCode = 200 },
		"different ETag": func(r *http.Response) { r.Header.Set("ETag", `"v2"`) },
		"different size": func(r *http.Response) { r.Header.Set("Content-Range", "bytes 1-2/4") },
		"different URL":  func(r *http.Response) { r.Request.URL.RawQuery = "signature=changed" },
		"encoded":        func(r *http.Response) { r.Header.Set("Content-Encoding", "gzip") },
		"wrong offset":   func(r *http.Response) { r.Header.Set("Content-Range", "bytes 0-1/3") },
		"wrong length":   func(r *http.Response) { r.ContentLength++ },
		"short response": func(r *http.Response) { r.Body = io.NopCloser(strings.NewReader("b")) },
		"long response": func(r *http.Response) {
			r.ContentLength = -1
			r.Body = io.NopCloser(strings.NewReader("bcd"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: rangeTransport(func(req *http.Request) (*http.Response, error) {
				r := rangeResponse(req)
				if req.Header.Get("Range") == "bytes=1-2" {
					change(r)
				}
				return r, nil
			})}
			f, err := probe(t.Context(), client, rangeURL)
			if err != nil || f.name != "download.bin" {
				t.Fatalf("unexpected probe result %q, %v", f.name, err)
			}
			var dst strings.Builder
			err = f.fetch(t.Context(), client, 1, 2, &dst)
			if err == nil || dst.Len() > 2 {
				t.Fatal("accepted invalid chunk or wrote past its end")
			}
			if name == "short response" && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("short transfer error %v", err)
			}
		})
	}
}

func TestRangeErrorHidesSignedURL(t *testing.T) {
	client := &http.Client{Transport: rangeTransport(func(*http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})}
	_, err := probe(t.Context(), client, rangeURL)
	if !errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "secret") {
		t.Fatal("request error lost cause or exposed signed URL")
	}
}
