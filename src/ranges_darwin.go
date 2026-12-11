package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

type remoteFile struct {
	url, name      string
	size           int64
	etag, modified string
}

// net/http errors can include signed URLs. Keep the cause for retry decisions.
type transferError struct {
	message string
	cause   error
}

func (e transferError) Error() string { return e.message }
func (e transferError) Unwrap() error { return e.cause }

func probe(ctx context.Context, client *http.Client, url string) (remoteFile, error) {
	return remoteFile{url: url}.readRange(ctx, client, 0, 0, io.Discard)
}

func (f remoteFile) fetch(ctx context.Context, client *http.Client, start, end int64, dst io.Writer) error {
	if start < 0 || end < start || end >= f.size {
		return errors.New("invalid download range")
	}
	_, err := f.readRange(ctx, client, start, end, dst)
	return err
}

func (f remoteFile) readRange(ctx context.Context, client *http.Client, start, end int64, dst io.Writer) (remoteFile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.url, nil)
	if err != nil {
		return remoteFile{}, errors.New("invalid download URL")
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req.Header.Set("Accept-Encoding", "identity")
	if f.etag != "" {
		req.Header.Set("If-Match", f.etag)
	} else if f.modified != "" {
		req.Header.Set("If-Unmodified-Since", f.modified)
	}
	resp, err := client.Do(req)
	if err != nil {
		return remoteFile{}, transferError{"could not request the download range", err}
	}
	defer resp.Body.Close()
	if resp.Header.Get("Cf-Mitigated") == "challenge" {
		return remoteFile{}, errors.New("the site requires browser verification")
	}
	if resp.StatusCode != http.StatusPartialContent {
		return remoteFile{}, fmt.Errorf("server returned HTTP %d for a byte range (expected 206)", resp.StatusCode)
	}
	contentType, _, _ := strings.Cut(resp.Header.Get("Content-Type"), ";")
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "text/html", "application/xhtml+xml":
		return remoteFile{}, errors.New("server returned a web page. Use a direct file URL")
	case "multipart/byteranges":
		return remoteFile{}, errors.New("server returned multiple ranges")
	}
	enc := resp.Header.Values("Content-Encoding")
	if resp.Uncompressed || len(enc) > 1 || len(enc) == 1 && !strings.EqualFold(enc[0], "identity") {
		return remoteFile{}, errors.New("server encoded the requested range")
	}
	size, err := rangeSize(resp.Header, start, end)
	if err != nil {
		return remoteFile{}, err
	}
	if size < 2 {
		return remoteFile{}, errors.New("download must contain at least two bytes")
	}
	etag, modified, err := rangeValidator(resp.Header)
	if err != nil {
		return remoteFile{}, err
	}
	if resp.Request == nil || resp.Request.URL == nil {
		return remoteFile{}, errors.New("missing download response URL")
	}
	finalURL := resp.Request.URL.String()
	if f.size == 0 {
		f = remoteFile{url: finalURL, size: size, etag: etag, modified: modified, name: downloadName(resp)}
	} else if f.size != size || f.url != finalURL || f.etag != etag || f.modified != modified {
		return remoteFile{}, errors.New("the download URL or file changed")
	}
	expected := end - start + 1
	if resp.ContentLength >= 0 && resp.ContentLength != expected {
		return remoteFile{}, errors.New("Content-Length does not match the requested range")
	}
	n, err := io.Copy(dst, io.LimitReader(resp.Body, expected))
	if err != nil {
		return remoteFile{}, transferError{"range transfer interrupted", err}
	}
	if n != expected {
		return remoteFile{}, io.ErrUnexpectedEOF
	}
	// Chunked responses have no declared length. Never write excess bytes.
	var extra [1]byte
	if _, err := io.ReadFull(resp.Body, extra[:]); err != io.EOF {
		if err != nil {
			return remoteFile{}, transferError{"range transfer interrupted", err}
		}
		return remoteFile{}, errors.New("response exceeds the requested range")
	}
	return f, nil
}

var byteRange = regexp.MustCompile(`^(?i:bytes) ([0-9]+)-([0-9]+)/([0-9]+)$`)

func rangeSize(h http.Header, start, end int64) (int64, error) {
	m := byteRange.FindStringSubmatch(h.Get("Content-Range"))
	if m == nil || len(h.Values("Content-Range")) != 1 {
		return 0, errors.New("missing or malformed Content-Range")
	}
	first, err1 := strconv.ParseInt(m[1], 10, 64)
	last, err2 := strconv.ParseInt(m[2], 10, 64)
	total, err3 := strconv.ParseInt(m[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || first != start || last != end || total <= last {
		return 0, errors.New("invalid Content-Range bounds")
	}
	return total, nil
}

func rangeValidator(h http.Header) (etag, modified string, err error) {
	if tags := h.Values("ETag"); len(tags) > 0 {
		if len(tags) != 1 || !strongETag(tags[0]) {
			return "", "", errors.New("server supplied a weak or invalid ETag")
		}
		return tags[0], "", nil
	}
	// RFC 9110 §8.8.2.2. With unknown server clock synchronization, allow
	// a full minute of separation between modification and response.
	modified = h.Get("Last-Modified")
	last, e1 := http.ParseTime(modified)
	date, e2 := http.ParseTime(h.Get("Date"))
	if len(h.Values("Last-Modified")) != 1 || len(h.Values("Date")) != 1 ||
		e1 != nil || e2 != nil || date.Sub(last) < time.Minute {
		return "", "", errors.New("server needs a strong ETag or a Last-Modified time at least one minute before Date")
	}
	return "", modified, nil
}

func strongETag(tag string) bool {
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return false
	}
	for i := 1; i < len(tag)-1; i++ {
		if tag[i] < 0x21 || tag[i] == '"' || tag[i] == 0x7f {
			return false
		}
	}
	return true
}

func downloadName(resp *http.Response) string {
	_, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Disposition"))
	for _, name := range []string{params["filename"], resp.Request.URL.Path} {
		name = name[strings.LastIndexAny(name, `/\`)+1:]
		name = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == ':' {
				return -1
			}
			return r
		}, name)
		name = strings.TrimFunc(name, func(r rune) bool { return r == '.' || unicode.IsSpace(r) })
		if len(name) > 0 && len(name) <= 255 {
			return name
		}
	}
	return "download"
}
