// Package servicetls gives the mutual TLS of the control services.
//
// Each service has one ML-DSA-87 key and one self-signed certificate. There
// is no certificate authority. A receiver trusts the certificates of its
// trust file and gives each one a role. A caller trusts exactly the
// certificate of its receiver.
package servicetls

import (
	"crypto/mldsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The services. The certificate of a service has the DNS name
// ServerName(service).
const (
	ServiceHost       = "host"
	ServiceController = "controller"
	ServiceCache      = "cache"
	ServiceObserver   = "observer"
)

// The roles of trust file entries. A receiver gives each role its routes.
const (
	RoleController = "controller" // the controller
	RoleHead       = "head"       // the head of an attempt on a peer
	RoleCache      = "cache"      // the cache service
	RoleObserver   = "observer"   // the observer
	RoleAdmin      = "admin"      // the receiver's own certificate: root programs on its machine
)

// ServerName gives the DNS name in the certificate of a service.
func ServerName(service string) string {
	return service + ".cuenca"
}

// RoleService gives the service whose certificate has a role in a trust
// file. It gives "" for the role admin, which is the certificate of the
// receiver's own service, and for an unknown role.
func RoleService(role string) string {
	switch role {
	case RoleController:
		return ServiceController
	case RoleHead:
		return ServiceHost
	case RoleCache:
		return ServiceCache
	case RoleObserver:
		return ServiceObserver
	}
	return ""
}

// IdentityFiles names the key file and the certificate file of a service in
// a configuration file.
type IdentityFiles struct {
	Key         string `json:"key"`
	Certificate string `json:"certificate"`
}

// Load reads the identity of a service (LoadIdentity).
func (f IdentityFiles) Load(service string) (tls.Certificate, error) {
	return LoadIdentity(service, f.Key, f.Certificate)
}

// LoadIdentity reads the key and the certificate of a service. The key file
// must be one PKCS#8 block in the seed-only format, and a regular file that
// others cannot read (its group can). The certificate must be a certificate
// of the service (ParseCertificate) that is valid now (ValidNow).
func LoadIdentity(service, keyFile, certFile string) (tls.Certificate, error) {
	keyPEM, err := readKey(keyFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return tls.Certificate{}, err
	}
	if _, err := onePEM(keyPEM, "PRIVATE KEY"); err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: %w", keyFile, err)
	}
	if _, err := onePEM(certPEM, "CERTIFICATE"); err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: %w", certFile, err)
	}
	// X509KeyPair also checks that the key and the certificate agree.
	identity, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s and %s: %w (make the key with "+
			"'openssl genpkey -algorithm ML-DSA-87 -provparam ml-dsa.output_formats=seed-only')", keyFile, certFile, err)
	}
	err = check(identity.Leaf)
	if err == nil {
		err = identity.Leaf.VerifyHostname(ServerName(service))
	}
	if err == nil {
		err = ValidNow(identity.Leaf)
	}
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: %w", certFile, err)
	}
	return identity, nil
}

// readKey reads a key file. It does not follow a link, and it refuses a file
// that is not regular or that others can read.
func readKey(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%s: the key must be a regular file, not a link", path)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o004 != 0 {
		return nil, fmt.Errorf("%s: the key must be a regular file that others cannot read", path)
	}
	return io.ReadAll(io.LimitReader(f, 64<<10))
}

// onePEM gives the content of data, which must be one PEM block of a type.
func onePEM(data []byte, kind string) ([]byte, error) {
	block, rest := pem.Decode(data)
	if block == nil || block.Type != kind || strings.TrimSpace(string(rest)) != "" {
		return nil, fmt.Errorf("not one PEM block %s", kind)
	}
	return block.Bytes, nil
}

// ParseCertificate reads one PEM certificate and checks that it is a
// certificate of a service: an ML-DSA-87 key, not a CA, both serverAuth and
// clientAuth, and the name ServerName(service). It does not check the
// validity window (ValidNow).
func ParseCertificate(service string, data []byte) (*x509.Certificate, error) {
	c, err := parseCertificate(data)
	if err == nil {
		err = c.VerifyHostname(ServerName(service))
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// parseCertificate is ParseCertificate without the check of the name.
func parseCertificate(data []byte) (*x509.Certificate, error) {
	der, err := onePEM(data, "CERTIFICATE")
	if err != nil {
		return nil, err
	}
	c, err := x509.ParseCertificate(der)
	if err == nil {
		err = check(c)
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}

// check checks the key, the signature and the extensions of a service
// certificate.
func check(c *x509.Certificate) error {
	if k, ok := c.PublicKey.(*mldsa.PublicKey); !ok || k.Parameters() != mldsa.MLDSA87() {
		return errors.New("the certificate key is not ML-DSA-87")
	}
	if c.SignatureAlgorithm != x509.MLDSA87 {
		return errors.New("the certificate signature is not ML-DSA-87")
	}
	if !c.BasicConstraintsValid || c.IsCA {
		return errors.New("the certificate must have basicConstraints CA:FALSE")
	}
	if !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(c.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return errors.New("the certificate must have the serverAuth and clientAuth key usages")
	}
	return nil
}

// ValidNow gives an error when the time now is outside the validity window
// of a certificate.
func ValidNow(c *x509.Certificate) error {
	if now := time.Now(); now.Before(c.NotBefore) || now.After(c.NotAfter) {
		return fmt.Errorf("the certificate is not valid now: it is valid from %s to %s",
			c.NotBefore.UTC().Format(time.DateOnly), c.NotAfter.UTC().Format(time.DateOnly))
	}
	return nil
}

// CallerConfig gives the TLS configuration to call one receiver of a
// service. It trusts only the receiver's certificate (PEM) and checks the
// name ServerName(service). Make one configuration for each receiver.
//
// When the certificate is not a certificate of the service
// (ParseCertificate) or not valid now, CallerConfig logs a warning that
// names the receiver: each call to that receiver then fails, and the other
// receivers stay available.
func CallerConfig(identity tls.Certificate, service, receiver string, certificate []byte) *tls.Config {
	c, err := ParseCertificate(service, certificate)
	if err == nil {
		// The handshake checks the window again: the receiver becomes
		// available when its certificate is valid.
		err = ValidNow(c)
	}
	if err != nil {
		slog.Warn("the receiver is unavailable until it has a new certificate", "receiver", receiver, "service", service, "cause", err)
	}
	roots := x509.NewCertPool()
	if c != nil {
		roots.AddCert(c)
	}
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		Certificates:     []tls.Certificate{identity},
		RootCAs:          roots,
		ServerName:       ServerName(service),
		CurvePreferences: []tls.CurveID{tls.SecP384r1MLKEM1024},
		// The receiver must present its certificate itself, not a
		// certificate that its key signed.
		VerifyConnection: func(cs tls.ConnectionState) error {
			if c == nil || len(cs.PeerCertificates) == 0 || !cs.PeerCertificates[0].Equal(c) {
				return errors.New("servicetls: the receiver did not present its certificate")
			}
			return nil
		},
	}
}
