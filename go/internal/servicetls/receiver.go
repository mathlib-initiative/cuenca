package servicetls

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
)

// Entry is one item of a trust file. The trust file is a JSON list of
// entries. The installer sets the role from the machine and the service that
// it read the certificate from.
type Entry struct {
	Name        string `json:"name"`        // machine or service, for messages
	Role        string `json:"role"`        // what the caller can do
	Certificate string `json:"certificate"` // PEM
}

// trust maps the SHA-256 of each certificate of a trust file to its role.
type trust map[[sha256.Size]byte]string

func loadTrust(path string) (trust, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	t, err := parseTrust(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return t, nil
}

// parseTrust reads a trust file. Each certificate must be a service
// certificate (parseCertificate) with the name of the service of its role
// (RoleService) when the role has one. A certificate that is not valid now
// does not make the file invalid: the handshake refuses it (verify), so it
// gives no role. parseTrust logs a warning for each such entry.
func parseTrust(data []byte) (trust, error) {
	var entries []Entry
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&entries); err != nil {
		return nil, err
	}
	if d.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("data after the list")
	}
	if entries == nil {
		return nil, errors.New("the trust file is not a list")
	}
	t := trust{}
	names := map[string]bool{}
	for i, e := range entries {
		if e.Name == "" || e.Role == "" {
			return nil, fmt.Errorf("entry %d: a name and a role are necessary", i)
		}
		if names[e.Name] {
			return nil, fmt.Errorf("entry %d: the name %q is a duplicate", i, e.Name)
		}
		c, err := parseCertificate([]byte(e.Certificate))
		if err == nil && RoleService(e.Role) != "" {
			err = c.VerifyHostname(ServerName(RoleService(e.Role)))
		}
		if err != nil {
			return nil, fmt.Errorf("entry %d (%s): %w", i, e.Name, err)
		}
		if err := ValidNow(c); err != nil {
			slog.Warn("a caller of the trust file has no role until it has a new certificate", "entry", e.Name, "cause", err)
		}
		sum := sha256.Sum256(c.Raw)
		if _, ok := t[sum]; ok {
			return nil, fmt.Errorf("entry %d (%s): the certificate is a duplicate", i, e.Name)
		}
		names[e.Name] = true
		t[sum] = e.Role
	}
	return t, nil
}

// Receiver accepts the callers of its trust file. It reads the trust file
// again when the file changes. A writer must replace the file atomically
// (write a new file, then rename it): the receiver finds a change by the
// inode, the modification time and the size. When the file cannot be read or
// is not valid, the trust is empty: the receiver refuses each new
// connection and gives no role.
type Receiver struct {
	identity tls.Certificate
	path     string

	mu    sync.Mutex
	seen  os.FileInfo // the trust file at the last read; nil after a stat error
	trust trust
}

// NewReceiver loads the trust file. It fails when the file is not valid.
func NewReceiver(identity tls.Certificate, trustFile string) (*Receiver, error) {
	info, err := os.Stat(trustFile)
	if err != nil {
		return nil, err
	}
	t, err := loadTrust(trustFile)
	if err != nil {
		return nil, err
	}
	return &Receiver{identity: identity, path: trustFile, seen: info, trust: t}, nil
}

// current gives the trust, and first reads the trust file again if it
// changed. It logs a fault once for each change of the file.
func (r *Receiver) current() trust {
	r.mu.Lock()
	defer r.mu.Unlock()
	info, err := os.Stat(r.path)
	if err != nil {
		info = nil
	}
	if info == nil && r.seen == nil || info != nil && r.seen != nil &&
		os.SameFile(info, r.seen) && info.ModTime().Equal(r.seen.ModTime()) && info.Size() == r.seen.Size() {
		return r.trust
	}
	r.seen = info
	if err == nil {
		r.trust, err = loadTrust(r.path)
	}
	if err != nil {
		r.trust = nil
		slog.Warn("the trust file has a fault; refuse every connection until it changes", "file", r.path, "cause", err)
	}
	return r.trust
}

// verify accepts a connection whose client presents a certificate of the
// current trust itself, valid now.
func (r *Receiver) verify(cs tls.ConnectionState) error {
	if len(cs.PeerCertificates) == 0 || r.current()[sha256.Sum256(cs.PeerCertificates[0].Raw)] == "" {
		return errors.New("servicetls: the client certificate is not in the trust file")
	}
	return ValidNow(cs.PeerCertificates[0])
}

// TLSConfig gives the server configuration: TLS 1.3, post-quantum key
// exchange, and a client certificate of the current trust file (verify).
// The configuration does not send the trusted names to the client. An
// http.Server adds h2; set its Protocols to new(http.Protocols), which is
// HTTP/1.1 only.
func (r *Receiver) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		Certificates:     []tls.Certificate{r.identity},
		ClientAuth:       tls.RequireAnyClientCert,
		VerifyConnection: r.verify,
		// A Python caller gets X25519MLKEM768 from the OpenSSL default.
		CurvePreferences: []tls.CurveID{tls.SecP384r1MLKEM1024, tls.X25519MLKEM768},
		// Each connection presents and verifies its client certificate.
		SessionTicketsDisabled: true,
	}
}

// RequestRole gives the role of the caller of an HTTP request: the role of
// its client certificate in the current trust file, or "".
func (r *Receiver) RequestRole(req *http.Request) string {
	if req.TLS == nil || len(req.TLS.PeerCertificates) == 0 {
		return ""
	}
	return r.current()[sha256.Sum256(req.TLS.PeerCertificates[0].Raw)]
}
