// Package objstore stores snapshot archives on local disk or in any
// S3-compatible object store (AWS S3, MinIO, Cloudflare R2, SeaweedFS's S3
// gateway, ...). With S3, every control-plane replica can serve every
// snapshot, which is what an HA control plane needs.
//
// The S3 client signs requests with AWS Signature Version 4 using only the
// standard library.
package objstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrNotFound is returned when an object does not exist.
var ErrNotFound = errors.New("objstore: not found")

// Store holds named blobs.
type Store interface {
	// Name identifies the backend kind ("local" or "s3"); it is recorded
	// with each snapshot.
	Name() string
	// PutFile uploads the file at path under key. The file may be moved or
	// removed by the call.
	PutFile(ctx context.Context, key, path string) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	Delete(ctx context.Context, key string) error
	// Describe returns a human-readable location (no secrets).
	Describe() string
}

// Open parses a store spec:
//
//	""  or "local"                      -> dataDir/snapshots
//	s3://bucket[/prefix]?endpoint=URL&region=R&style=path|virtual
//
// S3 credentials come from AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and,
// optionally, AWS_SESSION_TOKEN.
func Open(ctx context.Context, spec, dataDir string) (Store, error) {
	if spec == "" || spec == "local" {
		return NewLocal(filepath.Join(dataDir, "snapshots"))
	}
	u, err := url.Parse(spec)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "s3" || u.Host == "" {
		return nil, fmt.Errorf("objstore: unsupported store %q (use local or s3://bucket/prefix?endpoint=...)", spec)
	}
	q := u.Query()
	s := &S3{
		Bucket: u.Host, Prefix: strings.Trim(u.Path, "/"), Region: q.Get("region"),
		AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), Token: os.Getenv("AWS_SESSION_TOKEN"),
		HTTP: &http.Client{Timeout: 0},
	}
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	ep := q.Get("endpoint")
	if ep == "" {
		ep = "https://s3." + s.Region + ".amazonaws.com"
		s.Virtual = true
	}
	if st := q.Get("style"); st != "" {
		s.Virtual = st == "virtual"
	}
	if s.Endpoint, err = url.Parse(ep); err != nil {
		return nil, err
	}
	if s.AccessKey == "" || s.SecretKey == "" {
		return nil, errors.New("objstore: set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY for the S3 snapshot store")
	}
	if err := s.EnsureBucket(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// ---- local ---------------------------------------------------------------------

type Local struct{ Dir string }

func NewLocal(dir string) (*Local, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Local{Dir: dir}, nil
}

func (l *Local) Name() string     { return "local" }
func (l *Local) Describe() string { return l.Dir }

func (l *Local) path(key string) (string, error) {
	if key == "" || strings.ContainsAny(key, "/\\") || strings.HasPrefix(key, ".") {
		return "", fmt.Errorf("objstore: bad key %q", key)
	}
	return filepath.Join(l.Dir, key), nil
}

func (l *Local) PutFile(_ context.Context, key, src string) error {
	dst, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// different filesystem: copy
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst + ".partial")
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(dst+".partial", dst)
}

func (l *Local) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := l.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return nil, ErrNotFound
	}
	return f, err
}

func (l *Local) Delete(_ context.Context, key string) error {
	p, err := l.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ---- S3 ---------------------------------------------------------------------------

// S3 is a minimal S3 client (PUT/GET/DELETE object, HEAD/PUT bucket).
type S3 struct {
	Endpoint                    *url.URL
	Bucket, Prefix, Region      string
	AccessKey, SecretKey, Token string
	Virtual                     bool // virtual-hosted style (bucket.host) instead of path style
	HTTP                        *http.Client
	now                         func() time.Time
}

func (s *S3) Name() string { return "s3" }
func (s *S3) Describe() string {
	return fmt.Sprintf("s3://%s/%s at %s", s.Bucket, s.Prefix, s.Endpoint.Host)
}

func (s *S3) url(key string) *url.URL {
	u := *s.Endpoint
	path := ""
	if key != "" {
		if s.Prefix != "" {
			key = s.Prefix + "/" + key
		}
		path = "/" + key
	}
	if s.Virtual {
		u.Host = s.Bucket + "." + u.Host
		if path == "" {
			path = "/"
		}
		u.Path = path
	} else {
		u.Path = "/" + s.Bucket + path
	}
	return &u
}

func (s *S3) do(ctx context.Context, method string, u *url.URL, body io.Reader, size int64, hdr http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	if body != nil {
		req.ContentLength = size
	}
	payload := "UNSIGNED-PAYLOAD"
	if body == nil {
		payload = emptySHA256
	}
	now := time.Now
	if s.now != nil {
		now = s.now
	}
	s.sign(req, payload, now().UTC())
	hc := s.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	return hc.Do(req)
}

func s3Error(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	return fmt.Errorf("objstore: s3 %s: %s", resp.Status, strings.TrimSpace(string(b)))
}

// EnsureBucket creates the bucket if it does not exist.
func (s *S3) EnsureBucket(ctx context.Context) error {
	resp, err := s.do(ctx, "HEAD", s.url(""), nil, 0, nil)
	if err != nil {
		return fmt.Errorf("objstore: cannot reach %s: %w", s.Endpoint.Host, err)
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusForbidden:
		return nil // exists, but HEAD is not permitted; uploads will tell
	case resp.StatusCode != http.StatusNotFound:
		return fmt.Errorf("objstore: bucket %s: %s", s.Bucket, resp.Status)
	}
	var body io.Reader
	var size int64
	if s.Region != "us-east-1" && s.Virtual {
		cfg := `<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>` + s.Region + `</LocationConstraint></CreateBucketConfiguration>`
		body, size = strings.NewReader(cfg), int64(len(cfg))
	}
	resp, err = s.do(ctx, "PUT", s.url(""), body, size, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return s3Error(resp)
	}
	resp.Body.Close()
	return nil
}

func (s *S3) PutFile(ctx context.Context, key, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	resp, err := s.do(ctx, "PUT", s.url(key), f, st.Size(), http.Header{"Content-Type": {"application/x-tar"}})
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return s3Error(resp)
	}
	resp.Body.Close()
	os.Remove(path)
	return nil
}

func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := s.do(ctx, "GET", s.url(key), nil, 0, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, s3Error(resp)
	}
	return resp.Body, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, "DELETE", s.url(key), nil, 0, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotFound {
		return s3Error(resp)
	}
	resp.Body.Close()
	return nil
}

// ---- Signature V4 ---------------------------------------------------------------------

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

func hmacSHA256(key []byte, s string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(s))
	return h.Sum(nil)
}

// uriEncode implements the SigV4 URI encoding (RFC 3986 unreserved
// characters are kept; '/' is kept when encodeSlash is false).
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// sign adds SigV4 headers. It signs host, x-amz-*, and (when present)
// range and content-type.
func (s *S3) sign(req *http.Request, payloadHash string, t time.Time) {
	amzDate := t.Format("20060102T150405Z")
	date := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if s.Token != "" {
		req.Header.Set("X-Amz-Security-Token", s.Token)
	}
	host := req.URL.Host
	headers := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" {
			headers[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, k := range names {
		canonHeaders.WriteString(k + ":" + headers[k] + "\n")
	}
	signed := strings.Join(names, ";")

	// canonical query string
	q := req.URL.Query()
	qk := make([]string, 0, len(q))
	for k := range q {
		qk = append(qk, k)
	}
	sort.Strings(qk)
	var cq []string
	for _, k := range qk {
		vals := q[k]
		sort.Strings(vals)
		for _, v := range vals {
			cq = append(cq, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	path := req.URL.EscapedPath()
	if p, err := url.PathUnescape(path); err == nil {
		path = uriEncode(p, false)
	}
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{req.Method, path, strings.Join(cq, "&"), canonHeaders.String(), signed, payloadHash}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	scope := date + "/" + s.Region + "/s3/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA256([]byte("AWS4"+s.SecretKey), date)
	k = hmacSHA256(k, s.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.AccessKey, scope, signed, sig))
}
