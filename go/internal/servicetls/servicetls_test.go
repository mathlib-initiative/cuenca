package servicetls_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
	"github.com/mathlib-initiative/cuenca/go/internal/servicetls/servicetlstest"
)

type identity = servicetlstest.Identity

func certificatePEM(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

// writeFile replaces a file atomically, as the installer does.
func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// serve starts a receiver for the service "host". Its handler answers with
// the caller's role.
func serve(t *testing.T, id identity, trustFile string) (addr string, r *servicetls.Receiver) {
	t.Helper()
	r, err := servicetls.NewReceiver(id.TLS, trustFile)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// As the services do.
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			io.WriteString(w, "role="+r.RequestRole(req))
		}),
		TLSConfig: r.TLSConfig(),
		Protocols: new(http.Protocols),
		ErrorLog:  log.New(io.Discard, "", 0), // refused handshakes
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	return ln.Addr().String(), r
}

func client(config *tls.Config, keepAlive bool) *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: config, DisableKeepAlives: !keepAlive}}
}

// call gives the answer of the receiver and the group of the connection.
func call(c *http.Client, addr string) (string, tls.CurveID, error) {
	resp, err := c.Get("https://" + addr + "/")
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", 0, err
	}
	return string(body), resp.TLS.CurveID, nil
}

type setup struct {
	host, controller, head, stranger identity
	trustFile, addr                  string
	receiver                         *servicetls.Receiver
}

func newSetup(t *testing.T) *setup {
	s := &setup{
		host:       servicetlstest.New(t, "host"),
		controller: servicetlstest.New(t, "controller"),
		head:       servicetlstest.New(t, "host"),
		stranger:   servicetlstest.New(t, "cache"),
		trustFile:  filepath.Join(t.TempDir(), "trust.json"),
	}
	servicetlstest.WriteTrust(t, s.trustFile, s.controller.Entry("controller", "controller"), s.head.Entry("head-1", "head"))
	s.addr, s.receiver = serve(t, s.host, s.trustFile)
	return s
}

func (s *setup) caller(id identity) *tls.Config {
	return servicetls.CallerConfig(id.TLS, "host", "host", []byte(s.host.PEM))
}

func TestRoles(t *testing.T) {
	s := newSetup(t)
	for _, c := range []struct {
		id   identity
		role string
	}{{s.controller, "controller"}, {s.head, "head"}} {
		got, group, err := call(client(s.caller(c.id), false), s.addr)
		if err != nil {
			t.Fatal(err)
		}
		if got != "role="+c.role || group != tls.SecP384r1MLKEM1024 {
			t.Fatalf("got %q with %v, want role %q with SecP384r1MLKEM1024", got, group, c.role)
		}
	}
	// A caller that offers h2 gets HTTP/1.1.
	h2 := &http.Transport{TLSClientConfig: s.caller(s.controller), ForceAttemptHTTP2: true}
	h2.TLSClientConfig.NextProtos = []string{"h2", "http/1.1"}
	resp, err := (&http.Client{Transport: h2}).Get("https://" + s.addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Proto != "HTTP/1.1" {
		t.Fatalf("protocol %s", resp.Proto)
	}
	// A Python caller offers X25519MLKEM768.
	config := s.caller(s.controller)
	config.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768}
	if got, group, err := call(client(config, false), s.addr); err != nil || got != "role=controller" || group != tls.X25519MLKEM768 {
		t.Fatalf("X25519MLKEM768: %q %v %v", got, group, err)
	}
}

func TestRefused(t *testing.T) {
	s := newSetup(t)
	child := childOf(t, s.controller)
	noCertificate := s.caller(s.controller)
	noCertificate.Certificates = nil
	classical := s.caller(s.controller)
	classical.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256}
	tls12 := s.caller(s.controller)
	tls12.MinVersion, tls12.MaxVersion = 0, tls.VersionTLS12
	for name, config := range map[string]*tls.Config{
		"no client certificate": noCertificate,
		"unknown certificate":   s.caller(s.stranger),
		"child certificate":     s.caller(child),
		"classical groups":      classical,
		"TLS 1.2":               tls12,
		"other receiver":        servicetls.CallerConfig(s.controller.TLS, "host", "stranger", []byte(s.stranger.PEM)),
		"other service name":    servicetls.CallerConfig(s.controller.TLS, "cache", "host", []byte(s.host.PEM)),
		"not a certificate":     servicetls.CallerConfig(s.controller.TLS, "host", "host", []byte("no")),
	} {
		t.Run(name, func(t *testing.T) {
			if got, _, err := call(client(config, false), s.addr); err == nil {
				t.Fatalf("the call succeeded: %q", got)
			}
		})
	}
	// The role function refuses the child too.
	chain := []*x509.Certificate{child.Certificate, s.controller.Certificate}
	if role := s.receiver.RequestRole(&http.Request{TLS: &tls.ConnectionState{PeerCertificates: chain, VerifiedChains: [][]*x509.Certificate{chain}}}); role != "" {
		t.Fatalf("the child certificate has the role %q", role)
	}
}

// TestNotValidNow: a certificate that is not valid now makes only its own
// service unavailable. The trust file with it stays valid, and the other
// callers keep their roles.
func TestNotValidNow(t *testing.T) {
	s := newSetup(t)
	expired := servicetlstest.Expired(t, "host")
	servicetlstest.WriteTrust(t, s.trustFile, s.controller.Entry("controller", "controller"), expired.Entry("old", "head"))
	if got, _, err := call(client(s.caller(s.controller), false), s.addr); err != nil || got != "role=controller" {
		t.Fatalf("controller: %q %v", got, err)
	}
	if got, _, err := call(client(s.caller(expired), false), s.addr); err == nil {
		t.Fatalf("the expired caller got %q", got)
	}
	// A caller of a receiver with an expired certificate fails in the handshake.
	other := filepath.Join(t.TempDir(), "trust.json")
	servicetlstest.WriteTrust(t, other, s.controller.Entry("controller", "controller"))
	addr, _ := serve(t, expired, other)
	if got, _, err := call(client(servicetls.CallerConfig(s.controller.TLS, "host", "old", []byte(expired.PEM)), false), addr); err == nil {
		t.Fatalf("the call to the expired receiver got %q", got)
	}
}

// childOf makes a certificate that the key of parent signs. Its key is new.
func childOf(t *testing.T, parent identity) identity {
	t.Helper()
	k, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	der := servicetlstest.Sign(t, servicetlstest.Template("controller"), parent.Certificate, k.PublicKey(), parent.TLS.PrivateKey)
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return identity{TLS: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: c}, Certificate: c}
}

func TestTrustReload(t *testing.T) {
	s := newSetup(t)
	stranger := client(s.caller(s.stranger), false)
	if _, _, err := call(stranger, s.addr); err == nil {
		t.Fatal("an unknown caller succeeded")
	}
	// An open connection of the controller.
	open := client(s.caller(s.controller), true)
	if got, _, err := call(open, s.addr); err != nil || got != "role=controller" {
		t.Fatalf("controller: %q %v", got, err)
	}

	// Add a caller.
	servicetlstest.WriteTrust(t, s.trustFile, s.controller.Entry("controller", "controller"), s.stranger.Entry("cache", "cache"))
	if got, _, err := call(stranger, s.addr); err != nil || got != "role=cache" {
		t.Fatalf("an added caller: %q %v", got, err)
	}

	// Remove a caller: new connections fail, and the open one has no role.
	servicetlstest.WriteTrust(t, s.trustFile, s.stranger.Entry("cache", "cache"))
	if got, _, err := call(open, s.addr); err != nil || got != "role=" {
		t.Fatalf("a removed caller on an open connection: %q %v", got, err)
	}
	if got, _, err := call(client(s.caller(s.controller), false), s.addr); err == nil {
		t.Fatalf("a removed caller succeeded: %q", got)
	}

	// A file that is not valid, or no file, gives an empty trust.
	open = client(s.caller(s.stranger), true)
	if got, _, err := call(open, s.addr); err != nil || got != "role=cache" {
		t.Fatalf("cache: %q %v", got, err)
	}
	writeFile(t, s.trustFile, []byte("[{"))
	if got, _, err := call(stranger, s.addr); err == nil {
		t.Fatalf("after a bad trust file, a caller succeeded: %q", got)
	}
	if got, _, err := call(open, s.addr); err != nil || got != "role=" {
		t.Fatalf("after a bad trust file, an open connection: %q %v", got, err)
	}
	if err := os.Remove(s.trustFile); err != nil {
		t.Fatal(err)
	}
	if got, _, err := call(stranger, s.addr); err == nil {
		t.Fatalf("without a trust file, a caller succeeded: %q", got)
	}
	// A good file again.
	servicetlstest.WriteTrust(t, s.trustFile, s.stranger.Entry("cache", "cache"))
	if got, _, err := call(stranger, s.addr); err != nil || got != "role=cache" {
		t.Fatalf("after a good trust file: %q %v", got, err)
	}
}

func TestLoadIdentity(t *testing.T) {
	id := servicetlstest.New(t, "host")
	if _, err := servicetls.LoadIdentity("controller", id.KeyFile, id.CertificateFile); err == nil {
		t.Fatal("the identity of the host loads as the controller")
	}

	// The key file: its group can read it, others cannot; not a link.
	if err := os.Chmod(id.KeyFile, 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := servicetls.LoadIdentity("host", id.KeyFile, id.CertificateFile); err != nil {
		t.Fatalf("a key that the group can read: %v", err)
	}
	if err := os.Chmod(id.KeyFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := servicetls.LoadIdentity("host", id.KeyFile, id.CertificateFile); err == nil {
		t.Fatal("a key that others can read loads")
	}
	if err := os.Chmod(id.KeyFile, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "key.pem")
	if err := os.Symlink(id.KeyFile, link); err != nil {
		t.Fatal(err)
	}
	if _, err := servicetls.LoadIdentity("host", link, id.CertificateFile); err == nil {
		t.Fatal("a key through a link loads")
	}
	// The key of another identity.
	if _, err := servicetls.LoadIdentity("host", servicetlstest.New(t, "host").KeyFile, id.CertificateFile); err == nil {
		t.Fatal("a key of another certificate loads")
	}
}

func TestParseCertificate(t *testing.T) {
	k, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	certificate := func(mutate func(*x509.Certificate), public, signer any) string {
		template := servicetlstest.Template("host")
		mutate(template)
		if template.IsCA {
			template.KeyUsage |= x509.KeyUsageCertSign
		}
		return certificatePEM(servicetlstest.Sign(t, template, nil, public, signer))
	}
	mldsa87 := func(mutate func(*x509.Certificate)) string { return certificate(mutate, k.PublicKey(), k) }
	valid := mldsa87(func(*x509.Certificate) {})
	// The validity window is a separate check (ValidNow).
	for name, data := range map[string]string{
		"valid":         valid,
		"expired":       mldsa87(func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }),
		"not yet valid": mldsa87(func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Hour) }),
	} {
		c, err := servicetls.ParseCertificate("host", []byte(data))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if valid := servicetls.ValidNow(c) == nil; valid != (name == "valid") {
			t.Errorf("%s: valid now is %v", name, valid)
		}
	}
	for name, data := range map[string]string{
		"other service":     mldsa87(func(c *x509.Certificate) { c.DNSNames = []string{"cache.cuenca"} }),
		"CA":                mldsa87(func(c *x509.Certificate) { c.IsCA = true }),
		"no key usages":     mldsa87(func(c *x509.Certificate) { c.ExtKeyUsage = nil }),
		"no clientAuth":     mldsa87(func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }),
		"ECDSA key":         certificate(func(*x509.Certificate) {}, &ec.PublicKey, ec),
		"two certificates":  valid + valid,
		"not a certificate": "no",
	} {
		if _, err := servicetls.ParseCertificate("host", []byte(data)); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestTrustFile(t *testing.T) {
	a, b, h := servicetlstest.New(t, "controller"), servicetlstest.New(t, "observer"), servicetlstest.New(t, "host")
	path := filepath.Join(t.TempDir(), "trust.json")
	load := func(data []byte) (*servicetls.Receiver, error) {
		writeFile(t, path, data)
		return servicetls.NewReceiver(h.TLS, path)
	}
	if _, err := load([]byte(`[]`)); err != nil {
		t.Fatalf("empty list: %v", err)
	}
	// The role admin takes a certificate of any service.
	ok, err := load(mustJSON(t, []servicetls.Entry{a.Entry("a", "controller"), b.Entry("b", "observer"), h.Entry("d", "admin")}))
	if err != nil {
		t.Fatal(err)
	}
	role := func(c *x509.Certificate) string {
		return ok.RequestRole(&http.Request{TLS: &tls.ConnectionState{PeerCertificates: []*x509.Certificate{c}}})
	}
	if role(a.Certificate) != "controller" || role(b.Certificate) != "observer" || role(h.Certificate) != "admin" {
		t.Fatal("wrong roles")
	}
	// A certificate that is not valid now does not make the file invalid.
	if _, err := load(mustJSON(t, []servicetls.Entry{a.Entry("a", "controller"), servicetlstest.Expired(t, "host").Entry("b", "head")})); err != nil {
		t.Fatalf("expired entry: %v", err)
	}
	for name, data := range map[string][]byte{
		"duplicate certificate": mustJSON(t, []servicetls.Entry{a.Entry("a", "controller"), a.Entry("b", "admin")}),
		"duplicate name":        mustJSON(t, []servicetls.Entry{a.Entry("a", "controller"), b.Entry("a", "observer")}),
		"no role":               mustJSON(t, []servicetls.Entry{a.Entry("a", "")}),
		"name of another role":  mustJSON(t, []servicetls.Entry{a.Entry("a", "head")}),
		"not a certificate":     mustJSON(t, []servicetls.Entry{{Name: "a", Role: "admin", Certificate: "no"}}),
		"unknown field":         []byte(`[{"name":"a","role":"head","certificate":"","extra":1}]`),
		"not a list":            []byte(`null`),
	} {
		if _, err := load(data); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
