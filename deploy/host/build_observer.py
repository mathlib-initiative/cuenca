#!/usr/bin/env python3
"""Project the owners' read-only observation views for a dashboard, without build authority.

The observer reads no build state and holds no host or controller authority.
It calls the GET-only observation routes of each owner with mutual TLS
(servicetls): its own identity has the role observer at each owner, and it
trusts exactly the certificate of each owner.

  controller  /v1/observation/requests?limit=N or ?ids=A,B,
              /requests/ID/attempts/N/log?tail=N, /requests/ID/preparations/N/log?tail=N,
              /requests/ID/patch
  host        /v1/observation/status, /attempts/NAME/log?tail=N

For the diff of a patch build, it also reads the base files of the project's
public GitHub repository from raw.githubusercontent.com, without a credential.

The controller gives the role observer its internal observer principal. The
controller's views have "version": 2 and the hosts' "version": 1; the observer
treats a view of another version as unavailable. The controller owns every
request and its source preparation; the observer keeps the phase derivation and
its project allowlist.
"""
import argparse
from collections import OrderedDict
from concurrent.futures import ThreadPoolExecutor, wait
from datetime import datetime, timedelta, timezone
import difflib
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from http.client import HTTPException
import ipaddress
import json
import math
import os
from pathlib import Path
import re
import stat
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

import servicetls

NAME = re.compile(r'[a-z0-9][a-z0-9-]{0,53}\Z')
# A machine name of the inventory (contracts.NAME).
MACHINE = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
ATTEMPT = re.compile(r'[a-z0-9][a-z0-9-]{0,63}\Z')
COMMIT = re.compile(r'[a-f0-9]{40}\Z')
# policy.Project.RepositoryURL: https://github.com/OWNER/REPO.
REPOSITORY = re.compile(r'https://github\.com/[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_.-]{1,100}\Z', re.ASCII)
MAX_JSON = 1024 * 1024
# The local configuration includes one certificate per machine, so its
# limit is larger than the limit of one HTTP response (MAX_JSON).
MAX_CONFIG_BYTES = 4 * 1024 * 1024
TAIL_BYTES = 256 * 1024
QUEUE_LIMIT = 100
TERMINAL = {'succeeded', 'failed', 'cancelled'}
# The versions of the owners' JSON views (controller.ObservationVersion, the host's).
CONTROLLER_VERSION = 2
HOST_VERSION = 1
# Additive request fields carry only values from these fixed sets, or 'other'.
FAILURES = {'build', 'outputs', 'infrastructure', 'preparation', 'authorization'}
# workspace.TemplateMisses: why a head workspace did not start from a template.
TEMPLATE_MISSES = {'not_btrfs', 'no_match', 'snapshot_error', 'sync_error'}
REASONS = {'lost', 'executor', 'interrupted', 'setup', 'killed', 'deadline', 'source', 'revoked'}
PREPARATION_OUTCOMES = {'succeeded', 'failed', 'cancelled', 'abandoned'}
CACHE_STATES = {'pending', 'published'}
MAX_WORKERS = 64
MAX_COUNT = 2**31 - 1
STAMP = re.compile(r'(\d{4})-(\d\d)-(\d\d)T(\d\d):(\d\d):(\d\d)(\.\d{1,9})?(Z|[+-]\d\d:\d\d)\Z', re.ASCII)
USER_AGENT = 'cuenca-observer/1'
# Upstream timeouts in seconds: host status, JSON views, logs.
STATUS_SECONDS = 2
JSON_SECONDS = 5
LOG_SECONDS = 5
# Cache lifetimes in seconds.
QUEUE_TTL = 3
REQUEST_TTL = 2
LOG_TTL = 3
CLUSTER_TTL = 5
STATUS_TTL = 2
CACHE_KEYS = 32
# The diff of a patch build. The controller's patch view (ObservedPatch) is at
# most PATCH_JSON. The observer reads the base of at most DIFF_FILES files,
# each at most BASE_BYTES, within DIFF_SECONDS, and answers at most
# DIFF_ANSWER bytes of JSON, with at most DIFF_FILE_BYTES for one file's diff.
RAW_ORIGIN = 'https://raw.githubusercontent.com'
PATCH_JSON = 16 * 1024 * 1024
PATCH_ENTRIES = 2000
PATCH_CONTENT = {'text', 'binary', 'large', 'omitted'}
BASE_BYTES = 256 * 1024
BASE_SECONDS = 5
DIFF_SECONDS = 10
DIFF_FILES = 100
DIFF_LINES = 5000
# DIFF_RENDER_SECONDS bounds the rendering of all diffs; later files are omitted.
DIFF_RENDER_SECONDS = 10
DIFF_FILE_BYTES = 256 * 1024
DIFF_ANSWER = 1536 * 1024
DIFF_TTL = 60
DIFF_KEYS = 4


class Unavailable(Exception):
    """An owner gave no valid answer. The detail never reaches a client."""


class TooLarge(Unavailable):
    """An answer exceeds its bound."""


def now():
    return datetime.now(timezone.utc).isoformat()


def instant(value):
    """Return the moment of an RFC 3339 time as an aware datetime, or None for an absent, zero or malformed one.

    Go writes a zero time.Time as 0001-01-01T00:00:00Z, also with omitempty.
    """
    if not isinstance(value, str) or len(value) > 40:
        return None
    match = STAMP.match(value)
    if not match:
        return None
    year, month, day, hour, minute, second = (int(match.group(i)) for i in range(1, 7))
    zone = match.group(8)
    try:
        offset = timedelta(0)
        if zone != 'Z':
            if int(zone[4:6]) > 59:
                return None
            offset = timedelta(hours=int(zone[1:3]), minutes=int(zone[4:6])) * (1 if zone[0] == '+' else -1)
        # datetime rejects impossible dates, second 60 and offsets of 24 hours or more.
        moment = datetime(year, month, day, hour, minute, second, tzinfo=timezone(offset))
    except ValueError:
        return None
    if year < 2000:
        return None
    fraction = match.group(7)
    # A comparison needs microseconds only; the text keeps all nine digits.
    return moment + timedelta(microseconds=int((fraction[1:] + '00000')[:6])) if fraction else moment


def stamp(value):
    """Return an RFC 3339 time unchanged, or None for an absent, zero or malformed one."""
    # The fraction keeps its digits: Go writes up to nine.
    return value if instant(value) is not None else None


def latest(*values):
    """Return the latest valid time of values by its moment, not its text, or None."""
    known = [(instant(v), v) for v in values if instant(v) is not None]
    return max(known, key=lambda item: item[0])[1] if known else None


def enum(value, allowed):
    """Return a value of the fixed set, 'other' for another string, or None. Never free text."""
    if not isinstance(value, str) or not value:
        return None
    return value if value in allowed else 'other'


def host_name(value):
    """Return a recorded host name that matches the name rule, or None.

    The name rule allows no free text. A host that left the fleet keeps its name.
    """
    return value if isinstance(value, str) and MACHINE.fullmatch(value) else None


def flag(value):
    return value if type(value) is bool else None


def count(value, limit=65536):
    return value if type(value) is int and 0 <= value <= limit else None


def reservation(attempt):
    """Return the (machine, slots) reservations of a controller attempt view.

    Raise ValueError or TypeError for an invalid view.
    """
    slots = attempt.get('worker_slots', 0)
    if type(slots) is not int or not 0 <= slots <= 65536:
        raise ValueError('invalid reservation slots')
    workers = attempt.get('workers') or []
    if not isinstance(workers, list) or len(workers) > 1024:
        raise ValueError('invalid worker list')
    by_host = attempt.get('worker_slots_by_host') or {}
    if not isinstance(by_host, dict) or (by_host and (
            slots or set(by_host) != set(workers) or
            any(type(n) is not int or not 1 <= n <= 1024 for n in by_host.values()))):
        raise ValueError('invalid reservation slots by host')
    return [(name, by_host.get(name, slots)) for name in workers]


def cleanup_state(attempt, result):
    """Return how the cleanup of an attempt is known to have ended, or None."""
    receipt = attempt.get('cleanup_reconciliation')
    # The controller accepts a receipt only for its attempt and with a verification time.
    if isinstance(receipt, dict) and receipt.get('attempt') == attempt.get('name') and stamp(receipt.get('verified_at')):
        return 'reconciled'
    if result.get('cleanup') is True:
        return 'done'
    if result.get('cleanup') is False:
        return 'unconfirmed'
    return None


def publication(controller, attempt, terminal):
    """Project the cache publication of the last attempt from the owner's problem booleans."""
    cache = controller.get('cache')
    cache = cache if isinstance(cache, dict) else None
    if cache is not None and cache.get('state') is not None:
        state = enum(cache.get('state'), CACHE_STATES)
    elif attempt.get('cache_preparation_pending') is True:
        state = 'preparing'
    elif attempt.get('publish') is not True:
        # The controller decides which attempts publish; a patch build does not.
        state = 'not_applicable'
    elif terminal or attempt.get('outcome'):
        state = 'none'
    else:
        state = None
    # While finalizing, a record problem is a failed cache step, for example
    # evidence preservation. After the end it describes the build.
    problem = (attempt.get('cache_preparation_problem') is True or (cache or {}).get('problem') is True
               or (controller.get('state') == 'finalizing' and controller.get('problem') is True))
    return dict(state=state, problem=problem,
                deferred_at=stamp(attempt.get('cache_publication_deferred_at')),
                deadline=stamp(attempt.get('cache_publication_deadline')),
                recovery_required=attempt.get('head_recovery_required') is True)


def repository(value):
    """The project's GitHub repository URL, or None."""
    if not isinstance(value, str) or not REPOSITORY.match(value) or value.rsplit('/', 1)[1] in ('.', '..'):
        return None
    return value


def patch_path(value):
    """A patch path, by the controller's rule (prep safePath): relative and clean,
    without a backslash, colon, NUL, carriage return, line feed or tab."""
    if not isinstance(value, str) or not value or value.startswith('/') or any(c in '\\:\x00\r\n\t' for c in value):
        return False
    return all(part not in ('', '.', '..') for part in value.split('/'))


def source_text(data):
    """Decode file bytes that the diff shows as text (ObservedPatchFile "text"), or None."""
    try:
        text = data.decode('utf-8')
    except UnicodeDecodeError:
        return None
    if any(ord(c) < 0x20 and c not in '\t\n\f\r' or c == '\x7f' for c in text):
        return None
    return text


def text_lines(text):
    """The lines of a text as Git splits them: at line feeds only, each with its end."""
    if text is None:
        return []
    lines = text.split('\n')
    return [line + '\n' for line in lines[:-1]] + ([lines[-1]] if lines[-1] else [])


def unified(path, old, new):
    """A unified diff of two texts, as Git shows it: /dev/null for an absent side,
    "\\ No newline at end of file" after a last line without one, and a carriage
    return at a line end shown as \u240d."""
    out = []
    for i, line in enumerate(difflib.unified_diff(text_lines(old), text_lines(new),
                                                  '/dev/null' if old is None else 'a/' + path,
                                                  '/dev/null' if new is None else 'b/' + path, lineterm='')):
        if i < 2 or (line.startswith('@@ ') and not line.endswith('\n')):
            out.append(line)
        elif line.endswith('\n'):
            line = line[:-1]
            out.append(line[:-1] + '\u240d' if line.endswith('\r') else line)
        else:
            out.append(line[:-1] + '\u240d' if line.endswith('\r') else line)
            out.append('\\ No newline at end of file')
    return '\n'.join(out)


def encoded(value):
    """The size of a value in the observer's JSON answer."""
    return len(json.dumps(value, ensure_ascii=True, separators=(',', ':')))


def bounded_diff(text, limit):
    """Cut a diff at a line end so that its JSON text has at most limit bytes: (text, cut)."""
    if encoded(text) <= limit:
        return text, False
    size, kept = 2, []
    for line in text.split('\n'):
        size += encoded(line) - 2 + 2
        if size > limit:
            break
        kept.append(line)
    return '\n'.join(kept), True


def preparation_view(value):
    """Return the controller's current source preparation of a request, or None. Never free text."""
    if not isinstance(value, dict):
        return None
    machine = value.get('machine')
    return dict(number=count(value.get('number'), 100), outcome=enum(value.get('outcome'), PREPARATION_OUTCOMES),
                reason=enum(value.get('reason'), {'source', 'infrastructure'}), placed=stamp(value.get('placed')),
                ended=stamp(value.get('ended')), reused=flag(value.get('reused')),
                machine=host_name(machine))


def phase(controller, attempts):
    """Return (phase, phase_since, waiting) from the controller's view.

    The controller owns the source preparation: 'source_queued' waits for a
    preparation place, 'preparing' follows the last preparation, and 'queued'
    holds a prepared source until a head takes it. A confirmed start proves
    that the head took the build, not that Lake compiles: the 'running'
    phase covers the workspace setup and the build.
    """
    state = controller.get('state')
    last = attempts[-1] if attempts else None
    preparation = controller.get('preparation')
    preparation = preparation if isinstance(preparation, dict) else {}
    if state == 'preparing':
        return 'preparing', stamp(preparation.get('placed')), None
    if state == 'queued':
        # The wait began at the latest of the arrival, the preparation end and the attempt end.
        since = latest(controller.get('submitted'), preparation.get('ended'), last.get('ended') if last else None)
        if preparation.get('outcome') != 'succeeded':
            # No preparation yet, or the last one gave no source: the controller prepares again.
            return 'source_queued', since, 'preparation'
        blocked = controller.get('blocked_reason')
        return 'queued', since, 'placement' if not blocked else enum(blocked, {'cache_backpressure'})
    if state == 'running' and last is not None and not last.get('outcome'):
        if stamp(last.get('seen')):
            return 'collecting', stamp(last.get('seen')), None
        if last.get('confirmed') is True:
            return 'running', stamp(last.get('started')), None
        return 'starting', stamp(last.get('placed')), None
    if state == 'finalizing' and last is not None:
        cache = controller.get('cache')
        waiting = 'publisher' if isinstance(cache, dict) and cache.get('state') == 'pending' else None
        return 'finalizing', stamp(last.get('seen')), waiting
    if state in TERMINAL:
        return 'done', stamp(controller.get('ended')), None
    return 'unknown', None, None


def progress_view(value):
    """Return the coordinator progress of an attempt with checked counts, or None."""
    if not isinstance(value, dict):
        return None

    def group(item):
        if not isinstance(item, dict):
            return None
        counts = {key: item.get(key) for key in ('workers', 'capacity', 'assigned', 'jobs_done')}
        if any(type(n) is not int or not 0 <= n <= MAX_COUNT for n in counts.values()):
            return None
        return counts
    return dict(observed_at=stamp(value.get('observed_at')), stale=flag(value.get('stale')),
                head=group(value.get('head')), workers=group(value.get('workers')))


HOST_COUNTS = ('jobs', 'bytes_from_head', 'bytes_from_peers', 'bytes_to_head', 'transfer_ms', 'run_ms')


def hosts_view(value):
    """Return the job sums of an attempt's hosts with checked counts, or None.

    A name that fails the name rule, or the jobs of workers without a host, has the name None.
    """
    if not isinstance(value, list) or len(value) > MAX_WORKERS + 2:
        return None
    hosts = []
    for item in value:
        if not isinstance(item, dict):
            return None
        counts = {key: item.get(key) for key in HOST_COUNTS}
        if any(type(n) is not int or not 0 <= n <= 2**53 for n in counts.values()):
            return None
        hosts.append(dict(name=host_name(item.get('name')), **counts))
    return hosts


def host_view(value):
    """Return the whole-machine totals of a host status, or None. Each value can be None."""
    if not isinstance(value, dict):
        return None
    cpus = value.get('cpus')
    load = value.get('load1')
    if type(load) not in (int, float) or not math.isfinite(load) or not 0 <= load <= 1e6:
        load = None

    def size(key):
        number = value.get(key)
        return number if type(number) is int and 0 <= number < 2**63 else None
    return dict(cpus=cpus if type(cpus) is int and 1 <= cpus <= 65536 else None, load1=load,
                memory_total_bytes=size('memory_total_bytes'), memory_available_bytes=size('memory_available_bytes'))


def safe_open(path):
    """Open a regular file through directories that cannot redirect the read."""
    path = Path(path)
    if not path.is_absolute() or '..' in path.parts:
        raise ValueError('invalid local path')
    directory = os.open('/', os.O_RDONLY | os.O_DIRECTORY)
    try:
        for part in path.parts[1:-1]:
            child = os.open(part, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=directory)
            os.close(directory)
            directory = child
        fd = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=directory)
        stream = os.fdopen(fd, 'rb')
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            stream.close()
            raise ValueError('local input is not a regular file')
        return stream
    finally:
        os.close(directory)


def read_json(path):
    with safe_open(path) as stream:
        if os.fstat(stream.fileno()).st_size > MAX_CONFIG_BYTES:
            raise ValueError('record exceeds bound')
        data = stream.read(MAX_CONFIG_BYTES + 1)
    if len(data) > MAX_CONFIG_BYTES:
        raise ValueError('record exceeds bound')
    value = json.loads(data)
    if not isinstance(value, dict):
        raise ValueError('invalid record')
    return value


def systemd_credential(path, info):
    """True for a credential that systemd gives a DynamicUser service: mode 0440 exactly,
    owned by root or the service user, directly in its protected $CREDENTIALS_DIRECTORY."""
    directory = os.environ.get('CREDENTIALS_DIRECTORY')
    if not directory or Path(path).parent != Path(directory):
        return False
    parent = os.lstat(directory)
    return (Path(directory).resolve() == Path(directory) and stat.S_ISDIR(parent.st_mode)
            and parent.st_uid in (0, os.geteuid()) and not parent.st_mode & 0o027
            and info.st_uid in (0, os.geteuid()) and stat.S_IMODE(info.st_mode) == 0o440)


def token(path):
    with safe_open(path) as stream:
        info = os.fstat(stream.fileno())
        if (info.st_mode & 0o077 and not systemd_credential(path, info)) or info.st_size > 4096:
            raise ValueError('credential must be a private bounded file')
        value = stream.read(4097).decode().strip()
    if len(value) < 32 or len(value) > 4096 or any(ord(c) < 33 or ord(c) > 126 for c in value):
        raise ValueError('invalid credential')
    return value


def private_origin(value, what):
    """Check an explicit private https://IPv4:port origin without path or credentials."""
    url = urllib.parse.urlsplit(value) if isinstance(value, str) else None
    try:
        address = ipaddress.IPv4Address(url.hostname) if url is not None and url.hostname else None
        port = url.port if url is not None else None
    except ValueError:
        address = port = None
    if (url is None or url.scheme != 'https' or address is None or not address.is_private or address.is_unspecified
            or not port or url.username or url.password or url.path or url.query or url.fragment):
        raise ValueError(what + ' requires an explicit private origin')
    return value


def unredirected(path, what):
    if not isinstance(path, str) or not Path(path).is_absolute() or Path(path).resolve() != Path(path):
        raise ValueError(what + ' path must not redirect')


# token_file is the dashboard's bearer token; identity is the observer's key and certificate (files);
# controller and each machine have the URL and the certificate of an owner.
FIELDS = {'listen', 'token_file', 'projects', 'identity', 'controller', 'machines'}


def owner(value, fields, what):
    """Check an owner: exact fields, a private HTTPS origin and one PEM certificate."""
    if not isinstance(value, dict) or set(value) != fields:
        raise ValueError('invalid ' + what)
    private_origin(value['url'], what)
    try:
        servicetls.certificate_der(value['certificate'])
    except ValueError as error:
        raise ValueError('the certificate of the %s: %s' % (what, error)) from None
    return value


def validate(config):
    if not isinstance(config, dict) or set(config) != FIELDS:
        raise ValueError('invalid observer configuration')
    address, port = config['listen'].rsplit(':', 1)
    ip = ipaddress.IPv4Address(address)
    if not ip.is_private or ip.is_unspecified or not 1024 <= int(port) <= 65535:
        raise ValueError('observer requires a private explicit listener')
    owner(config['controller'], {'url', 'certificate'}, 'controller API')
    projects = config['projects']
    if (not isinstance(projects, list) or not projects
            or any(not isinstance(p, str) or not NAME.fullmatch(p) for p in projects)):
        raise ValueError('invalid project allowlist')
    unredirected(config['token_file'], 'observer credential')
    identity = config['identity']
    if not isinstance(identity, dict) or set(identity) != {'key', 'certificate'} or identity['key'] == identity['certificate']:
        raise ValueError('the observer identity names a key file and a certificate file')
    for path in identity.values():
        unredirected(path, 'observer identity')
    machines = config['machines']
    if not isinstance(machines, list):
        raise ValueError('invalid machine list')
    names = set()
    for machine in machines:
        owner(machine, {'name', 'role', 'url', 'certificate'}, 'machine')
        if not MACHINE.fullmatch(str(machine['name'])) or machine['name'] in names or machine['role'] not in ('head', 'worker'):
            raise ValueError('invalid machine')
        names.add(machine['name'])
    return config


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Flight:
    __slots__ = ('lock', 'time', 'value', 'failure', 'users')

    def __init__(self):
        self.lock = threading.Lock()
        self.time = None
        self.value = None
        self.failure = None
        # Callers that hold this entry: they compute it or wait for it.
        self.users = 0


class Flights:
    """A bounded keyed single-flight cache.

    The table lock guards only the table; no caller holds it during I/O. Each key
    has its own lock, held while one caller computes the value. Equal requests
    wait for that caller and share its answer; different keys never wait on each
    other. A failure is kept for the same lifetime as a value. Only an entry that
    no caller holds leaves the table, so a key is never computed twice at once.
    When every entry is held, a new key is unavailable for now.
    """

    def __init__(self, size=CACHE_KEYS):
        self.size = size
        self.lock = threading.Lock()
        self.entries = OrderedDict()

    def get(self, key, ttl, compute):
        with self.lock:
            entry = self.entries.get(key)
            if entry is None:
                if len(self.entries) >= self.size:
                    idle = next((name for name, held in self.entries.items() if not held.users), None)
                    if idle is None:
                        raise Unavailable()
                    del self.entries[idle]
                entry = self.entries[key] = Flight()
            self.entries.move_to_end(key)
            entry.users += 1
        try:
            with entry.lock:
                if entry.time is not None and time.monotonic() - entry.time < ttl:
                    if entry.failure is not None:
                        raise entry.failure()
                    return entry.value
                try:
                    value, failure = compute(), None
                except FileNotFoundError:
                    value, failure = None, FileNotFoundError
                except (Unavailable, OSError, ValueError, TypeError, KeyError, AttributeError, HTTPException):
                    value, failure = None, Unavailable
                entry.time, entry.value, entry.failure = time.monotonic(), value, failure
                if failure is not None:
                    raise failure()
                return value
        finally:
            with self.lock:
                entry.users -= 1


class Observer:
    def __init__(self, config, opener=None, connect=None):
        """`opener` reaches GitHub, without a credential; `connect` an owner (connect_owner)."""
        self.config = validate(config)
        dashboard = token(config['token_file'])
        self.authorization = hashlib.sha256(('Bearer ' + dashboard).encode()).digest()
        self.identity = (Path(config['identity']['key']), Path(config['identity']['certificate']))
        self.opener = opener or urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        self.connect = connect or self.connect_owner
        self.machines = config['machines']
        # The receiver of the controller's calls: its service and its certificate.
        self.controller_owner = ('controller', config['controller']['certificate'])
        self.flights = Flights()
        # Diffs are large and change only with the base availability; few are kept.
        self.diffs = Flights(DIFF_KEYS)

    def authenticate(self, header):
        return hmac.compare_digest(self.authorization, hashlib.sha256(header.encode()).digest())

    # Owner calls

    def connect_owner(self, url, receiver, headers, timeout):
        """Send a GET to an owner with the observer's identity; give the open response.

        `receiver` is the owner's service and certificate. The TLS context trusts exactly that
        certificate (servicetls.open_request). An HTTP status of 400 or more raises urllib.error.HTTPError.
        """
        service, certificate = receiver
        return servicetls.open_request(url, identity=self.identity, receiver=certificate, service=service,
                                       headers=headers, timeout=timeout)

    def fetch(self, url, receiver, timeout, limit):
        """GET one bounded answer: (body, headers). A 404 is FileNotFoundError; other failures Unavailable.

        `receiver` is the service and the certificate of an owner (connect). None is GitHub, which the
        opener reaches without a credential."""
        headers = {'Accept-Encoding': 'identity', 'User-Agent': USER_AGENT}
        try:
            if receiver is None:
                opened = self.opener.open(urllib.request.Request(url, headers=headers), timeout=timeout)
            else:
                opened = self.connect(url, receiver, headers, timeout)
            with opened as response:
                length = response.headers.get('Content-Length')
                if length is not None and not length.isdecimal():
                    raise Unavailable()
                if length is not None and int(length) > limit:
                    raise TooLarge()
                deadline = time.monotonic() + 2 * timeout
                data = b''
                while True:
                    chunk = response.read(min(65536, limit + 1 - len(data)))
                    if not chunk:
                        break
                    data += chunk
                    if len(data) > limit:
                        raise TooLarge()
                    if time.monotonic() > deadline:
                        raise Unavailable()
                if length is not None and len(data) != int(length):
                    raise Unavailable()
                return data, response.headers
        except urllib.error.HTTPError as exc:
            exc.close()
            if exc.code == 404:
                raise FileNotFoundError() from None
            raise Unavailable() from None
        except (OSError, HTTPException, ValueError, AttributeError):
            raise Unavailable() from None

    def owner_json(self, url, receiver, timeout=JSON_SECONDS, version=HOST_VERSION, limit=MAX_JSON):
        data, _ = self.fetch(url, receiver, timeout, limit)
        try:
            value = json.loads(data)
        except ValueError:
            raise Unavailable() from None
        if not isinstance(value, dict) or type(value.get('version')) is not int or value['version'] != version:
            raise Unavailable()
        return value

    def owner_log(self, url, receiver):
        data, headers = self.fetch(url, receiver, LOG_SECONDS, TAIL_BYTES)
        truncated = headers.get('Cuenca-Log-Truncated')
        if truncated not in ('true', 'false'):
            raise Unavailable()
        return data, truncated == 'true'

    def request_view(self, value, name=None):
        """Check one controller view. A foreign or mismatched request is FileNotFoundError."""
        request = value.get('request') if isinstance(value, dict) else None
        if (not isinstance(request, dict) or not isinstance(request.get('request_id'), str)
                or not NAME.fullmatch(request['request_id']) or (name is not None and request['request_id'] != name)
                or request.get('project') not in self.config['projects']):
            raise FileNotFoundError()
        if not COMMIT.fullmatch(str(request.get('commit', ''))) or type(value.get('sequence')) is not int:
            raise ValueError('invalid controller view')
        return value

    def controller_views(self, query, limit):
        """The controller views of one observation query; the controller omits unknown and foreign requests."""
        value = self.owner_json(self.config['controller']['url'] + '/v1/observation/requests?' + query, self.controller_owner,
                                version=CONTROLLER_VERSION)
        items = value.get('requests')
        if not isinstance(items, list) or len(items) > limit:
            raise Unavailable()
        return items

    def controller_request(self, name):
        """The checked controller view of one request; FileNotFoundError when the controller has none for us."""
        for item in self.controller_views('ids=' + name, 1):
            request = item.get('request') if isinstance(item, dict) else None
            if isinstance(request, dict) and request.get('request_id') == name:
                return self.request_view(item, name)
        raise FileNotFoundError()

    def status(self, machine):
        """The observation status of one machine, shared by the cluster and the request views."""
        return self.flights.get('status:' + machine['name'], STATUS_TTL, lambda: self.owner_json(
            machine['url'] + '/v1/observation/status', ('host', machine['certificate']), STATUS_SECONDS, HOST_VERSION))

    # Join and projection

    def project(self, controller):
        """Project one checked controller view."""
        request = controller['request']
        targets = request.get('targets') or []
        if not isinstance(targets, list) or len(targets) > 256 or any(not isinstance(t, str) or len(t) > 1024 for t in targets):
            raise ValueError('invalid target list')
        # The arrival is the controller's submission time. The sequence only orders the queue.
        view = dict(id=request['request_id'], project=request['project'], commit=request['commit'],
                    repository=repository(request.get('repository')), patch=bool(request.get('patch')),
                    standalone_commit=request.get('standalone_commit') is True and request.get('patch') == '',
                    targets=targets, state=controller.get('state', 'unknown'), arrival=stamp(controller.get('submitted')),
                    attempts=[])
        if not isinstance(view['state'], str) or len(view['state']) > 32:
            raise ValueError('invalid state')
        view.update(outcome=None, ended=stamp(controller.get('ended')), failure=None, failure_reason=None, retryable=None,
                    cancel_requested=flag(controller.get('cancel_requested', False)), publication=None,
                    preparation=preparation_view(controller.get('preparation')))
        if view['state'] in TERMINAL:
            view['outcome'] = view['state']
        if view['state'] == 'failed':
            view.update(failure=enum(controller.get('failure'), FAILURES),
                        failure_reason=enum(controller.get('reason'), REASONS),
                        retryable=flag(controller.get('retryable', False)))
        attempts = controller.get('attempts') or []
        if not isinstance(attempts, list) or len(attempts) > 100:
            raise ValueError('invalid attempt list')
        for attempt in attempts:
            if not isinstance(attempt, dict) or not ATTEMPT.fullmatch(str(attempt.get('name', ''))):
                raise ValueError('invalid attempt')
            result = attempt.get('result') or {}
            if not isinstance(result, dict):
                raise ValueError('invalid result')
            for key in ('started', 'ended', 'outcome'):
                if attempt.get(key) is not None and (not isinstance(attempt[key], str) or len(attempt[key]) > 128):
                    raise ValueError('invalid attempt field')
            if (result.get('remote_jobs') is not None and (type(result['remote_jobs']) is not int or result['remote_jobs'] < 0)
                    or result.get('cleanup') is not None and type(result['cleanup']) is not bool):
                raise ValueError('invalid result field')
            view['attempts'].append(dict(name=attempt['name'], started=stamp(attempt.get('started')),
                ended=stamp(attempt.get('ended')), outcome=attempt.get('outcome') or None,
                jobs=result.get('remote_jobs'), cleanup=result.get('cleanup'),
                **self.attempt_facts(attempt, result)))
        if attempts:
            view['publication'] = publication(controller, attempts[-1], view['state'] in TERMINAL)
        view['phase'], view['phase_since'], view['waiting'] = phase(controller, attempts)
        return view

    @staticmethod
    def attempt_facts(attempt, result):
        """Project the additive attempt fields. Malformed optional values become None.

        Machine names appear when they match the name rule, also after the host left the fleet.
        Worker slots are the allocation in the attempt record. They are neither
        the capacity held now nor running jobs.
        """
        try:
            reserved = reservation(attempt)[:MAX_WORKERS]
            workers = [dict(name=host_name(name), slots=count(slots))
                       for name, slots in reserved]
        except (ValueError, TypeError):
            workers = None
        machine = attempt.get('machine')
        deferred = attempt.get('cleanup_deferred_workers') or []
        template = result.get('template')
        return dict(placed=stamp(attempt.get('placed')), seen=stamp(attempt.get('seen')),
                    confirmed=flag(attempt.get('confirmed', False)),
                    build_state=enum(result.get('state'), TERMINAL),
                    failure=enum(attempt.get('failure'), FAILURES),
                    failure_reason=enum(attempt.get('reason'), REASONS),
                    head=host_name(machine),
                    head_slots=count(attempt.get('head_worker_slots')),
                    workers=workers, late_workers=count(attempt.get('late_workers', 0), MAX_WORKERS),
                    hosts=hosts_view(attempt.get('hosts')),
                    # The attempt whose sealed head workspace this build started from, or why it started empty.
                    template=template if isinstance(template, str) and ATTEMPT.fullmatch(template) else None,
                    template_miss=enum(result.get('template_miss'), TEMPLATE_MISSES),
                    cleanup_state=cleanup_state(attempt, result),
                    cleanup_deferred_hosts=len(deferred) if isinstance(deferred, list) and len(deferred) <= 1024 else None)

    # Views

    def snapshot(self):
        """The newest requests with their controller views, shared by the queue and the cluster."""
        return self.flights.get('queue', QUEUE_TTL, self.compute_snapshot)

    def compute_snapshot(self):
        items = self.controller_views('limit=' + str(QUEUE_LIMIT), QUEUE_LIMIT)
        errors = False
        ordered, reservations = [], {}
        for item in items:
            try:
                controller = self.request_view(item)
                view = self.project(controller)
            except FileNotFoundError:
                continue
            except (ValueError, TypeError, KeyError, AttributeError):
                errors = True
                continue
            ordered.append((controller['sequence'], view))
            if view['state'] in TERMINAL or not controller.get('attempts'):
                continue
            last = controller['attempts'][-1]
            if last.get('outcome'):
                continue
            try:
                for machine, slots in reservation(last):
                    reservations.setdefault(machine, []).append((last['name'], slots))
            except (ValueError, TypeError):
                continue
        # Newest first by the controller's arrival sequence, never by a time text.
        ordered.sort(key=lambda entry: (entry[0], entry[1]['id']), reverse=True)
        view = dict(updated_at=now(), requests=[view for _, view in ordered])
        if errors:
            view['error'] = 'Some request records are unavailable.'
        return view, reservations

    def queue(self):
        return self.snapshot()[0]

    def request(self, name):
        """Project one request, also after it leaves the bounded queue view, with its coordinator progress."""
        if not isinstance(name, str) or not NAME.fullmatch(name):
            raise FileNotFoundError()

        def compute():
            controller = self.controller_request(name)
            view = self.project(controller)
            view['progress'] = self.progress(controller, view)
            return dict(updated_at=now(), request=view)
        return self.flights.get('request:' + name, REQUEST_TTL, compute)

    def progress(self, controller, view):
        """The progress snapshot of the running last attempt from its head, or None. Never fails the request."""
        if view['state'] in TERMINAL or not controller.get('attempts'):
            return None
        last = controller['attempts'][-1]
        machine = next((m for m in self.machines if m['name'] == last.get('machine')), None)
        if machine is None or last.get('outcome'):
            return None
        try:
            attempts = self.status(machine).get('attempts')
            if not isinstance(attempts, list):
                return None
            entry = next((a for a in attempts if isinstance(a, dict) and a.get('name') == last['name']), None)
            return progress_view(entry.get('progress')) if entry is not None else None
        except (Unavailable, FileNotFoundError):
            return None

    def cluster(self):
        return self.flights.get('cluster', CLUSTER_TTL, self.compute_cluster)

    def compute_cluster(self):
        try:
            queue, reservations = self.snapshot()
        except (Unavailable, FileNotFoundError):
            queue, reservations = dict(requests=[]), {}
        allowed = {a['name'] for request in queue['requests'] for a in request['attempts']}

        def sample(machine):
            view = dict(name=machine['name'], role=machine['role'], state='unreachable', attempts=[],
                        allocated_slots=None, max_slots=None, oom_retries=None, memory_waits=None,
                        free_bytes=None, total_bytes=None, revision=None, observed_at=None, host=None)
            try:
                status = self.status(machine)

                def number(key, nullable=False):
                    value = status.get(key)
                    if nullable and value is None:
                        return None
                    if type(value) is not int or not 0 <= value < 2**64:
                        raise ValueError('invalid host count')
                    return value
                workers = status.get('workers') or []
                attempts = status.get('attempts') or []
                if not isinstance(workers, list) or len(workers) > 64 or not isinstance(attempts, list) or len(attempts) > 64:
                    raise ValueError('invalid host processes')
                attempts_seen = set()
                slots = 0
                serving = False
                for worker in workers:
                    value = worker['slots']
                    if type(value) is not int or not 0 <= value <= 65536:
                        raise ValueError('invalid worker slots')
                    slots += value
                    if worker.get('attempt') in allowed:
                        attempts_seen.add(worker['attempt'])
                    serving = serving or worker.get('state') == 'running'
                reserved = reservations.get(machine['name'], [])
                attempts_seen.update(name for name, _ in reserved if name in allowed)
                state = 'serving' if serving else 'preparing' if workers or reserved else 'available'
                if machine['role'] == 'head' and attempts:
                    state = 'coordinating'
                    for attempt in attempts:
                        if attempt.get('name') in allowed:
                            attempts_seen.add(attempt['name'])
                        if attempt.get('state') == 'starting':
                            state = 'preparing'
                maximum = number('max_slots')
                if machine['role'] == 'head' and type(status.get('head_worker_slots')) is int:
                    maximum = status['head_worker_slots']
                revision = status.get('revision')
                if not isinstance(revision, str) or not re.fullmatch(r'[a-f0-9]{7,64}', revision):
                    revision = None
                view.update(state=state, attempts=sorted(attempts_seen), allocated_slots=max(slots, sum(n for _, n in reserved)),
                            max_slots=maximum, oom_retries=number('oom_retries', True), memory_waits=number('memory_waits', True),
                            free_bytes=number('free_bytes', True), total_bytes=number('total_bytes', True),
                            revision=revision, observed_at=stamp(status.get('observed_at')), host=host_view(status.get('host')))
            except (Unavailable, FileNotFoundError, ValueError, TypeError, KeyError, AttributeError):
                view.update(state='unreachable', attempts=[], allocated_slots=None, max_slots=None, oom_retries=None,
                            memory_waits=None, free_bytes=None, total_bytes=None, revision=None, observed_at=None, host=None)
                view['error'] = 'Host status is unavailable.'
            return view
        if not self.machines:
            return dict(updated_at=now(), machines=[])
        with ThreadPoolExecutor(max_workers=min(8, len(self.machines))) as pool:
            machines = list(pool.map(sample, self.machines))
        return dict(updated_at=now(), machines=machines)

    def log(self, name):
        if not isinstance(name, str) or not NAME.fullmatch(name):
            raise FileNotFoundError()
        return self.flights.get('log:' + name, LOG_TTL, lambda: self.compute_log(name))

    def compute_log(self, name):
        controller = self.controller_request(name)
        projected = self.project(controller)
        view = dict(request_id=name, attempt=None, phase=projected['state'], text='',
                    truncated=False, updated_at=now())
        try:
            attempts = controller.get('attempts') or []
            tail = '?tail=' + str(TAIL_BYTES)
            preparation = projected['preparation'] or {}
            # A preparation placed after the last attempt (the source moved) is the request's latest step.
            placed = instant(preparation.get('placed'))
            attempt_placed = instant(attempts[-1].get('placed')) if attempts else None
            moved = placed is not None and attempt_placed is not None and placed > attempt_placed
            if attempts and not moved:
                last = attempts[-1]
                view['attempt'] = last['name']
                machine = next((m for m in self.machines if m['name'] == last.get('machine')), None)
                if not last.get('outcome') and projected['state'] not in TERMINAL:
                    # A running attempt's log is on its head; the controller has it after the attempt.
                    if machine is None:
                        raise Unavailable()
                    data, truncated = self.owner_log(machine['url'] + '/v1/observation/attempts/' + last['name'] + '/log' + tail,
                                                     ('host', machine['certificate']))
                else:
                    data, truncated = self.owner_log(self.config['controller']['url'] + '/v1/observation/requests/' + name
                                                     + '/attempts/' + str(len(attempts)) + '/log' + tail, self.controller_owner)
            else:
                # Before an attempt, the log is the diagnostic of the last source preparation once it ended.
                number = preparation.get('number')
                if number is None:
                    raise FileNotFoundError()
                data, truncated = self.owner_log(self.config['controller']['url'] + '/v1/observation/requests/' + name
                                                 + '/preparations/' + str(number) + '/log' + tail, self.controller_owner)
            view.update(text=data.decode('utf-8', errors='replace'), truncated=truncated)
        except (Unavailable, FileNotFoundError):
            view['error'] = 'Logs are not available yet.'
        return view

    # Diff of a patch build

    def diff(self, name):
        if not isinstance(name, str) or not NAME.fullmatch(name):
            raise FileNotFoundError()
        return self.diffs.get('diff:' + name, DIFF_TTL, lambda: self.compute_diff(name))

    def patch_view(self, name, commit):
        """The controller's checked patch view of one request: (files, deleted)."""
        value = self.owner_json(self.config['controller']['url'] + '/v1/observation/requests/' + name + '/patch',
                                self.controller_owner, version=CONTROLLER_VERSION, limit=PATCH_JSON)
        files, deleted = value.get('files'), value.get('deleted')
        if (value.get('base') != commit or not isinstance(files, list) or not isinstance(deleted, list)
                or len(files) + len(deleted) > PATCH_ENTRIES):
            raise ValueError('invalid patch view')
        for f in files:
            if (not isinstance(f, dict) or not patch_path(f.get('path')) or f.get('mode') not in (0o644, 0o755)
                    or f.get('content') not in PATCH_CONTENT or (f['content'] == 'text') != isinstance(f.get('text'), str)
                    or f['content'] == 'text' and source_text(f['text'].encode('utf-8', 'surrogatepass')) is None):
                raise ValueError('invalid patch file')
        if any(not patch_path(d) for d in deleted):
            raise ValueError('invalid deleted path')
        return files, deleted

    def base_file(self, repository, commit, path):
        """The bytes of path at commit in the public repository; None when GitHub has no such file."""
        owner_repo = repository[len('https://github.com/'):]
        url = RAW_ORIGIN + '/' + owner_repo + '/' + commit + '/' + urllib.parse.quote(path, safe='/')
        try:
            return self.fetch(url, None, BASE_SECONDS, BASE_BYTES)[0]
        except FileNotFoundError:
            return None

    def compute_diff(self, name):
        """Render the diff of a patch build against its base commit.

        The patch comes from the controller. The base files come from the
        project's public GitHub repository. The observer first reads
        lean-toolchain, which every base commit has (the policy checks it):
        without it, the base is unavailable, and no file is taken for added.
        """
        controller = self.controller_request(name)
        request = controller['request']
        if not request.get('patch'):
            raise FileNotFoundError()
        commit = request['commit']
        files, deleted = self.patch_view(name, commit)
        source = repository(request.get('repository'))
        available = False
        if source is not None:
            try:
                package = request.get('package_dir', '.')
                pin = 'lean-toolchain' if package == '.' else package + '/lean-toolchain'
                available = self.base_file(source, commit, pin) is not None
            except Unavailable:
                available = False
        entries = sorted([(f['path'], f) for f in files] + [(d, None) for d in deleted], key=lambda e: e[0])
        # The base of the files that the diff can show, in path order.
        wanted = [path for path, f in entries if f is None or f['content'] == 'text'][:DIFF_FILES] if available else []
        bases = {}
        if wanted:
            pool = ThreadPoolExecutor(max_workers=8)
            try:
                futures = {pool.submit(self.base_file, source, commit, path): path for path in wanted}
                done, _ = wait(futures, timeout=DIFF_SECONDS)
                for future in done:
                    try:
                        bases[futures[future]] = future.result()
                    except TooLarge:
                        bases[futures[future]] = 'large'
                    except (Unavailable, OSError, ValueError):
                        pass
            finally:
                pool.shutdown(wait=False, cancel_futures=True)
        out, size, omitted = [], 0, 0
        # Diffing is CPU work without a bound of its own: after the budget,
        # the remaining files are omitted.
        render_until = time.monotonic() + DIFF_RENDER_SECONDS
        for path, f in entries:
            item = dict(path=path, change='deleted' if f is None else None,
                        mode=None if f is None else format(f['mode'], '04o'), diff=None, note=None)
            if f is not None and f['content'] != 'text':
                item['note'] = f['content']
            elif path not in bases:
                # Not read: no repository, a failed or late read, or beyond DIFF_FILES.
                item['note'] = 'omitted' if available and path not in wanted else 'base_unavailable'
            elif bases[path] is None and f is None:
                item['note'] = 'base_unavailable'
            elif bases[path] == 'large':
                item.update(change=item['change'] or 'modified', note='large')
            else:
                old = None if bases[path] is None else source_text(bases[path])
                new = None if f is None else f['text']
                item['change'] = item['change'] or ('added' if bases[path] is None else 'modified')
                if bases[path] is not None and old is None:
                    item['note'] = 'binary'
                elif max((old or '').count('\n'), (new or '').count('\n')) > DIFF_LINES:
                    item['note'] = 'large'
                elif old == new:
                    item['note'] = 'unchanged'
                elif time.monotonic() > render_until:
                    item['note'] = 'omitted'
                else:
                    text, cut = bounded_diff(unified(path, old, new), DIFF_FILE_BYTES)
                    item.update(diff=text, note='truncated' if cut else None)
            cost = encoded(item) + 1
            if size + cost > DIFF_ANSWER and item['diff'] is not None:
                item.update(diff=None, note='omitted')
                cost = encoded(item) + 1
            if size + cost > DIFF_ANSWER:
                omitted += 1
                continue
            size += cost
            out.append(item)
        # A failed read of a public repository can pass later: the page asks again.
        complete = source is None or (available and all(i['note'] != 'base_unavailable' for i in out))
        return dict(updated_at=now(), request_id=name, base=commit, repository=source, base_available=available,
                    complete=complete, files=out, omitted_files=omitted)


def handler(observer):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *args):
            pass

        def respond(self, status, value):
            data = (json.dumps(value, ensure_ascii=True, separators=(',', ':')) + '\n').encode()
            self.send_response(status)
            self.send_header('Content-Type', 'application/json')
            self.send_header('Cache-Control', 'no-store')
            self.send_header('X-Content-Type-Options', 'nosniff')
            self.send_header('Content-Length', str(len(data)))
            self.end_headers()
            self.wfile.write(data)

        def do_GET(self):
            self.connection.settimeout(15)
            if not observer.authenticate(self.headers.get('Authorization', '')):
                self.respond(401, {'error': 'unauthorized'})
                return
            try:
                if self.path == '/v1/cluster':
                    self.respond(200, observer.cluster())
                elif self.path == '/v1/queue':
                    self.respond(200, observer.queue())
                elif self.path.startswith('/v1/log/') and NAME.fullmatch(self.path[8:]):
                    self.respond(200, observer.log(self.path[8:]))
                elif self.path.startswith('/v1/request/') and NAME.fullmatch(self.path[12:]):
                    self.respond(200, observer.request(self.path[12:]))
                elif self.path.startswith('/v1/diff/') and NAME.fullmatch(self.path[9:]):
                    self.respond(200, observer.diff(self.path[9:]))
                else:
                    self.respond(404, {'error': 'not found'})
            except FileNotFoundError:
                self.respond(404, {'error': 'not found'})
            except (Unavailable, OSError, ValueError, TypeError, KeyError):
                self.respond(503, {'error': 'Observation is temporarily unavailable.'})
    return Handler


class Server(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, *args, **kwargs):
        self.slots = threading.BoundedSemaphore(8)
        super().__init__(*args, **kwargs)

    def get_request(self):
        request, address = super().get_request()
        request.settimeout(15)
        return request, address

    def process_request(self, request, address):
        if not self.slots.acquire(blocking=False):
            request.close()
            return
        try:
            super().process_request(request, address)
        except Exception:
            self.slots.release()
            raise

    def process_request_thread(self, request, address):
        try:
            super().process_request_thread(request, address)
        finally:
            self.slots.release()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--config', required=True)
    args = parser.parse_args()
    observer = Observer(read_json(Path(args.config).absolute()))
    address, port = observer.config['listen'].rsplit(':', 1)
    with Server((address, int(port)), handler(observer)) as server:
        server.serve_forever()


if __name__ == '__main__':
    main()
