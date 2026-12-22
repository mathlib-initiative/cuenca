package h2cutil

// These tests pin the standard library's Expect: 100-continue behaviour over
// native HTTP/2 cleartext. They use the NewClient transport and a real
// http.Server with the same protocol set as the worker blob server. NewClient
// leaves Transport.ExpectContinueTimeout at zero, so each test sets its own
// value.
//
// The request bodies count their own reads, so the tests observe the
// transport directly. A production stub compresses through an io.Pipe whose
// producer reads the file eagerly; its file reads are not wire bytes. The
// wire assertions below count the bytes the server reads from each TCP
// connection instead.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// failAfter bounds every wait. No test sleeps for a fixed time.
const failAfter = 10 * time.Second

// continueWait is long enough that the client timer never fires in a test.
const continueWait = time.Hour

type countingListener struct {
	net.Listener
	accepted atomic.Int64
	read     atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.accepted.Add(1)
	return &countingConn{Conn: conn, read: &l.read}, nil
}

type countingConn struct {
	net.Conn
	read *atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

type h2cServer struct {
	url      string
	listener *countingListener
}

// startH2C serves handler with the protocol set of worker.BlobServer:
// HTTP/1 plus HTTP/2 with prior knowledge on plain TCP.
func startH2C(t *testing.T, handler http.HandlerFunc) *h2cServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener := &countingListener{Listener: ln}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Handler: handler, Protocols: protocols, ReadHeaderTimeout: failAfter}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return &h2cServer{url: "http://" + ln.Addr().String(), listener: listener}
}

// expectClient is NewClient with a client-side wait for 100 Continue.
func expectClient(t *testing.T) *http.Client {
	t.Helper()
	client := NewClient(0)
	transport, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("NewClient transport is %T, want *http.Transport", client.Transport)
	}
	transport.ExpectContinueTimeout = continueWait
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// countingBody is a request body that records how the transport reads it.
type countingBody struct {
	mu   sync.Mutex
	data []byte
	off  int

	reads, bytes  atomic.Int64
	got100        *atomic.Bool
	readBefore100 atomic.Bool

	drained, closed         chan struct{}
	drainedOnce, closedOnce sync.Once
}

func newCountingBody(data []byte, got100 *atomic.Bool) *countingBody {
	return &countingBody{data: data, got100: got100, drained: make(chan struct{}), closed: make(chan struct{})}
}

func (b *countingBody) Read(p []byte) (int, error) {
	b.reads.Add(1)
	if b.got100 != nil && !b.got100.Load() {
		b.readBefore100.Store(true)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	b.bytes.Add(int64(n))
	if b.off == len(b.data) {
		b.drainedOnce.Do(func() { close(b.drained) })
	}
	return n, nil
}

func (b *countingBody) Close() error {
	b.closedOnce.Do(func() { close(b.closed) })
	return nil
}

func payload(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	return data
}

// traced records the arrival of 100 Continue at the client.
func traced(ctx context.Context, got100 *atomic.Bool) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got100Continue: func() { got100.Store(true) }})
}

func expectPut(t *testing.T, ctx context.Context, url string, body *countingBody, knownLength bool) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		t.Fatal(err)
	}
	if knownLength {
		req.ContentLength = int64(len(body.data))
	}
	req.Header.Set("Expect", "100-continue")
	return req
}

type result struct {
	resp *http.Response
	err  error
}

func doAsync(client *http.Client, req *http.Request) <-chan result {
	out := make(chan result, 1)
	go func() {
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		out <- result{resp, err}
	}()
	return out
}

func within(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(failAfter):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func await(t *testing.T, ch <-chan result, what string) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(failAfter):
		t.Fatalf("timed out waiting for %s", what)
		return result{}
	}
}

func eventually(t *testing.T, done func() bool, what string) {
	t.Helper()
	for deadline := time.Now().Add(failAfter); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// readAndCheck is a handler step for a plain upload that the server reads.
func readAndCheck(t *testing.T, w http.ResponseWriter, r *http.Request, want []byte) {
	got, err := io.ReadAll(r.Body)
	if err != nil || !bytes.Equal(got, want) {
		t.Errorf("server read %d bytes (%v), want %d matching bytes", len(got), err, len(want))
		http.Error(w, "mismatch", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// A final response before any body read ends the request promptly. The body
// stays unsent and the transport closes it; the connection serves the next
// upload. Production stubs send bodies of unknown length, so both forms run.
func TestFinalResponseWithoutBodyReadSendsNoBody(t *testing.T) {
	t.Logf("runtime %s", runtime.Version())
	for _, tc := range []struct {
		name        string
		knownLength bool
	}{{"known-length", true}, {"unknown-length", false}} {
		t.Run(tc.name, func(t *testing.T) {
			second := payload(1 << 10)
			var expectHeader atomic.Value
			server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != 2 {
					t.Errorf("server request protocol %s, want HTTP/2", r.Proto)
				}
				switch r.URL.Path {
				case "/present":
					expectHeader.Store(r.Header.Get("Expect"))
					w.Header().Set("X-Outcome", "present")
					w.WriteHeader(http.StatusNoContent)
				case "/read":
					readAndCheck(t, w, r, second)
				default:
					http.NotFound(w, r)
				}
			})
			client := expectClient(t)
			var got100 atomic.Bool
			body := newCountingBody(payload(4<<20), &got100)
			ctx, cancel := context.WithTimeout(traced(t.Context(), &got100), failAfter)
			defer cancel()

			r := await(t, doAsync(client, expectPut(t, ctx, server.url+"/present", body, tc.knownLength)), "the final response")
			if r.err != nil {
				t.Fatalf("PUT without body read: %v", r.err)
			}
			if r.resp.StatusCode != http.StatusNoContent || r.resp.ProtoMajor != 2 || r.resp.Header.Get("X-Outcome") != "present" {
				t.Fatalf("PUT without body read: status %d, protocol %s, outcome %q", r.resp.StatusCode, r.resp.Proto, r.resp.Header.Get("X-Outcome"))
			}
			within(t, body.closed, "the transport to close the unsent body")
			if got100.Load() {
				t.Error("the server sent 100 Continue although the handler never read the body")
			}
			if tc.knownLength && (body.reads.Load() != 0 || body.bytes.Load() != 0) {
				t.Errorf("the transport read the body %d times, %d bytes; want none", body.reads.Load(), body.bytes.Load())
			}
			t.Logf("client body reads %d, bytes %d; server Expect header %q", body.reads.Load(), body.bytes.Load(), expectHeader.Load())

			// The same client and connection still carry a normal upload.
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, server.url+"/read", bytes.NewReader(second))
			if err != nil {
				t.Fatal(err)
			}
			r = await(t, doAsync(client, req), "the next upload")
			if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
				t.Fatalf("next upload: %v %v", r.resp, r.err)
			}
			if n := server.listener.accepted.Load(); n != 1 {
				t.Errorf("server accepted %d connections, want 1 reused connection", n)
			}
			// Prefaces, settings and headers are small. An eager client would
			// send at least one initial flow-control window (64 KiB).
			if n := server.listener.read.Load(); n >= 32<<10 {
				t.Errorf("server read %d wire bytes; the 4 MiB body was sent", n)
			}
		})
	}
}

// A handler that waits before reading still receives the body: the first
// Body.Read sends 100 Continue, and the client reads its body only after that.
func TestBodyFlowsOnlyAfterHandlerReads(t *testing.T) {
	data := payload(1 << 20)
	var got100 atomic.Bool
	body := newCountingBody(data, &got100)
	entered, release := make(chan struct{}), make(chan struct{})
	var bytesAtDecision atomic.Int64
	bytesAtDecision.Store(-1)
	server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		bytesAtDecision.Store(body.bytes.Load())
		readAndCheck(t, w, r, data)
	})
	client := expectClient(t)
	ctx, cancel := context.WithTimeout(traced(t.Context(), &got100), failAfter)
	defer cancel()

	done := doAsync(client, expectPut(t, ctx, server.url+"/wait", body, true))
	within(t, entered, "the handler")
	if n := body.reads.Load(); n != 0 {
		t.Fatalf("the client read its body %d times before the handler decided", n)
	}
	close(release)
	r := await(t, done, "the response")
	if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delayed read: %v %v", r.resp, r.err)
	}
	if bytesAtDecision.Load() != 0 {
		t.Errorf("the client had read %d body bytes when the handler decided", bytesAtDecision.Load())
	}
	if !got100.Load() || body.readBefore100.Load() {
		t.Errorf("100 Continue received %t, body read before it %t", got100.Load(), body.readBefore100.Load())
	}
	if body.bytes.Load() != int64(len(data)) {
		t.Errorf("client sent %d body bytes, want %d", body.bytes.Load(), len(data))
	}
}

// A server that reads at once, like a worker without coordination, gets the
// body after an immediate 100 Continue.
func TestImmediateReaderReceivesBody(t *testing.T) {
	data := payload(1 << 20)
	server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
		readAndCheck(t, w, r, data)
	})
	client := expectClient(t)
	var got100 atomic.Bool
	body := newCountingBody(data, &got100)
	ctx, cancel := context.WithTimeout(traced(t.Context(), &got100), failAfter)
	defer cancel()

	r := await(t, doAsync(client, expectPut(t, ctx, server.url+"/old", body, false)), "the response")
	if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
		t.Fatalf("immediate reader: %v %v", r.resp, r.err)
	}
	if !got100.Load() || body.readBefore100.Load() || body.bytes.Load() != int64(len(data)) {
		t.Errorf("100 Continue received %t, body read before it %t, bytes %d", got100.Load(), body.readBefore100.Load(), body.bytes.Load())
	}
}

// When a handler sends final headers and keeps running, the request body
// writer keeps waiting for 100 Continue. Cancelling the request context
// after the response releases the writer and the server handler.
func TestRequestCancelAfterEarlyResponseReleasesWriter(t *testing.T) {
	second := payload(1 << 10)
	canceled, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/early":
			w.WriteHeader(http.StatusOK)
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Errorf("flush: %v", err)
			}
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-release:
			}
		case "/read":
			readAndCheck(t, w, r, second)
		default:
			http.NotFound(w, r)
		}
	})
	client := expectClient(t)
	var got100 atomic.Bool
	body := newCountingBody(payload(1<<20), &got100)
	ctx, cancel := context.WithCancel(traced(t.Context(), &got100))
	defer cancel()

	resp, err := client.Do(expectPut(t, ctx, server.url+"/early", body, true))
	if err != nil {
		t.Fatalf("early response: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("early response status %d", resp.StatusCode)
	}
	select {
	case <-body.closed:
		t.Fatal("the body writer ended before the request was cancelled")
	default:
	}
	cancel()
	within(t, body.closed, "the transport to close the body after cancel")
	within(t, canceled, "the server handler to observe the cancel")
	resp.Body.Close()
	if body.bytes.Load() != 0 || got100.Load() {
		t.Errorf("after cancel: body bytes %d, 100 Continue %t", body.bytes.Load(), got100.Load())
	}

	next, cancelNext := context.WithTimeout(t.Context(), failAfter)
	defer cancelNext()
	req, err := http.NewRequestWithContext(next, http.MethodPut, server.url+"/read", bytes.NewReader(second))
	if err != nil {
		t.Fatal(err)
	}
	r := await(t, doAsync(client, req), "the next upload")
	if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
		t.Fatalf("next upload: %v %v", r.resp, r.err)
	}
	t.Logf("connections accepted: %d", server.listener.accepted.Load())
}

// Control: with ExpectContinueTimeout at zero, the NewClient default, the
// client sends the body while the handler is still deciding, so a worker
// cannot suppress those bytes.
func TestZeroContinueTimeoutSendsBodyBeforeDecision(t *testing.T) {
	data := payload(48 << 10) // below the initial 64 KiB flow-control window
	entered, release := make(chan struct{}), make(chan struct{})
	server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	client := NewClient(0)
	t.Cleanup(client.CloseIdleConnections)
	client.Transport.(*http.Transport).ExpectContinueTimeout = 0
	body := newCountingBody(data, nil)
	ctx, cancel := context.WithTimeout(t.Context(), failAfter)
	defer cancel()

	done := doAsync(client, expectPut(t, ctx, server.url+"/undecided", body, true))
	within(t, entered, "the handler")
	within(t, body.drained, "the client to read its whole body before the handler decided")
	eventually(t, func() bool { return server.listener.read.Load() >= int64(len(data)) }, "the body bytes on the wire")
	close(release)
	r := await(t, done, "the response")
	if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
		t.Fatalf("control: %v %v", r.resp, r.err)
	}
}

// Sixteen uploads of one input meet a handler that lets one leader read its
// body while the others wait and answer without reading. Only the leader's
// bytes cross the wire. This handler is a test model, not the worker design.
func TestConcurrentSameInputSendsOneBody(t *testing.T) {
	const uploads = 16
	data := payload(1 << 20)
	digest := sha256.Sum256(data)

	type flight struct {
		done chan struct{}
		ok   bool
	}
	var mu sync.Mutex
	var current *flight
	waiting := 0
	allWaiting := make(chan struct{})

	server := startH2C(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := current
		if f == nil {
			f = &flight{done: make(chan struct{})}
			current = f
			mu.Unlock()
			// The leader holds the flight until every other upload waits on it.
			select {
			case <-allWaiting:
			case <-r.Context().Done():
				close(f.done)
				return
			}
			got, err := io.ReadAll(r.Body)
			f.ok = err == nil && sha256.Sum256(got) == digest
			close(f.done)
			if !f.ok {
				http.Error(w, "mismatch", http.StatusBadRequest)
				return
			}
			w.Header().Set("X-Outcome", "filled")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		waiting++
		if waiting == uploads-1 {
			close(allWaiting)
		}
		mu.Unlock()
		select {
		case <-f.done:
		case <-r.Context().Done():
			return
		}
		if !f.ok {
			readAndCheck(t, w, r, data)
			return
		}
		w.Header().Set("X-Outcome", "joined")
		w.WriteHeader(http.StatusNoContent)
	})
	client := expectClient(t)
	ctx, cancel := context.WithTimeout(t.Context(), failAfter)
	defer cancel()

	bodies := make([]*countingBody, uploads)
	results := make([]<-chan result, uploads)
	got100 := make([]atomic.Bool, uploads)
	for i := range uploads {
		bodies[i] = newCountingBody(data, &got100[i])
		results[i] = doAsync(client, expectPut(t, traced(ctx, &got100[i]), server.url+"/build/A.olean", bodies[i], true))
	}
	filled, joined := 0, 0
	for i := range uploads {
		r := await(t, results[i], "an upload")
		if r.err != nil || r.resp.StatusCode != http.StatusNoContent {
			t.Fatalf("upload %d: %v %v", i, r.resp, r.err)
		}
		switch r.resp.Header.Get("X-Outcome") {
		case "filled":
			filled++
			if bodies[i].bytes.Load() != int64(len(data)) || !got100[i].Load() {
				t.Errorf("leader sent %d bytes, 100 Continue %t", bodies[i].bytes.Load(), got100[i].Load())
			}
		case "joined":
			joined++
			within(t, bodies[i].closed, "the transport to close a joined body")
			if bodies[i].reads.Load() != 0 || got100[i].Load() {
				t.Errorf("joined upload %d read its body %d times, 100 Continue %t", i, bodies[i].reads.Load(), got100[i].Load())
			}
		default:
			t.Errorf("upload %d outcome %q", i, r.resp.Header.Get("X-Outcome"))
		}
	}
	if filled != 1 || joined != uploads-1 {
		t.Errorf("filled %d, joined %d; want 1 and %d", filled, joined, uploads-1)
	}
	wire := server.listener.read.Load()
	if wire < int64(len(data)) || wire >= int64(len(data))+256<<10 {
		t.Errorf("server read %d wire bytes for %d uploads of %d bytes; want about one body", wire, uploads, len(data))
	}
	t.Logf("wire bytes %d for %d logical bytes; connections %d", wire, uploads*len(data), server.listener.accepted.Load())
}
