"""Service certificates for tests.

`certificate` makes a real self-signed certificate with an EC key: any openssl makes it, and the
installer reads its end of validity (servicetls.not_after). The Go services refuse it, because it is
not ML-DSA-87. `make_identity` makes a real identity with the installer's own commands; it needs
OpenSSL 3.5 or later.
"""
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "host"))
import servicetls  # noqa: E402


def certificate(service="host", label="test", days=3650):
    """A new PEM certificate with the name "<service>.cuenca", valid from now for `days` days."""
    return subprocess.run(["openssl", "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:P-256", "-nodes",
                           "-keyout", os.devnull, "-subj", "/CN=" + label.replace("/", "-"), "-days", str(days),
                           "-addext", "subjectAltName=DNS:" + servicetls.server_name(service)],
                          capture_output=True, text=True, check=True).stdout


def machines(names, control="control"):
    """A certificate record (cluster_install.CERTIFICATES) for build machines and the control node."""
    record = {name: {"host": certificate("host", name)} for name in names}
    record[control] = {service: certificate(service, control) for service in ("controller", "cache", "observer")}
    return record


def openssl():
    """An openssl program of version 3.5 or later, or None: the one on PATH, else Homebrew's on macOS."""
    candidates = [shutil.which("openssl"), "/opt/homebrew/bin/openssl"]
    try:
        prefix = subprocess.run(["brew", "--prefix", "openssl@3"], capture_output=True, text=True, timeout=30).stdout.strip()
        candidates.insert(1, prefix + "/bin/openssl")
    except (OSError, subprocess.SubprocessError):
        pass
    for candidate in candidates:
        try:
            version = subprocess.run([candidate, "version"], capture_output=True, text=True, timeout=30).stdout
        except (OSError, TypeError, subprocess.SubprocessError):
            continue
        match = re.match(r"OpenSSL (\d+)\.(\d+)\.", version)
        if match and tuple(map(int, match.groups())) >= (3, 5):
            return candidate
    return None


def make_identity(program, directory, service="host", subject="test machine host"):
    """Make a real identity with servicetls.identity_script and the given openssl; give its certificate (PEM)."""
    env = dict(os.environ, PATH=str(Path(program).parent) + os.pathsep + os.environ.get("PATH", ""))
    result = subprocess.run(["sh", "-c", servicetls.identity_script(directory, subject, service)],
                            capture_output=True, text=True, env=env, check=True)
    return result.stdout
