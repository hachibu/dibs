// Package s3test is a tiny in-memory S3 for tests and local demos. It serves
// only what dibs uses: path-style GET/PUT/DELETE of objects with the
// conditional headers (If-None-Match: *, If-Match), ListObjectsV2, and
// CreateBucket. It is not a general S3 emulator.
package s3test

import (
	"bufio"
	"bytes"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5s
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

type object struct {
	body []byte
	etag string
}

// Server holds every object in memory, keyed by "bucket/key".
type Server struct {
	mu     sync.Mutex
	objs   map[string]object
	ops    map[string]int
	reqs   map[string]int
	unique bool // UniqueETags
	writes int
}

// New returns an empty in-memory S3 handler.
func New() *Server {
	return &Server{objs: map[string]object{}, ops: map[string]int{}, reqs: map[string]int{}}
}

// Ops reports how many requests of each method were served.
func (s *Server) Ops() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]int, len(s.ops))
	maps.Copy(out, s.ops)

	return out
}

// Requests reports requests served since the last ResetRequests, keyed by
// "GET", "PUT", "DELETE" and "LIST". A PUT or DELETE carrying If-None-Match or
// If-Match is counted under "PUT-conditional" or "DELETE-conditional" instead.
func (s *Server) Requests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]int, len(s.reqs))
	maps.Copy(out, s.reqs)

	return out
}

// ResetRequests zeroes the Requests counters.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()

	clear(s.reqs)
}

// UniqueETags makes every write's ETag new, even for a body written before. Real S3,
// like this fake by default, makes the ETag the body's MD5, so writing a body again
// brings its old ETag back. Call it before serving.
func (s *Server) UniqueETags() *Server {
	s.unique = true
	return s
}

// Object returns the body and ETag of the object at key in bucket, and whether it exists,
// without counting a request.
func (s *Server) Object(bucket, key string) ([]byte, string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	o, ok := s.objs[bucket+"/"+key]

	return o.body, o.etag, ok
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")

	s.mu.Lock()
	defer s.mu.Unlock()

	s.ops[r.Method]++
	s.countRequest(r, key)

	switch {
	case key == "" && r.Method == http.MethodPut:
		w.WriteHeader(http.StatusOK) // CreateBucket
	case key == "" && r.Method == http.MethodGet:
		s.list(w, bucket, r.URL.Query().Get("prefix"))
	case r.Method == http.MethodGet || r.Method == http.MethodHead:
		s.get(w, r, bucket+"/"+key)
	case r.Method == http.MethodPut:
		s.put(w, r, bucket+"/"+key)
	case r.Method == http.MethodDelete:
		s.del(w, r, bucket+"/"+key)
	default:
		fail(w, http.StatusNotImplemented, "NotImplemented")
	}
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>%s</Message></Error>", code, code)
}

// countRequest classifies r for Requests. Callers hold s.mu.
func (s *Server) countRequest(r *http.Request, key string) {
	name := r.Method

	switch {
	case key == "" && r.Method == http.MethodGet:
		name = "LIST"
	case r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Match") != "":
		if r.Method == http.MethodPut || r.Method == http.MethodDelete {
			name += "-conditional"
		}
	}

	s.reqs[name]++
}

func (s *Server) get(w http.ResponseWriter, r *http.Request, k string) {
	o, ok := s.objs[k]
	if !ok {
		fail(w, http.StatusNotFound, "NoSuchKey")
		return
	}

	w.Header().Set("ETag", o.etag)
	w.Header().
		Set("X-Amz-Checksum-Crc32", crc(o.body))
		// the SDK validates it, and logs if it's missing
	w.Header().Set("Content-Length", strconv.Itoa(len(o.body)))

	if r.Method == http.MethodGet {
		_, _ = w.Write(o.body)
	}
}

func (s *Server) del(w http.ResponseWriter, r *http.Request, k string) {
	o, ok := s.objs[k]

	switch m := r.Header.Get("If-Match"); {
	case m != "" && !ok:
		fail(w, http.StatusNotFound, "NoSuchKey")
		return
	case m != "" && m != o.etag:
		fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}

	delete(s.objs, k)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) put(w http.ResponseWriter, r *http.Request, k string) {
	body, err := readBody(r)
	if err != nil {
		fail(w, http.StatusBadRequest, "IncompleteBody")
		return
	}

	cur, exists := s.objs[k]

	if r.Header.Get("If-None-Match") == "*" && exists {
		fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
		return
	}

	if m := r.Header.Get("If-Match"); m != "" {
		if !exists {
			fail(w, http.StatusNotFound, "NoSuchKey")
			return
		}

		if m != cur.etag {
			fail(w, http.StatusPreconditionFailed, "PreconditionFailed")
			return
		}
	}

	sum := md5.Sum(body) //nolint:gosec // S3 ETags are MD5s

	if s.unique {
		s.writes++
		sum = md5.Sum(fmt.Appendf(body, "\x00%d", s.writes)) //nolint:gosec // as above
	}

	o := object{body: body, etag: `"` + hex.EncodeToString(sum[:]) + `"`}
	s.objs[k] = o
	w.Header().Set("ETag", o.etag)
	w.WriteHeader(http.StatusOK)
}

func crc(b []byte) string {
	var sum [4]byte

	binary.BigEndian.PutUint32(sum[:], crc32.ChecksumIEEE(b))

	return base64.StdEncoding.EncodeToString(sum[:])
}

// readBody undoes aws-chunked encoding, which the SDK uses for trailing checksums.
func readBody(r *http.Request) ([]byte, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil || !strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") {
		return raw, err
	}

	var (
		out bytes.Buffer
		br  = bufio.NewReader(bytes.NewReader(raw))
	)

	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}

		size, err := strconv.ParseInt(strings.TrimSpace(strings.SplitN(line, ";", 2)[0]), 16, 64)
		if err != nil {
			return nil, err
		}

		if size == 0 {
			return out.Bytes(), nil
		}

		if _, err := io.CopyN(&out, br, size); err != nil {
			return nil, err
		}

		if _, err := br.ReadString('\n'); err != nil { // CRLF after the chunk
			return nil, err
		}
	}
}

func (s *Server) list(w http.ResponseWriter, bucket, prefix string) {
	type content struct {
		Key  string `xml:"Key"`
		ETag string `xml:"ETag"`
		Size int    `xml:"Size"`
	}

	type result struct {
		XMLName     xml.Name  `xml:"ListBucketResult"`
		Name        string    `xml:"Name"`
		Prefix      string    `xml:"Prefix"`
		KeyCount    int       `xml:"KeyCount"`
		IsTruncated bool      `xml:"IsTruncated"`
		Contents    []content `xml:"Contents"`
	}

	res := result{Name: bucket, Prefix: prefix}

	for k, o := range s.objs {
		b, key, _ := strings.Cut(k, "/")
		if b == bucket && strings.HasPrefix(key, prefix) {
			res.Contents = append(res.Contents, content{key, o.etag, len(o.body)})
		}
	}

	sort.Slice(
		res.Contents,
		func(i, j int) bool { return res.Contents[i].Key < res.Contents[j].Key },
	)
	res.KeyCount = len(res.Contents)

	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}
