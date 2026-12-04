package objstore

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// AWS's published SigV4 example ("GET Object" in the S3 API reference,
// "Signature Calculations for the Authorization Header").
func TestSigV4KnownAnswer(t *testing.T) {
	ep, _ := url.Parse("https://s3.amazonaws.com")
	s := &S3{Endpoint: ep, Bucket: "examplebucket", Region: "us-east-1", Virtual: true,
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"}
	req, _ := http.NewRequest("GET", "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	req.Header.Set("Range", "bytes=0-9")
	s.sign(req, emptySHA256, time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC))
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, " +
		"Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("signature mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestLocal(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	l, err := NewLocal(filepath.Join(dir, "snaps"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "tmp")
	os.WriteFile(src, []byte("hello"), 0o600)
	if err := l.PutFile(ctx, "a.tar", src); err != nil {
		t.Fatal(err)
	}
	rc, err := l.Get(ctx, "a.tar")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "hello" {
		t.Fatalf("got %q", b)
	}
	if err := l.Delete(ctx, "a.tar"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Get(ctx, "a.tar"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if _, err := l.Get(ctx, "../etc/passwd"); err == nil {
		t.Fatal("path traversal accepted")
	}
}

// fakeS3 is an in-memory path-style S3 that checks requests are signed.
type fakeS3 struct {
	mu      sync.Mutex
	buckets map[string]bool
	objs    map[string][]byte
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=AK/") || r.Header.Get("X-Amz-Date") == "" {
		http.Error(w, "unsigned", 403)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/"), "/", 2)
	bucket := parts[0]
	if len(parts) == 1 {
		switch r.Method {
		case "HEAD":
			if !f.buckets[bucket] {
				w.WriteHeader(404)
			}
		case "PUT":
			f.buckets[bucket] = true
		}
		return
	}
	if !f.buckets[bucket] {
		http.Error(w, "NoSuchBucket", 404)
		return
	}
	key := r.URL.Path
	switch r.Method {
	case "PUT":
		if r.ContentLength < 0 {
			http.Error(w, "MissingContentLength", 411)
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.objs[key] = b
	case "GET":
		b, ok := f.objs[key]
		if !ok {
			http.Error(w, "NoSuchKey", 404)
			return
		}
		w.Write(b)
	case "DELETE":
		delete(f.objs, key)
		w.WriteHeader(204)
	}
}

func TestS3RoundTrip(t *testing.T) {
	f := &fakeS3{buckets: map[string]bool{}, objs: map[string][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "AK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "SK")
	ctx := context.Background()
	st, err := Open(ctx, "s3://snaps/cluster-a?endpoint="+srv.URL, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !f.buckets["snaps"] {
		t.Fatal("bucket not created")
	}
	src := filepath.Join(t.TempDir(), "x")
	os.WriteFile(src, []byte("archive-bytes"), 0o600)
	if err := st.PutFile(ctx, "snap_1.tar", src); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.objs["/snaps/cluster-a/snap_1.tar"]; !ok {
		t.Fatalf("object not stored under prefix: %v", f.objs)
	}
	rc, err := st.Get(ctx, "snap_1.tar")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "archive-bytes" {
		t.Fatalf("got %q", b)
	}
	if err := st.Delete(ctx, "snap_1.tar"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(ctx, "snap_1.tar"); err != ErrNotFound {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}
