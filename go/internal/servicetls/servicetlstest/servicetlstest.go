// Package servicetlstest makes service identities, trust files and TLS
// servers for tests. It makes the keys with Go, not with OpenSSL.
package servicetlstest

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mathlib-initiative/cuenca/go/internal/servicetls"
)

// Identity is a service key and its certificate, also as files.
type Identity struct {
	TLS             tls.Certificate
	Certificate     *x509.Certificate
	PEM             string // the certificate
	KeyFile         string
	CertificateFile string
}

// Template gives the certificate template of a service: the extensions of
// the installer's certificates, valid from an hour ago for ten years.
func Template(service string) *x509.Certificate {
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	return &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "test " + service},
		DNSNames:              []string{servicetls.ServerName(service)},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
}

// Sign makes the certificate (DER) of template with the public key, signed
// by signer. A nil parent makes it self-signed.
func Sign(t testing.TB, template, parent *x509.Certificate, public, signer any) []byte {
	t.Helper()
	if parent == nil {
		parent = template
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, public, signer)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

// New makes an identity of a service ("host", "controller", ...).
func New(t testing.TB, service string) Identity {
	t.Helper()
	id := identityOf(t, Template(service))
	if _, err := servicetls.LoadIdentity(service, id.KeyFile, id.CertificateFile); err != nil {
		t.Fatal(err)
	}
	return id
}

// Expired makes an identity of a service whose certificate ended a minute
// ago. LoadIdentity refuses it.
func Expired(t testing.TB, service string) Identity {
	t.Helper()
	template := Template(service)
	template.NotAfter = time.Now().Add(-time.Minute)
	return identityOf(t, template)
}

// identityOf makes a key and its self-signed certificate of template, also as files.
func identityOf(t testing.TB, template *x509.Certificate) Identity {
	t.Helper()
	key, err := mldsa.GenerateKey(mldsa.MLDSA87())
	if err != nil {
		t.Fatal(err)
	}
	der := Sign(t, template, nil, key.PublicKey(), key)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8})
	id := Identity{PEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		KeyFile: filepath.Join(dir, "key.pem"), CertificateFile: filepath.Join(dir, "cert.pem")}
	write(t, id.KeyFile, keyPEM)
	write(t, id.CertificateFile, []byte(id.PEM))
	if id.TLS, err = tls.X509KeyPair([]byte(id.PEM), keyPEM); err != nil {
		t.Fatal(err)
	}
	id.Certificate = id.TLS.Leaf
	return id
}

// Files gives the identity files for a configuration file.
func (id Identity) Files() servicetls.IdentityFiles {
	return servicetls.IdentityFiles{Key: id.KeyFile, Certificate: id.CertificateFile}
}

// Entry gives the trust file entry of the identity with a role.
func (id Identity) Entry(name, role string) servicetls.Entry {
	return servicetls.Entry{Name: name, Role: role, Certificate: id.PEM}
}

// WriteTrust writes a trust file. A second call replaces the file.
func WriteTrust(t testing.TB, path string, entries ...servicetls.Entry) {
	t.Helper()
	if entries == nil {
		entries = []servicetls.Entry{}
	}
	data, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	next := path + ".next"
	write(t, next, data)
	if err := os.Rename(next, path); err != nil {
		t.Fatal(err)
	}
}

// Receiver writes a trust file in a new directory and gives a receiver
// with the identity and that trust.
func Receiver(t testing.TB, id Identity, entries ...servicetls.Entry) *servicetls.Receiver {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trust.json")
	WriteTrust(t, path, entries...)
	r, err := servicetls.NewReceiver(id.TLS, path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Server starts a TLS server of the receiver on loopback. The test closes
// it at its end.
func Server(t testing.TB, r *servicetls.Receiver, handler http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewUnstartedServer(handler)
	s.TLS = r.TLSConfig()
	s.Config.Protocols = new(http.Protocols) // HTTP/1.1 only
	// A test can expect a refused handshake; the server does not log it.
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	t.Cleanup(s.Close)
	return s
}

// Serve starts a TLS server of a receiver with the identity id and a trust
// file of entries (Receiver, Server).
func Serve(t testing.TB, id Identity, handler http.Handler, entries ...servicetls.Entry) *httptest.Server {
	t.Helper()
	return Server(t, Receiver(t, id, entries...), handler)
}

// Client gives an HTTP client that calls one receiver as the identity.
func Client(id Identity, service string, receiver Identity) *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: servicetls.CallerConfig(id.TLS, service, "test", []byte(receiver.PEM))}}
}

func write(t testing.TB, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}
