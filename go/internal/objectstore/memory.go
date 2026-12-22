package objectstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Memory is an in-memory Store for tests. A presigned URL names the key in
// its path; Upload performs what a host does with a PUT grant.
type Memory struct {
	Endpoint string
	Bucket   string
	Public   bool

	mu      sync.Mutex
	objects map[string]memoryObject
	version int
	// Counts of operations, by name: presign-put, presign-get, head, get, put, upload.
	Calls map[string]int
	// Fail makes the next operation of a name fail once with this error.
	Fail map[string]error
	// BeforePut runs before each Put, without the lock held.
	BeforePut func(key string)
}

type memoryObject struct {
	data         []byte
	etag         string
	metadata     map[string]string
	cacheControl string
}

// NewMemory returns an empty bucket.
func NewMemory(endpoint, bucket string) *Memory {
	return &Memory{Endpoint: strings.TrimSuffix(endpoint, "/"), Bucket: bucket, objects: map[string]memoryObject{},
		Calls: map[string]int{}, Fail: map[string]error{}}
}

func (m *Memory) call(name string) error {
	m.Calls[name]++
	if err, ok := m.Fail[name]; ok {
		delete(m.Fail, name)
		return err
	}
	return nil
}

func (m *Memory) store(key string, data []byte, metadata map[string]string) {
	m.version++
	m.objects[key] = memoryObject{data: append([]byte(nil), data...), etag: fmt.Sprintf(`"v%d"`, m.version), metadata: metadata}
}

// Set stores an object directly.
func (m *Memory) Set(key string, data []byte, metadata map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.store(key, data, metadata)
}

// Object returns the bytes of key.
func (m *Memory) Object(key string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.objects[key]
	return o.data, ok
}

// Keys returns the number of objects.
func (m *Memory) Keys() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.objects)
}

func (m *Memory) PresignPut(_ context.Context, key string, a Artifact, ttl time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("presign-put"); err != nil {
		return "", err
	}
	if err := checkTTL(ttl); err != nil {
		return "", err
	}
	q := url.Values{"sha256": {a.SHA256}, "bytes": {fmt.Sprint(a.Bytes)}, "md5": {a.MD5Base64}}
	if m.Public {
		q.Set("cache-control", ArtifactCacheControl)
	}
	return m.Endpoint + "/" + m.Bucket + "/" + key + "?" + q.Encode(), nil
}

func (m *Memory) PresignGet(_ context.Context, key string, ttl time.Duration) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("presign-get"); err != nil {
		return "", err
	}
	if err := checkTTL(ttl); err != nil {
		return "", err
	}
	return m.Endpoint + "/" + m.Bucket + "/" + key + "?read=1", nil
}

// Upload performs a granted PUT: it checks the signed bytes and creates the
// object only when the key is free. It returns 200 or 412.
func (m *Memory) Upload(grantURL string, data []byte) (int, error) {
	u, err := url.Parse(grantURL)
	if err != nil {
		return 0, err
	}
	endpoint, _ := url.Parse(m.Endpoint)
	prefix := "/" + m.Bucket + "/"
	if u.Scheme != endpoint.Scheme || u.Host != endpoint.Host || !strings.HasPrefix(u.Path, prefix) {
		return 0, fmt.Errorf("grant names another bucket")
	}
	key := strings.TrimPrefix(u.Path, prefix)
	q := u.Query()
	cacheControl := ""
	if m.Public {
		cacheControl = ArtifactCacheControl
	}
	if q.Get("cache-control") != cacheControl {
		return 0, fmt.Errorf("upload caching differs from the store")
	}
	sha := sha256.Sum256(data)
	sum := md5.Sum(data)
	if q.Get("sha256") != hex.EncodeToString(sha[:]) || q.Get("bytes") != fmt.Sprint(len(data)) ||
		q.Get("md5") != base64.StdEncoding.EncodeToString(sum[:]) {
		return 0, fmt.Errorf("uploaded bytes differ from the grant")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("upload"); err != nil {
		return 0, err
	}
	if _, ok := m.objects[key]; ok {
		return 412, nil
	}
	m.store(key, data, map[string]string{"sha256": q.Get("sha256")})
	stored := m.objects[key]
	stored.cacheControl = cacheControl
	m.objects[key] = stored
	return 200, nil
}

func (m *Memory) Head(_ context.Context, key string) (Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("head"); err != nil {
		return Object{}, err
	}
	o, ok := m.objects[key]
	if !ok {
		return Object{}, ErrNotFound
	}
	return Object{Size: int64(len(o.data)), ETag: o.etag, Metadata: o.metadata, CacheControl: o.cacheControl}, nil
}

func (m *Memory) Get(_ context.Context, key, ifMatch string) (io.ReadCloser, Object, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("get"); err != nil {
		return nil, Object{}, err
	}
	o, ok := m.objects[key]
	if !ok {
		return nil, Object{}, ErrNotFound
	}
	if ifMatch != "" && ifMatch != o.etag {
		return nil, Object{}, ErrPrecondition
	}
	return io.NopCloser(bytes.NewReader(o.data)), Object{Size: int64(len(o.data)), ETag: o.etag, Metadata: o.metadata, CacheControl: o.cacheControl}, nil
}

func (m *Memory) Put(_ context.Context, key string, body []byte, o PutOptions) error {
	if m.BeforePut != nil {
		m.BeforePut(key)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.call("put"); err != nil {
		return err
	}
	existing, ok := m.objects[key]
	if (o.IfNoneMatch && ok) || (o.IfMatch != "" && (!ok || existing.etag != o.IfMatch)) {
		return ErrPrecondition
	}
	m.store(key, body, o.Metadata)
	stored := m.objects[key]
	stored.cacheControl = o.CacheControl
	m.objects[key] = stored
	return nil
}
