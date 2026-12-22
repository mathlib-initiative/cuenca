"""Mutual TLS of the Cuenca services for Python callers (go/internal/servicetls).

Each service has one ML-DSA-87 key and one self-signed certificate with the
DNS name "<service>.cuenca". There is no certificate authority. A receiver
trusts the certificates of its trust file and gives each one a role. A caller
trusts exactly the certificate of its receiver.

An identity is a pair of files (key, certificate). A trust file is a JSON list
of {"name", "role", "certificate"}. The installer takes the role from the
machine and the service that it read the certificate from, never from the
certificate.

Standard library only: the installer sends this file to a machine that has no
deployment yet.
"""
import base64
import datetime
import http.client
import json
import os
from pathlib import Path
import shlex
import ssl
import tempfile
import urllib.error
from urllib.parse import urlsplit

NAME_SUFFIX = ".cuenca"
SERVICES = ("host", "controller", "cache", "observer")
# The roles of a trust file. The role admin is the certificate of the receiver's own service.
ROLES = ("controller", "head", "cache", "observer", "admin")
# The files of an identity in its directory.
KEY_FILE = "key.pem"
CERTIFICATE_FILE = "cert.pem"
# The identity of a build machine and the trust file of its host service. `inspect` makes the identity
# once (identity_script), and no installation replaces or removes it. The units of the build user see
# /etc/cuenca at /config (UNIT_IDENTITY, UNIT_TRUST).
HOST_IDENTITY = Path("/etc/cuenca/identity")
HOST_TRUST = Path("/etc/cuenca/trust.json")
UNIT_IDENTITY = Path("/config/identity")
UNIT_TRUST = Path("/config/trust.json")
DAYS = 3650
MAX_CERTIFICATE = 64 * 1024
MAX_ANSWER = 64 * 1024 * 1024
PEM_BEGIN, PEM_END = "-----BEGIN CERTIFICATE-----", "-----END CERTIFICATE-----"


def server_name(service):
    """The DNS name in the certificate of a service."""
    if service not in SERVICES:
        raise ValueError("unknown service: %r" % (service,))
    return service + NAME_SUFFIX


# ---------------------------------------------------------------------------
# Certificates
#
# The Go services check the fields of a certificate when they load it, and the TLS handshake checks
# the rest. Python reads only the DER bytes (to compare two certificates) and the end of the validity.


def certificate_der(pem):
    """The DER bytes of exactly one PEM certificate."""
    if not isinstance(pem, str) or len(pem) > MAX_CERTIFICATE:
        raise ValueError("a certificate must be PEM text of at most %d bytes" % MAX_CERTIFICATE)
    text = pem.strip()
    if not text.startswith(PEM_BEGIN) or not text.endswith(PEM_END) or text.count(PEM_BEGIN) != 1:
        raise ValueError("not exactly one PEM certificate")
    body = "".join(text[len(PEM_BEGIN):-len(PEM_END)].split())
    try:
        return base64.b64decode(body, validate=True)
    except ValueError:
        raise ValueError("invalid PEM certificate") from None


def _element(data, offset):
    """The DER element at offset: (tag, start of the content, end)."""
    tag, length, offset = data[offset], data[offset + 1], offset + 2
    if length & 0x80:
        count = length & 0x7F
        length, offset = int.from_bytes(data[offset:offset + count], "big"), offset + count
    if offset + length > len(data):
        raise ValueError("truncated DER")
    return tag, offset, offset + length


def not_after(pem):
    """The end of the validity of a certificate (PEM), as an aware UTC datetime.

    The walk: Certificate, tbsCertificate, [version], serialNumber, signature, issuer, validity.
    """
    data = certificate_der(pem)
    try:
        offset = _element(data, _element(data, 0)[1])[1]
        if data[offset] == 0xA0:
            offset = _element(data, offset)[2]
        for _ in range(3):
            offset = _element(data, offset)[2]
        tag, start, end = _element(data, _element(data, _element(data, offset)[1])[2])
        formats = {0x17: "%y%m%d%H%M%SZ", 0x18: "%Y%m%d%H%M%SZ"}
        moment = datetime.datetime.strptime(data[start:end].decode("ascii"), formats[tag])
    except (IndexError, KeyError, ValueError, UnicodeDecodeError):
        raise ValueError("the certificate cannot be read") from None
    return moment.replace(tzinfo=datetime.timezone.utc)


# ---------------------------------------------------------------------------
# Identities


def identity_script(directory, subject, service):
    """A shell program that makes the identity of a service in directory, then prints its certificate.

    It makes the key only when it is missing, and the certificate only when it is missing. The key
    is in the seed-only format, which Go reads. A new key and a new directory are root's only (0600,
    0700, when root runs the program): the installer gives the service's group read access after
    it checks the service's account (configure.own_identity, control_install.identities). The
    certificate is public (0644) and valid for DAYS days. `subject` is the common name of the
    certificate: the cluster, the machine and the service. Remove the directory to make a new
    identity.
    """
    d = shlex.quote(str(directory))
    return ("set -eu; umask 022; mkdir -p -m 0700 %(d)s; umask 077; "
            "if ! test -s %(d)s/key.pem; then rm -f %(d)s/key.pem.new; "
            "openssl genpkey -algorithm ML-DSA-87 -provparam ml-dsa.output_formats=seed-only -out %(d)s/key.pem.new; "
            "chmod 0600 %(d)s/key.pem.new; rm -f %(d)s/cert.pem; mv %(d)s/key.pem.new %(d)s/key.pem; fi; "
            "if ! test -s %(d)s/cert.pem; then "
            "openssl req -x509 -key %(d)s/key.pem -out %(d)s/cert.pem.new -days %(days)d -subj %(subject)s "
            "-addext %(name)s -addext basicConstraints=critical,CA:FALSE "
            "-addext keyUsage=critical,digitalSignature -addext extendedKeyUsage=serverAuth,clientAuth; "
            "chmod 0644 %(d)s/cert.pem.new; mv %(d)s/cert.pem.new %(d)s/cert.pem; fi; cat %(d)s/cert.pem"
            ) % dict(d=d, days=DAYS, subject=shlex.quote("/CN=" + subject),
                     name=shlex.quote("subjectAltName=DNS:" + server_name(service)))


def identity(directory):
    """The identity (key, certificate) of the files in a directory that identity_script made."""
    return (Path(directory) / KEY_FILE, Path(directory) / CERTIFICATE_FILE)


# ---------------------------------------------------------------------------
# Trust files


def check_trust(entries):
    """Check the structure of a trust file: a list of entries, each with exactly a name, a known role and one PEM
    certificate; the names and the certificates are unique. The receiver checks the certificates when it reads
    the file."""
    if not isinstance(entries, list):
        raise ValueError("a trust file is a JSON list")
    names, certificates = set(), set()
    for entry in entries:
        if not isinstance(entry, dict) or set(entry) != {"name", "role", "certificate"}:
            raise ValueError("a trust entry has exactly the fields name, role and certificate")
        if not isinstance(entry["name"], str) or not entry["name"] or entry["name"] in names:
            raise ValueError("a trust entry needs a unique name: %r" % (entry["name"],))
        if entry["role"] not in ROLES:
            raise ValueError("unknown trust role %r of %s" % (entry["role"], entry["name"]))
        der = certificate_der(entry["certificate"])
        if der in certificates:
            raise ValueError("the certificate of %s is a duplicate" % entry["name"])
        names.add(entry["name"])
        certificates.add(der)
    return entries


def write_trust(path, entries):
    """Check a trust file (check_trust) and replace it atomically: a new file, then a rename.

    A receiver reads the file again when it changes, and it must never see a part of it. The file is
    public (0644)."""
    atomic_write(path, (json.dumps(check_trust(entries), indent=1) + "\n").encode(), 0o644)


def atomic_write(path, data, mode=0o600):
    """Write a new file beside path with its mode, then rename it to path.

    A reader sees the old file or the new one, never a part. An existing link at the path is
    replaced, never followed."""
    path = Path(path)
    fd, name = tempfile.mkstemp(prefix="." + path.name + ".", dir=path.parent)
    try:
        with os.fdopen(fd, "wb") as stream:
            os.fchmod(stream.fileno(), mode)
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.replace(name, path)
    finally:
        Path(name).unlink(missing_ok=True)


# ---------------------------------------------------------------------------
# Programs for other machines


def embedded(*names):
    """Python source that defines the modules `names` of this directory (deploy/host) from their sources.

    A program that the installer sends to a machine starts with it, so that it can use these
    modules also when the machine has no deployment, or an earlier one."""
    module = "import sys, types\n{0} = types.ModuleType('{0}')\nsys.modules['{0}'] = {0}\nexec(%r, {0}.__dict__)\n"
    return "".join(module.format(name) % (Path(__file__).resolve().parent / (name + ".py")).read_text() for name in names)


# ---------------------------------------------------------------------------
# Calls


def client_context(identity, receiver):
    """The TLS context to call one receiver: TLS 1.3, the caller's own key and certificate, and trust in
    exactly the receiver's certificate (PEM). The key exchange group is the OpenSSL default
    (X25519MLKEM768), which the receivers accept."""
    key, certificate = identity
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.minimum_version = ssl.TLSVersion.TLSv1_3
    context.load_cert_chain(str(certificate), str(key))
    context.load_verify_locations(cadata=receiver)
    # Receivers speak HTTP/1.1 only.
    context.set_alpn_protocols(["http/1.1"])
    return context


class _Connection(http.client.HTTPSConnection):
    """An HTTPS connection to an address that checks the service name and the receiver's own certificate."""

    def __init__(self, host, port, name, receiver, **options):
        super().__init__(host, port, **options)
        self._name, self._receiver = name, receiver

    def connect(self):
        http.client.HTTPConnection.connect(self)
        self.sock = self._context.wrap_socket(self.sock, server_hostname=self._name)
        # The receiver must present its certificate itself, not a certificate that its key signed.
        if self.sock.getpeercert(binary_form=True) != self._receiver:
            self.sock.close()
            raise ssl.SSLError("the receiver did not present its certificate")


def open_request(url, method="GET", body=None, *, identity, receiver, service, headers=None, timeout=30):
    """Send one request to a receiver of `service` at an https URL, and give the open response.

    `identity` is the caller's (key, certificate), `receiver` the receiver's certificate (PEM).
    `body` may be bytes or a file object, which is sent as a stream. An HTTP status of 400 or more
    raises urllib.error.HTTPError, with the receiver's explanation in its message.
    """
    parts = urlsplit(url)
    if parts.scheme != "https" or not parts.hostname or parts.username or parts.fragment:
        raise ValueError("a service URL is https://ADDRESS:PORT/PATH")
    connection = _Connection(parts.hostname, parts.port or 443, server_name(service), certificate_der(receiver),
                             context=client_context(identity, receiver), timeout=timeout)
    target = (parts.path or "/") + ("?" + parts.query if parts.query else "")
    try:
        connection.request(method, target, body=body, headers=dict(headers or {}, Connection="close"))
        response = connection.getresponse()
    except BaseException:
        connection.close()
        raise
    if response.status >= 400:
        detail = response.read(4096).decode(errors="replace").strip()
        connection.close()
        raise urllib.error.HTTPError(url, response.status, "%s: %s" % (response.reason, detail), response.headers, None)
    return response


def call(url, method="GET", value=None, **options):
    """Send one JSON request (value, or no body) and give the decoded JSON answer, or None for an empty one.

    The options are those of open_request: identity, receiver, service and timeout.
    """
    body, headers = None, {}
    if value is not None:
        body, headers = json.dumps(value).encode(), {"Content-Type": "application/json"}
    with open_request(url, method, body, headers=headers, **options) as response:
        data = response.read(MAX_ANSWER + 1)
    if len(data) > MAX_ANSWER:
        raise ValueError("the answer of %s is too large" % url)
    return json.loads(data) if data else None
