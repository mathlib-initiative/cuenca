// Package objectstore is the cache service's only view of the S3-compatible
// bucket. It is the only package that imports the AWS SDK. Every signature,
// presigned URL and conditional request comes from the SDK; this package
// writes no signer. Credentials are the explicit static key pair of the
// configuration: no environment, shared profile, instance metadata or other
// ambient credential source is consulted.
package objectstore

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

var (
	// ErrForbidden reports a denied request without exposing the signed URL.
	ErrForbidden = errors.New("access denied (HTTP 403)")
	// ErrNotFound: no object has the key.
	ErrNotFound = errors.New("object not found")
	// ErrPrecondition: a conditional request found another state (HTTP 412).
	ErrPrecondition = errors.New("object precondition failed")
)

// MaxTTL bounds one presigned URL.
const MaxTTL = 900 * time.Second

// ArtifactContentType is the type of every native artifact object.
const ArtifactContentType = "application/octet-stream"

// ArtifactCacheControl keeps public native artifacts immutable for one year.
const ArtifactCacheControl = "public, max-age=31536000, immutable"

// Artifact describes the exact bytes of one upload grant.
type Artifact struct {
	Bytes     int64
	SHA256    string
	MD5Base64 string
}

// UploadHeaders are the exact headers that a presigned artifact PUT signs and
// that the uploading host must send (cacheoutbox.Grant).
func UploadHeaders(a Artifact, public bool) map[string]string {
	headers := map[string]string{
		"Content-Type":      ArtifactContentType,
		"Content-Length":    strconv.FormatInt(a.Bytes, 10),
		"Content-MD5":       a.MD5Base64,
		"If-None-Match":     "*",
		"x-amz-meta-sha256": a.SHA256,
	}
	if public {
		headers["Cache-Control"] = ArtifactCacheControl
	}
	return headers
}

// Object is the metadata of one stored object.
type Object struct {
	CacheControl string
	Size         int64
	ETag         string
	Metadata     map[string]string
}

// PutOptions select a conditional write.
type PutOptions struct {
	// IfNoneMatch creates the object only when the key is free.
	IfNoneMatch bool
	// IfMatch replaces only the object with this ETag.
	IfMatch      string
	ContentType  string
	CacheControl string
	Metadata     map[string]string
}

// Store is one bucket.
type Store interface {
	// PresignPut signs a conditional create of key with exactly the bytes a
	// describes. It returns the URL; the headers are UploadHeaders(a, public) for this store.
	PresignPut(ctx context.Context, key string, a Artifact, ttl time.Duration) (string, error)
	// PresignGet signs one read of key.
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	// Head returns the object's metadata or ErrNotFound.
	Head(ctx context.Context, key string) (Object, error)
	// Get reads the object. A nonempty ifMatch pins its ETag; another
	// version gives ErrPrecondition.
	Get(ctx context.Context, key, ifMatch string) (io.ReadCloser, Object, error)
	// Put writes body under key with Content-MD5. A failed condition gives
	// ErrPrecondition.
	Put(ctx context.Context, key string, body []byte, o PutOptions) error
}

// Config is the explicit bucket and credential of one store.
type Config struct {
	// Endpoint is the HTTPS base URL of the S3 API, without a path.
	Endpoint  string
	Region    string // Signing region. Omission selects "auto".
	Public    bool
	Bucket    string
	AccessKey string
	SecretKey string
	// HTTPClient replaces the fixed transport in tests.
	HTTPClient *http.Client
}

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

var regionPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidRegion accepts an SDK signing region or the default (empty).
func ValidRegion(region string) bool { return region == "" || regionPattern.MatchString(region) }

// ValidEndpoint checks an HTTPS endpoint without user, path, query or fragment.
func ValidEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" ||
		u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("the object store endpoint must be an HTTPS URL without path, query or user")
	}
	return nil
}

// ValidBucket checks an S3 bucket name.
func ValidBucket(bucket string) bool { return bucketPattern.MatchString(bucket) }

type s3Store struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
	public  bool
}

// New returns the SDK store of one bucket.
func New(c Config) (Store, error) {
	if err := ValidEndpoint(c.Endpoint); err != nil {
		return nil, err
	}
	if !ValidRegion(c.Region) {
		return nil, fmt.Errorf("invalid object store region")
	}
	if !ValidBucket(c.Bucket) {
		return nil, fmt.Errorf("invalid object store bucket")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return nil, fmt.Errorf("the object store needs an explicit access key and secret key")
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = newHTTPClient()
	}
	endpoint := strings.TrimSuffix(c.Endpoint, "/")
	client := s3.New(s3.Options{
		Region:       cmp.Or(c.Region, "auto"),
		BaseEndpoint: aws.String(endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(c.AccessKey, c.SecretKey, ""),
		HTTPClient:   httpClient,
		// Content-MD5 carries the integrity check; no SDK checksum header is
		// added to a request or required of a response.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		RetryMaxAttempts:           3,
	})
	return &s3Store{client: client, presign: s3.NewPresignClient(client), bucket: c.Bucket, public: c.Public}, nil
}

// newHTTPClient uses no proxy from the environment and verified TLS.
func newHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:                 nil,
			DialContext:           dialer.DialContext,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			IdleConnTimeout:       time.Minute,
			MaxIdleConnsPerHost:   16,
			MaxConnsPerHost:       32,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       10 * time.Minute,
	}
}

func checkTTL(ttl time.Duration) error {
	if ttl < time.Second || ttl > MaxTTL {
		return fmt.Errorf("invalid presigned URL lifetime")
	}
	return nil
}

func (s *s3Store) PresignPut(ctx context.Context, key string, a Artifact, ttl time.Duration) (string, error) {
	if err := checkTTL(ttl); err != nil {
		return "", err
	}
	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		ContentType:   aws.String(ArtifactContentType),
		ContentLength: aws.Int64(a.Bytes),
		ContentMD5:    aws.String(a.MD5Base64),
		IfNoneMatch:   aws.String("*"),
		Metadata:      map[string]string{"sha256": a.SHA256},
	}
	if s.public {
		input.CacheControl = aws.String(ArtifactCacheControl)
	}
	request, err := s.presign.PresignPutObject(ctx, input, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("could not sign the artifact upload")
	}
	if err := signedHeadersMatch(request.SignedHeader, UploadHeaders(a, s.public)); err != nil {
		return "", err
	}
	return request.URL, nil
}

// signedHeadersMatch requires the presigned request to sign only the fixed
// upload headers (and Host), with the same values, so that the host can send
// exactly UploadHeaders.
func signedHeadersMatch(signed http.Header, want map[string]string) error {
	for name, values := range signed {
		canonical := http.CanonicalHeaderKey(name)
		if canonical == "Host" {
			continue
		}
		expected, ok := "", false
		for wantName, value := range want {
			if http.CanonicalHeaderKey(wantName) == canonical {
				expected, ok = value, true
			}
		}
		if !ok || len(values) != 1 || values[0] != expected {
			return fmt.Errorf("the signed upload headers differ from the grant headers")
		}
	}
	return nil
}

func (s *s3Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := checkTTL(ttl); err != nil {
		return "", err
	}
	request, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)},
		s3.WithPresignExpires(ttl))
	if err != nil {
		return "", fmt.Errorf("could not sign the artifact read")
	}
	return request.URL, nil
}

// classify maps an SDK error to this package's errors. The SDK error text can
// contain a request URL; it is never returned.
func classify(err error, operation string) error {
	if response, ok := errors.AsType[*smithyhttp.ResponseError](err); ok {
		switch response.HTTPStatusCode() {
		case http.StatusForbidden:
			return fmt.Errorf("object store %s: %w", operation, ErrForbidden)
		case http.StatusNotFound:
			return ErrNotFound
		case http.StatusPreconditionFailed:
			return ErrPrecondition
		}
		return fmt.Errorf("object store %s failed with HTTP %d", operation, response.HTTPStatusCode())
	}
	if api, ok := errors.AsType[smithy.APIError](err); ok {
		switch api.ErrorCode() {
		case "NotFound", "NoSuchKey":
			return ErrNotFound
		case "PreconditionFailed":
			return ErrPrecondition
		}
	}
	return fmt.Errorf("object store %s failed", operation)
}

func (s *s3Store) Head(ctx context.Context, key string) (Object, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		return Object{}, classify(err, "head")
	}
	return Object{Size: aws.ToInt64(out.ContentLength), ETag: aws.ToString(out.ETag), Metadata: out.Metadata, CacheControl: aws.ToString(out.CacheControl)}, nil
}

func (s *s3Store) Get(ctx context.Context, key, ifMatch string) (io.ReadCloser, Object, error) {
	input := &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)}
	if ifMatch != "" {
		input.IfMatch = aws.String(ifMatch)
	}
	out, err := s.client.GetObject(ctx, input)
	if err != nil {
		return nil, Object{}, classify(err, "read")
	}
	return out.Body, Object{Size: aws.ToInt64(out.ContentLength), ETag: aws.ToString(out.ETag), Metadata: out.Metadata, CacheControl: aws.ToString(out.CacheControl)}, nil
}

func (s *s3Store) Put(ctx context.Context, key string, body []byte, o PutOptions) error {
	sum := md5.Sum(body)
	input := &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		ContentMD5:    aws.String(base64.StdEncoding.EncodeToString(sum[:])),
		Metadata:      o.Metadata,
	}
	if o.CacheControl != "" {
		input.CacheControl = aws.String(o.CacheControl)
	}
	if o.ContentType != "" {
		input.ContentType = aws.String(o.ContentType)
	}
	if o.IfNoneMatch {
		input.IfNoneMatch = aws.String("*")
	}
	if o.IfMatch != "" {
		input.IfMatch = aws.String(o.IfMatch)
	}
	if _, err := s.client.PutObject(ctx, input); err != nil {
		return classify(err, "write")
	}
	return nil
}

// ReadAll reads a whole object of at most limit bytes.
func ReadAll(body io.ReadCloser, limit int64) ([]byte, error) {
	defer body.Close()
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("object read failed")
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("object exceeds its bound")
	}
	return data, nil
}
