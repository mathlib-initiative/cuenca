"""The observer projects owner observation views; it holds no build, host or storage authority."""
from contextlib import closing
import http.client
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
import urllib.error
import urllib.parse

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
import build_observer as observer
import identity_fixture

CONTROLLER = 'https://10.79.0.10:8095'
HEAD = 'https://10.79.0.10:8090'
WORKER = 'https://10.79.0.21:8090'
CERTIFICATES = dict(controller=identity_fixture.certificate('controller', 'control'),
                    **{origin: identity_fixture.certificate('host', origin) for origin in (HEAD, WORKER)})


class Response(io.BytesIO):
    def __init__(self, data, headers=None):
        super().__init__(data)
        self.headers = {'Content-Length': str(len(data))} if headers is None else headers


class Owners:
    """Fake controller and host observation routes, with a record of each call: URL, receiver and timeout.

    The observer reaches an owner through `connect` with the owner's service and certificate, and
    GitHub through `open` without a receiver."""

    def __init__(self, test):
        self.test = test
        self.controllers = {}
        self.statuses = {}
        self.logs = {}
        self.patches = {}
        self.raw = {}
        self.calls = []
        self.lock = threading.Lock()
        self.hooks = {}

    def open(self, request, timeout):
        self.test.assertEqual(request.get_method(), 'GET')
        self.test.assertIsNone(request.get_header('Authorization'))
        return self.answer(request.full_url, None, timeout)

    def connect(self, url, receiver, headers, timeout):
        self.test.assertNotIn('Authorization', headers)
        return self.answer(url, receiver, timeout)

    def answer(self, url, receiver, timeout):
        with self.lock:
            self.calls.append((url, receiver, timeout))
        hook = self.hooks.get(url)
        if hook is not None:
            hook()
        parts = urllib.parse.urlsplit(url)
        origin = parts.scheme + '://' + parts.netloc
        query = urllib.parse.parse_qs(parts.query)
        path = parts.path
        if origin == CONTROLLER:
            self.test.assertEqual(receiver, ('controller', CERTIFICATES['controller']))
        elif origin != observer.RAW_ORIGIN:
            # A host: the observer trusts exactly the certificate of that machine.
            self.test.assertEqual(receiver, ('host', CERTIFICATES.get(origin, 'certificate of ' + origin)))
        if origin == CONTROLLER and path == '/v1/observation/requests':
            # The controller's two queries never come together.
            self.test.assertEqual(len(query), 1)
            if 'limit' in query:
                newest = sorted(self.controllers.values(), key=lambda v: v['sequence'] if type(v['sequence']) is int else -1, reverse=True)
                return self.json(dict(version=2, requests=newest[:int(query['limit'][0])]))
            ids = query['ids'][0].split(',')
            return self.json(dict(version=2, requests=[self.controllers[i] for i in ids if i in self.controllers]))
        if origin == CONTROLLER and path.startswith('/v1/observation/requests/'):
            name, _, rest = path[len('/v1/observation/requests/'):].partition('/')
            if rest == 'patch':
                if name not in self.patches:
                    raise self.missing(url)
                return self.json(self.patches[name])
            return self.log(('controller', name, rest))
        if origin == observer.RAW_ORIGIN:
            # GitHub gets no credential and no identity of the cluster.
            self.test.assertIsNone(receiver)
            if path not in self.raw:
                raise self.missing(url)
            return Response(self.raw[path])
        if path == '/v1/observation/status':
            status = self.statuses.get(origin)
            if status is None:
                raise OSError('never-leak-private-url-or-token')
            return self.json(status)
        if path.startswith('/v1/observation/attempts/'):
            return self.log(('host', origin, path))
        raise self.missing(url)

    @staticmethod
    def missing(url):
        return urllib.error.HTTPError(url, 404, 'not found', {}, io.BytesIO(b''))

    @staticmethod
    def json(value):
        return Response(json.dumps(value).encode())

    def log(self, key):
        value = self.logs.get(key)
        if value is None:
            raise self.missing(str(key))
        if isinstance(value, Response):
            return value
        data, truncated = value
        return Response(data, {'Content-Length': str(len(data)), 'Cuenca-Log-Truncated': 'true' if truncated else 'false'})

    def count(self, fragment):
        return sum(fragment in url for url, _, _ in self.calls)


def controller_view(name='build-1', project='rh', sequence=1, **fields):
    value = dict(request=dict(request_id=name, project=project, commit='a' * 40, targets=['Main'], source_sha256='b' * 64),
                 sequence=sequence, submitted=None, state='running', blocked_reason='', failure='', reason='',
                 problem=False, retryable=False, cancel_requested=False, ended=None, cache=None, preparation=None,
                 attempts=[])
    value.update(fields)
    return value


def attempt_view(name='build-1-a1', **fields):
    value = dict(name=name, machine='head', workers=[], worker_slots=0, worker_slots_by_host={}, late_workers=0,
                 head_worker_slots=None, placed=None, started=None, seen=None, ended=None, confirmed=False, outcome='',
                 failure='', reason='', native_cache=False, publish=False, cache_preparation_pending=False,
                 cache_preparation_problem=False, cache_publication_deadline=None, cache_publication_deferred_at=None,
                 head_recovery_required=False, cleanup_deferred_workers=[], cleanup_reconciliation=None, result=None,
                 hosts=None)
    value.update(fields)
    return value


def status_view(**fields):
    value = dict(version=1, observed_at='2026-11-26T12:00:00Z', revision='a' * 40, max_slots=36, max_workers=8,
                 head_worker_slots=None, free_bytes=100, total_bytes=700, workers=[], attempts=[], host=None)
    value.update(fields)
    return value


class ObserverTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name).resolve()
        tokens = {'observer-token': 'observer-token' + 'x' * 40}
        for name, value in tokens.items():
            path = self.root / name
            path.write_text(value)
            path.chmod(0o600)
        self.tokens = tokens
        self.config = dict(listen='127.0.0.1:8099', token_file=str(self.root / 'observer-token'), projects=['rh'],
                           identity=dict(key=str(self.root / 'key.pem'), certificate=str(self.root / 'cert.pem')),
                           controller=dict(url=CONTROLLER, certificate=CERTIFICATES['controller']),
                           machines=[dict(name='head', role='head', url=HEAD, certificate=CERTIFICATES[HEAD]),
                                     dict(name='worker-01', role='worker', url=WORKER, certificate=CERTIFICATES[WORKER])])
        self.owners = Owners(self)
        self.app = observer.Observer(self.config, opener=self.owners, connect=self.owners.connect)

    def fresh(self):
        self.app.flights = observer.Flights()

    def put(self, *controllers):
        for controller in controllers:
            self.owners.controllers[controller['request']['request_id']] = controller
        self.fresh()

    def projected(self, name='build-1'):
        self.fresh()
        return self.app.request(name)['request']

    # Configuration and credentials

    def test_configuration_takes_owner_urls_certificates_and_the_identity_only(self):
        for field in ('intake_url', 'controller_state', 'host_url', 'controller_url'):
            with self.subTest(field=field), self.assertRaises(ValueError):
                observer.validate(dict(self.config, **{field: '/var/lib/cuenca-controller'}))
        controller = self.config['controller']
        for change in ({'listen': '0.0.0.0:8099'}, {'controller': dict(controller, url='https://public.example:8095')},
                       {'controller': dict(controller, url='https://10.79.0.10:8095/extra')},
                       {'controller': dict(controller, url='http://10.79.0.10:8095')},
                       {'controller': dict(controller, url='https://8.8.8.8:8095')},
                       {'controller': dict(controller, certificate='not a certificate')},
                       {'identity': dict(self.config['identity'], certificate=self.config['identity']['key'])},
                       {'identity': dict(self.config['identity'], key='key.pem')},
                       {'projects': ['../rh']}):
            with self.subTest(change=change), self.assertRaises(ValueError):
                observer.Observer(dict(self.config, **change), opener=self.owners)
        machine = self.config['machines'][1]
        for origin in ('https://public.example.com', 'https://8.8.8.8:8090', 'https://10.79.0.21:8090/path', 'http://10.79.0.21:8090'):
            with self.assertRaises(ValueError):
                observer.validate(dict(self.config, machines=[dict(machine, url=origin)]))
        for changed in (dict(machine, certificate=CERTIFICATES[HEAD] * 2), dict(machine, extra='/run/x')):
            with self.assertRaises(ValueError):
                observer.validate(dict(self.config, machines=[changed]))
        with self.assertRaises(ValueError):
            observer.validate(dict(self.config, machines=[machine, machine]))
        with self.assertRaises(ValueError):
            observer.validate(dict(self.config, machines=[dict(machine, name='../secret')]))
        (self.root / 'observer-token').chmod(0o644)
        with self.assertRaises(ValueError):
            observer.Observer(self.config, opener=self.owners)

    def test_large_fleet_appears_in_cluster_view(self):
        # Model the size of production certificates with the smaller test fixture.
        machines = [dict(self.config['machines'][1], name='worker-%d' % i,
                         url='https://10.79.1.%d:8090' % i, certificate=CERTIFICATES[WORKER].ljust(10240))
                    for i in range(1, 129)]
        path = self.root / 'config.json'
        path.write_text(json.dumps(dict(self.config, machines=machines)))
        self.assertGreater(path.stat().st_size, observer.MAX_JSON)
        app = observer.Observer(observer.read_json(path), opener=self.owners, connect=self.owners.connect)
        with patch.object(app, 'status', return_value=status_view()):
            self.assertEqual([m['name'] for m in app.cluster()['machines']], [m['name'] for m in machines])
        with patch.object(observer, 'MAX_CONFIG_BYTES', path.stat().st_size - 1):
            with self.assertRaisesRegex(ValueError, 'exceeds bound'):
                observer.read_json(path)

    def test_every_inventory_machine_name_is_valid(self):
        import contracts
        name = 'a' * 64
        self.assertTrue(contracts.NAME.fullmatch(name))
        machine = dict(self.config['machines'][1], name=name)
        observer.validate(dict(self.config, machines=[machine]))
        self.assertEqual(observer.host_name(name), name)
        with self.assertRaises(ValueError):
            observer.validate(dict(self.config, machines=[dict(machine, name='a' * 65)]))

    def test_systemd_readonly_credentials_require_the_protected_directory(self):
        # systemd gives a DynamicUser service root-owned 0440 files in $CREDENTIALS_DIRECTORY.
        directory = self.root / 'credentials'
        directory.mkdir(mode=0o750)
        directory.chmod(0o750)
        path = directory / 'token'
        path.write_text('systemd-credential' + 'x' * 40)
        path.chmod(0o440)
        with patch.dict(os.environ, {'CREDENTIALS_DIRECTORY': str(directory)}):
            self.assertEqual(observer.token(str(path)), 'systemd-credential' + 'x' * 40)
            for mode in (0o640, 0o460, 0o444):
                path.chmod(mode)
                with self.subTest(mode=oct(mode)), self.assertRaisesRegex(ValueError, 'private'):
                    observer.token(str(path))
            path.chmod(0o440)
            for mode in (0o770, 0o755):
                directory.chmod(mode)
                with self.subTest(directory=oct(mode)), self.assertRaisesRegex(ValueError, 'private'):
                    observer.token(str(path))
            directory.chmod(0o750)
            # A link is never followed, also inside the credential directory.
            (directory / 'link').symlink_to(path)
            with self.assertRaises((ValueError, OSError)):
                observer.token(str(directory / 'link'))
            # A group-readable file below the directory, not directly in it, is refused.
            (directory / 'nested').mkdir(mode=0o750)
            nested = directory / 'nested' / 'token'
            nested.write_text('systemd-credential' + 'x' * 40)
            nested.chmod(0o440)
            with self.assertRaisesRegex(ValueError, 'private'):
                observer.token(str(nested))
        # Outside a systemd credential directory the file must be private (0600 or 0400).
        with patch.dict(os.environ):
            os.environ.pop('CREDENTIALS_DIRECTORY', None)
            with self.assertRaisesRegex(ValueError, 'private'):
                observer.token(str(path))
        with patch.dict(os.environ, {'CREDENTIALS_DIRECTORY': str(self.root / 'other')}):
            with self.assertRaisesRegex(ValueError, 'private'):
                observer.token(str(path))
        path.chmod(0o400)
        self.assertEqual(observer.token(str(path)), 'systemd-credential' + 'x' * 40)

    def test_observer_reads_no_build_state(self):
        self.assertFalse(hasattr(self.app, 'intake'))
        self.assertFalse(hasattr(self.app, 'controller'))
        self.assertNotIn('intake', json.dumps(self.config))
        for name in ('records', 'request_dir', 'file_tail', 'live_log'):
            self.assertFalse(hasattr(self.app, name), name)

    # Owner calls

    def test_host_status_fetch_is_bounded_authenticated_and_read_only(self):
        self.owners.statuses[HEAD] = status_view()
        self.assertEqual(self.app.status(self.config['machines'][0])['max_slots'], 36)
        url, receiver, timeout = self.owners.calls[-1]
        self.assertEqual(url, HEAD + '/v1/observation/status')
        self.assertEqual(receiver, ('host', CERTIFICATES[HEAD]))
        self.assertEqual(timeout, observer.STATUS_SECONDS)
        self.fresh()
        oversize = Response(b' ' * (observer.MAX_JSON + 1), {})
        self.app.connect = lambda url, receiver, headers, timeout: oversize
        with self.assertRaises(observer.Unavailable):
            self.app.status(self.config['machines'][0])

    def test_owner_answers_need_their_version_and_exact_length(self):
        for body, headers in ((b'{"version":2}', None), (b'{"version":true}', None), (b'[]', None),
                              (b'{"version":1}', {'Content-Length': '1000'}), (b'{"version":1}', {'Content-Length': 'x'})):
            with self.subTest(body=body, headers=headers):
                self.app.connect = lambda url, receiver, sent, timeout: Response(body, headers)
                with self.assertRaises(observer.Unavailable):
                    self.app.owner_json(HEAD + '/v1/observation/status', ('host', CERTIFICATES[HEAD]))
        # The controller's observation views are version 2.
        for body in (b'{"version":1,"requests":[]}', b'{"version":3,"requests":[]}'):
            with self.subTest(body=body):
                self.app.connect = lambda url, receiver, headers, timeout: Response(body)
                with self.assertRaises(observer.Unavailable):
                    self.app.controller_views('limit=100', 100)

    # Queue and request views

    def test_queue_projects_only_safe_fields_and_enforces_allowlist(self):
        self.put(controller_view(cache=dict(state='published', problem=False),
                                 attempts=[attempt_view(started='2026-11-24T15:00:00Z',
                                                        result=dict(state='', remote_jobs=4, cleanup=True))]),
                 controller_view('other-project', project='private-project', sequence=2))
        queue = self.app.queue()
        self.assertEqual([r['id'] for r in queue['requests']], ['build-1'])
        record = queue['requests'][0]
        self.assertEqual((record['state'], record['publication']['state']), ('running', 'published'))
        self.assertEqual((record['attempts'][0]['jobs'], record['attempts'][0]['cleanup']), (4, True))
        self.assertIsNone(record['attempts'][0]['outcome'])
        self.assertNotIn('error', queue)
        text = json.dumps(queue)
        for secret in ('private-project', 'source_sha256', 'b' * 64, 'BEGIN CERTIFICATE'):
            self.assertNotIn(secret, text)
        # One controller listing, never a call per request.
        self.assertEqual((self.owners.count('/v1/observation/requests?limit=100'), self.owners.count('?ids=')), (1, 0))

    def test_queue_is_recent_bounded_and_cached(self):
        self.put(*(controller_view('build-' + str(i), state='queued', sequence=i) for i in range(105)))
        queue = self.app.queue()
        self.assertEqual(len(queue['requests']), 100)
        self.assertEqual(queue['requests'][0]['id'], 'build-104')
        self.owners.controllers['later'] = controller_view('later', state='queued', sequence=200)
        self.assertIs(self.app.queue(), queue)

    def test_arrival_is_the_submission_time_and_the_sequence_only_orders(self):
        # Equal times, times with another offset or fraction, and a missing time keep the controller's order.
        times = {1: '2026-11-24T15:00:00Z', 2: '2026-11-24T16:00:00+02:00', 3: '2026-11-24T15:00:00.000000001Z', 4: None}
        self.put(*(controller_view('build-' + str(n), state='queued', sequence=n, submitted=value)
                   for n, value in times.items()))
        queue = self.app.queue()['requests']
        self.assertEqual([r['id'] for r in queue], ['build-4', 'build-3', 'build-2', 'build-1'])
        self.assertEqual([r['arrival'] for r in queue], [times[n] for n in (4, 3, 2, 1)])
        # The sequence is never a time: no view carries it, and an arrival is a time text or null.
        self.assertTrue(all(isinstance(r['arrival'], str) or r['arrival'] is None for r in queue))
        self.assertNotIn('sequence', json.dumps(queue))

    def test_request_detail_asks_the_controller_for_that_request_only(self):
        self.put(controller_view(), controller_view('build-2', sequence=2))
        self.app.request('build-1')
        [url] = [u for u, _, _ in self.owners.calls if '/v1/observation/requests?' in u]
        self.assertEqual(url, CONTROLLER + '/v1/observation/requests?ids=build-1')

    def test_unavailable_controller_makes_the_queue_and_request_unavailable(self):
        self.put(controller_view())
        fail = lambda: (_ for _ in ()).throw(OSError('private'))
        self.owners.hooks[CONTROLLER + '/v1/observation/requests?limit=100'] = fail
        self.owners.hooks[CONTROLLER + '/v1/observation/requests?ids=build-1'] = fail
        with self.assertRaises(observer.Unavailable):
            self.app.queue()
        with self.assertRaises(observer.Unavailable):
            self.app.request('build-1')
        # The cluster view still answers with its hosts.
        self.assertEqual(len(self.app.cluster()['machines']), 2)

    def test_request_detail_outlives_queue_view_and_projects_only_safe_fields(self):
        self.put(controller_view(
            'build-0', sequence=0, state='succeeded', ended='2026-11-24T15:30:00Z', cache=dict(state='published', problem=False),
            attempts=[attempt_view('build-0-a1', outcome='succeeded', result=dict(state='succeeded', remote_jobs=4, cleanup=True))]))
        self.put(*(controller_view('build-' + str(i), state='queued', sequence=i) for i in range(1, 101)))
        self.assertNotIn('build-0', [r['id'] for r in self.app.queue()['requests']])
        detail = self.app.request('build-0')
        self.assertEqual(set(detail), {'updated_at', 'request'})
        record = detail['request']
        self.assertEqual((record['id'], record['state'], record['publication']['state'], record['commit']),
                         ('build-0', 'succeeded', 'published', 'a' * 40))
        self.assertEqual((record['attempts'][0]['outcome'], record['attempts'][0]['jobs']), ('succeeded', 4))
        self.assertIsNone(record['progress'])
        self.assertNotIn('b' * 64, json.dumps(detail))

    def test_request_detail_rejects_unknown_foreign_and_invalid_records(self):
        self.put(controller_view('foreign', project='private-project'))
        for name in ('missing', 'foreign', '../build-1', 'A'):
            with self.subTest(name=name), self.assertRaises(FileNotFoundError):
                self.app.request(name)
        self.put(controller_view(attempts=[attempt_view()] * 101))
        with self.assertRaises(observer.Unavailable):
            self.app.request('build-1')
        # A controller answer for another request is not this request.
        self.owners.controllers['build-2'] = controller_view('build-1')
        self.fresh()
        with self.assertRaises(FileNotFoundError):
            self.app.request('build-2')

    def test_corrupt_controller_entries_are_sanitized(self):
        self.put(controller_view('first', state='queued'),
                 controller_view('second', state='queued', sequence=2,
                                 request=dict(request_id='second', project='rh', commit='not-a-commit-secret', targets=[])),
                 controller_view('third', state='queued', sequence='3'))
        queue = self.app.queue()
        self.assertEqual([r['id'] for r in queue['requests']], ['first'])
        self.assertIn('error', queue)
        self.assertNotIn('not-a-commit-secret', json.dumps(queue))

    # Phase and projection

    def test_phase_and_waiting_come_from_the_controller_view(self):
        submitted = '2026-11-24T14:58:00Z'
        placed, started, seen, ended = ('2026-11-24T15:0%d:00Z' % i for i in range(4))
        prepared = '2026-11-24T14:59:00Z'
        attempt = attempt_view(placed=placed)
        preparation = dict(number=1, machine='head', placed=submitted, ended=None, outcome='', reason='', reused=False)
        ready = dict(preparation, ended=prepared, outcome='succeeded')
        cases = [
            ('no preparation place yet', dict(state='queued', submitted=submitted, blocked_reason='private wait text'),
             ('source_queued', submitted, 'preparation', None)),
            ('source preparation', dict(state='preparing', submitted=submitted, preparation=preparation),
             ('preparing', submitted, None, None)),
            ('preparation failed and waits for another', dict(state='queued', submitted=submitted,
                                                              preparation=dict(preparation, ended=prepared, outcome='failed', reason='infrastructure')),
             ('source_queued', prepared, 'preparation', None)),
            ('prepared and waiting', dict(state='queued', submitted=submitted, preparation=ready),
             ('queued', prepared, 'placement', None)),
            ('source refused', dict(state='failed', failure='preparation', reason='source', ended=ended,
                                    preparation=dict(preparation, ended=prepared, outcome='failed', reason='source')),
             ('done', ended, None, 'failed')),
            ('cache backpressure', dict(state='queued', submitted=submitted, blocked_reason='cache_backpressure', preparation=ready),
             ('queued', prepared, 'cache_backpressure', None)),
            ('retry placement', dict(state='queued', submitted=submitted, preparation=ready,
                                     attempts=[dict(attempt, ended=ended, outcome='abandoned')]),
             ('queued', ended, 'placement', None)),
            ('second preparation after an attempt', dict(state='preparing', submitted=submitted,
                                                         preparation=dict(preparation, number=2, placed=ended),
                                                         attempts=[dict(attempt, ended=seen, outcome='abandoned')]),
             ('preparing', ended, None, None)),
            # The latest moment wins, not the latest text: 16:58:10+02:00 is before 14:59:00Z.
            ('new source after an attempt', dict(state='queued', submitted=submitted,
                                                 preparation=dict(ready, number=2, placed='2026-11-24T14:58:20Z'),
                                                 attempts=[dict(attempt, placed='2026-11-24T14:58:01Z',
                                                                ended='2026-11-24T16:58:10+02:00', outcome='abandoned')]),
             ('queued', prepared, 'placement', None)),
            ('start', dict(state='running', submitted=submitted, attempts=[attempt]), ('starting', placed, None, None)),
            ('preparation and build', dict(state='running', submitted=submitted, attempts=[dict(attempt, started=started, confirmed=True)]),
             ('running', started, None, None)),
            ('result collection', dict(state='running', submitted=submitted,
                                       attempts=[dict(attempt, started=started, confirmed=True, seen=seen)]),
             ('collecting', seen, None, None)),
            ('publication', dict(state='finalizing', submitted=submitted, cache=dict(state='pending', problem=False),
                                 attempts=[dict(attempt, started=started, confirmed=True, seen=seen, native_cache=True, publish=True)]),
             ('finalizing', seen, 'publisher', None)),
            ('evidence preparation', dict(state='finalizing', submitted=submitted,
                                          attempts=[dict(attempt, seen=seen, native_cache=True, publish=True, cache_preparation_pending=True)]),
             ('finalizing', seen, None, None)),
            ('ended', dict(state='succeeded', submitted=submitted, ended=ended,
                           attempts=[dict(attempt, ended=ended, outcome='succeeded')]),
             ('done', ended, None, 'succeeded')),
        ]
        for label, controller, expected in cases:
            with self.subTest(label):
                self.owners.controllers.clear()
                self.put(controller_view(**controller))
                record = self.projected()
                self.assertEqual((record['phase'], record['phase_since'], record['waiting'], record['outcome']), expected)
                self.assertNotIn('private', json.dumps(record))
        self.put(controller_view(state='failed', failure='preparation', reason='source',
                                 preparation=dict(preparation, outcome='failed', reason='source', machine='departed-head')))
        view = self.projected()
        self.assertEqual((view['failure'], view['failure_reason']), ('preparation', 'source'))
        # A host that left the machine list keeps its recorded name.
        self.assertEqual((view['preparation']['number'], view['preparation']['outcome'], view['preparation']['reason'],
                          view['preparation']['machine']), (1, 'failed', 'source', 'departed-head'))

    def test_outcome_cache_publication_and_cleanup_are_separate(self):
        base = attempt_view(placed='2026-11-24T15:00:00Z', started='2026-11-24T15:00:01Z',
                            confirmed=True, seen='2026-11-24T15:20:00Z', ended='2026-11-24T15:21:00Z')
        receipt = dict(attempt='build-1-a1', verified_at='2026-11-24T15:20:30Z')
        cases = [
            ('failed build publishes', dict(state='failed', failure='build', cache=dict(state='published', problem=False)),
             dict(base, outcome='failed', failure='build', native_cache=True, publish=True, cleanup_reconciliation=receipt,
                  result=dict(state='failed', remote_jobs=None, cleanup=False)),
             ('failed', 'build', 'published', False, False, 'reconciled', 'failed')),
            ('incomplete receipt is no cleanup proof', dict(state='failed', failure='build'),
             dict(base, outcome='failed', native_cache=True, publish=True, cleanup_reconciliation=dict(attempt='build-1-a1', verified_at=None),
                  result=dict(state='failed', remote_jobs=None, cleanup=False)),
             ('failed', 'build', 'none', False, False, 'unconfirmed', 'failed')),
            ('receipt of another attempt', dict(state='failed', failure='build'),
             dict(base, outcome='failed', native_cache=True, publish=True, cleanup_reconciliation=dict(receipt, attempt='build-1-a0')),
             ('failed', 'build', 'none', False, False, None, None)),
            ('success waits for the publisher', dict(state='finalizing', cache=dict(state='pending', problem=True)),
             dict(base, native_cache=True, publish=True, cache_publication_deadline='2026-11-24T16:00:00Z',
                  result=dict(state='succeeded', remote_jobs=None, cleanup=False)),
             (None, None, 'pending', True, False, 'unconfirmed', 'succeeded')),
            ('evidence preparation failed', dict(state='finalizing'),
             dict(base, native_cache=True, publish=True, cache_preparation_pending=True, cache_preparation_problem=True),
             (None, None, 'preparing', True, False, None, None)),
            ('nothing to publish', dict(state='failed', failure='build'),
             dict(base, outcome='failed', native_cache=True, publish=True, result=dict(state='failed', remote_jobs=None, cleanup=True)),
             ('failed', 'build', 'none', False, False, 'done', 'failed')),
            ('no native cache', dict(state='succeeded'),
             dict(base, outcome='succeeded', result=dict(state='succeeded', remote_jobs=None, cleanup=True)),
             ('succeeded', None, 'not_applicable', False, False, 'done', 'succeeded')),
            ('head kept for recovery', dict(state='failed', failure='infrastructure', reason='setup'),
             dict(base, outcome='failed', native_cache=True, publish=True, head_recovery_required=True),
             ('failed', 'infrastructure', 'none', False, True, None, None)),
            ('abandoned without a result', dict(state='queued'),
             dict(base, outcome='abandoned', failure='infrastructure', reason='lost'),
             (None, None, 'not_applicable', False, False, None, None)),
        ]
        for label, record, attempt, expected in cases:
            with self.subTest(label):
                self.put(controller_view(attempts=[attempt], **record))
                view = self.projected()
                last = view['attempts'][-1]
                self.assertEqual((view['outcome'], view['failure'], view['publication']['state'],
                                  view['publication']['problem'], view['publication']['recovery_required'],
                                  last['cleanup_state'], last['build_state']), expected)
        self.assertEqual(view['attempts'][0]['failure_reason'], 'lost')
        self.assertIsNone(view['attempts'][0]['cleanup'])

    def test_finalizing_record_problem_is_a_publication_problem(self):
        attempt = attempt_view(native_cache=True, publish=True, cache_preparation_pending=True, seen='2026-11-24T15:20:00Z')
        self.put(controller_view(state='finalizing', problem=True, attempts=[attempt]))
        view = self.projected()
        self.assertEqual((view['publication']['state'], view['publication']['problem']), ('preparing', True))
        # After the end, the record problem describes the build, not the publication.
        self.put(controller_view(state='failed', failure='build', problem=True,
                                       attempts=[dict(attempt, cache_preparation_pending=False, outcome='failed')]))
        self.assertIs(self.projected()['publication']['problem'], False)

    def test_zero_and_malformed_times_become_null(self):
        self.put(controller_view(submitted='yesterday', ended='0001-01-01T00:00:00Z', attempts=[attempt_view(
            placed='2026-13-01T00:00:00Z', started='0001-01-01T00:00:00Z', seen='2026-11-24T15:00:00',
            ended=None, confirmed=True, cache_publication_deadline='2026-11-24T15:00:00Z' + ' ' * 30)]))
        view = self.projected()
        attempt = view['attempts'][0]
        for value in (view['arrival'], view['ended'], view['phase_since'], attempt['placed'],
                      attempt['started'], attempt['seen'], attempt['ended'], view['publication']['deadline']):
            self.assertIsNone(value)
        self.assertEqual(view['phase'], 'running')
        for value in ('2026-11-24T15:00:00.123456789Z', '2026-11-24T15:00:00.1Z', '2026-11-24T15:00:00+01:00',
                      '2026-11-24T15:00:00-12:30', '2024-02-29T00:00:00Z', '2026-11-24T23:59:59+23:59'):
            self.assertEqual(observer.stamp(value), value)
        for value in (None, 0, '', '0001-01-01T00:00:00Z', '1999-12-31T23:59:59Z', '2026-11-24 15:00:00Z',
                      '2026-02-31T12:00:00Z', '2026-02-29T12:00:00Z', '2026-11-24T25:00:00Z', '2026-11-26T12:00:00+24:00',
                      '2026-11-26T12:00:00-12:60', '2026-11-24T15:00:00Zjunk', '２０２６-11-24T15:00:00Z'):
            self.assertIsNone(observer.stamp(value), value)

    def test_new_fields_carry_no_free_text_and_keep_departed_hosts(self):
        self.put(controller_view(
            state='failed', failure='/srv/private/failure', reason='private reason text', problem=True,
            blocked_reason='private blocked text', cancel_requested='yes', cache=dict(state='mystery', problem=True),
            attempts=[attempt_view(machine='departed-head', workers=['worker-01', 'Private Worker/1'], worker_slots=4,
                                   head_worker_slots=-1, late_workers='x', confirmed='yes',
                                   cleanup_deferred_workers=['Private Worker/1'],
                                   cleanup_reconciliation=dict(head_handle='private-handle'),
                                   result=dict(state='private-state', remote_jobs=None, cleanup=None))]))
        view = self.projected()
        attempt = view['attempts'][0]
        self.assertEqual((view['failure'], view['failure_reason'], view['publication']['state']), ('other', 'other', 'other'))
        # Any name that matches the name rule shows, also after the host left the fleet; other text does not.
        self.assertEqual(attempt['workers'], [dict(name='worker-01', slots=4), dict(name=None, slots=4)])
        self.assertEqual((attempt['head'], attempt['head_slots'], attempt['late_workers'], attempt['confirmed'],
                          attempt['build_state'], attempt['cleanup_deferred_hosts']),
                         ('departed-head', None, None, None, 'other', 1))
        self.assertIsNone(view['cancel_requested'])
        text = json.dumps(view)
        for secret in ('private', 'Private', '/srv', 'b' * 64):
            self.assertNotIn(secret, text)
        prepared = dict(number=1, machine='head', placed=None, ended=None, outcome='succeeded', reason='', reused=False)
        self.put(controller_view(state='queued', blocked_reason='private blocked text', preparation=prepared))
        self.assertEqual(self.projected()['waiting'], 'other')
        self.put(controller_view(attempts=[attempt_view(workers=['worker-01'], worker_slots_by_host={'worker-01': 0})]))
        self.assertIsNone(self.projected()['attempts'][0]['workers'])

    def test_host_sums_carry_names_and_counts_only(self):
        host = dict(name='worker-01', jobs=3, bytes_from_head=10, bytes_from_peers=0, bytes_to_head=5,
                    transfer_ms=7, run_ms=900)
        self.put(controller_view(attempts=[attempt_view(hosts=[host, dict(host, name='Private Worker/1'),
                                                               dict(host, name='', note='private text')])]))
        hosts = self.projected()['attempts'][0]['hosts']
        self.assertEqual(hosts, [host, dict(host, name=None), dict(host, name=None)])
        self.assertNotIn('rivate', json.dumps(hosts))
        # One malformed count or entry makes the list unknown, not partly zero.
        for bad in ([dict(host, jobs=-1)], [dict(host, run_ms=1.5)], [dict(host, jobs=None)], ['worker-01'], {'a': 1},
                    [host] * (observer.MAX_WORKERS + 3)):
            self.put(controller_view(attempts=[attempt_view(hosts=bad)]))
            self.assertIsNone(self.projected()['attempts'][0]['hosts'], bad)

    def test_standalone_commit_requires_explicit_controller_evidence(self):
        for fields, expected in [
                ({}, False), (dict(patch=''), False), (dict(standalone_commit=True), False),
                (dict(standalone_commit=1, patch=''), False), (dict(standalone_commit=True, patch='digest'), False),
                (dict(standalone_commit=True, patch=''), True)]:
            value = controller_view(state='queued')
            value['request'].pop('patch', None)
            value['request'].update(fields)
            self.assertIs(self.app.project(value)['standalone_commit'], expected)

    def test_projection_key_sets_are_exact(self):
        request_keys = {'id', 'project', 'commit', 'repository', 'patch', 'standalone_commit', 'targets', 'state', 'arrival', 'attempts',
                        'phase', 'phase_since', 'waiting', 'outcome', 'ended', 'failure',
                        'failure_reason', 'retryable', 'cancel_requested', 'publication', 'preparation'}
        attempt_keys = {'name', 'started', 'ended', 'outcome', 'jobs', 'cleanup', 'placed', 'seen', 'confirmed',
                        'build_state', 'failure', 'failure_reason', 'head', 'head_slots', 'workers',
                        'late_workers', 'hosts', 'template', 'template_miss', 'cleanup_state', 'cleanup_deferred_hosts'}
        self.put(controller_view(state='queued'))
        self.assertEqual(set(self.projected()), request_keys | {'progress'})
        self.assertEqual(set(self.app.queue()['requests'][0]), request_keys)
        self.put(controller_view(attempts=[attempt_view()],
                                 preparation=dict(number=1, machine='head', placed=None, ended=None, outcome='succeeded',
                                                  reason='', reused=True)))
        view = self.projected()
        self.assertEqual(set(view), request_keys | {'progress'})
        self.assertEqual(set(view['attempts'][0]), attempt_keys)
        self.assertEqual(set(view['publication']), {'state', 'problem', 'deferred_at', 'deadline', 'recovery_required'})
        self.assertEqual(set(view['preparation']), {'number', 'outcome', 'reason', 'placed', 'ended', 'reused', 'machine'})

    def test_shared_controller_fixture_projects_safely(self):
        # The fixture is the controller observation view of testdata/controller-record.json (version 2).
        fixture = json.loads((Path(__file__).parent / 'testdata' / 'controller-observation.json').read_text())
        self.assertEqual(fixture['version'], observer.CONTROLLER_VERSION)
        [controller] = fixture['requests']
        self.config['projects'] = ['rh']
        self.app.machines = [dict(name=n, role='head' if n == 'head' else 'worker') for n in ('head', 'worker-01', 'worker-02')]
        self.put(controller)
        view = self.projected('build-1')
        # The arrival is the controller's submission time, never its sequence (7).
        self.assertEqual((view['arrival'], view['targets']), ('2026-11-24T14:58:00.123456789Z', ['Main']))
        self.assertEqual(view['preparation'], dict(number=1, outcome='succeeded', reason=None, placed='2026-11-24T14:58:00.5Z',
                                                   ended='2026-11-24T14:58:00.9Z', reused=True, machine='head'))
        self.assertEqual((view['state'], view['outcome'], view['failure'], view['failure_reason'],
                          view['retryable'], view['cancel_requested']),
                         ('failed', 'failed', 'build', None, False, False))
        self.assertEqual((view['phase'], view['phase_since'], view['waiting']), ('done', '2026-11-24T15:30:00Z', None))
        # The fixture is in time order: arrival, preparation, then each attempt.
        order = [view['arrival'], view['preparation']['placed'], view['preparation']['ended']]
        for a in view['attempts']:
            order += [a['placed'], a['started'], a['ended']]
        moments = [observer.instant(value) for value in order + [view['ended']]]
        self.assertEqual(moments, sorted(moments))
        self.assertEqual(view['publication'], dict(state='published', problem=False, deferred_at='2026-11-24T15:30:00Z',
                                                   deadline='2026-11-24T16:00:00Z', recovery_required=False))
        first, last = view['attempts']
        self.assertEqual((first['outcome'], first['seen'], first['failure'], first['failure_reason'], first['cleanup_state'],
                          first['head'], first['head_slots'], first['workers']),
                         ('abandoned', None, 'infrastructure', 'lost', None, 'head', 4, [dict(name='worker-01', slots=8)]))
        self.assertEqual((last['build_state'], last['jobs'], last['cleanup'], last['cleanup_state'],
                          last['cleanup_deferred_hosts'], last['late_workers'], last['confirmed'], last['seen']),
                         ('failed', 1234, False, 'reconciled', 1, 1, True, '2026-11-24T15:25:00Z'))
        self.assertEqual(last['workers'], [dict(name='worker-01', slots=8), dict(name='worker-02', slots=16),
                                           dict(name='unlisted-host', slots=4)])
        self.assertIsNone(first['hosts'])
        self.assertEqual((first['template'], first['template_miss'], last['template'], last['template_miss']),
                         (None, None, None, 'no_match'))
        self.assertEqual([(h['name'], h['jobs']) for h in last['hosts']],
                         [('head', 34), ('worker-01', 800), ('unlisted-host', 390), (None, 10)])
        self.assertEqual(last['hosts'][1], dict(name='worker-01', jobs=800, bytes_from_head=1500000000,
                                                bytes_from_peers=250000000, bytes_to_head=900000000,
                                                transfer_ms=380000, run_ms=2400000))
        self.assertIsNone(view['progress'])
        text = json.dumps(view)
        for secret in ('private', 'b' * 64, 'c' * 64, 'leanprover'):
            self.assertNotIn(secret, text)

    # Progress

    def running(self):
        self.put(controller_view(attempts=[attempt_view(started='2026-11-24T15:00:01Z', confirmed=True)]))

    def test_request_progress_comes_from_the_attempt_head(self):
        self.running()
        progress = dict(observed_at='2026-11-26T12:00:00Z', stale=False,
                        head=dict(workers=1, capacity=8, assigned=3, jobs_done=120),
                        workers=dict(workers=2, capacity=32, assigned=9, jobs_done=410), secret='private')
        self.owners.statuses[HEAD] = status_view(attempts=[dict(name='build-1-a1', state='running', progress=progress)])
        view = self.projected()
        self.assertEqual(view['progress'], dict(observed_at='2026-11-26T12:00:00Z', stale=False,
                                                head=progress['head'], workers=progress['workers']))
        self.assertEqual(self.owners.calls[-1][1], ('host', CERTIFICATES[HEAD]))
        # The queue never waits for hosts.
        self.owners.calls.clear()
        self.app.queue()
        self.assertEqual(self.owners.count('/v1/observation/status'), 0)

    def test_request_progress_is_null_when_missing_malformed_or_unreachable(self):
        self.running()
        cases = [status_view(attempts=[]), status_view(attempts=[dict(name='build-1-a1', state='running', progress=None)]),
                 status_view(attempts=[dict(name='build-1-a1', state='running', progress='private')]), None]
        for status in cases:
            with self.subTest(status=status):
                self.owners.statuses[HEAD] = status
                view = self.projected()
                self.assertIsNone(view['progress'])
                self.assertEqual(view['phase'], 'running')
        bad = dict(observed_at='bad', stale='yes', head=dict(workers=-1, capacity=8, assigned=3, jobs_done=1),
                   workers=dict(workers=1, capacity=2, assigned=True, jobs_done=1))
        self.owners.statuses[HEAD] = status_view(attempts=[dict(name='build-1-a1', state='running', progress=bad)])
        self.assertEqual(self.projected()['progress'], dict(observed_at=None, stale=None, head=None, workers=None))

    # Cluster

    def test_cluster_reports_reservation_process_state_and_host_totals_without_leaking(self):
        self.app.machines = [dict(m, name=n, role='head' if n == 'head' else 'worker', url='https://10.79.0.%d:8090' % i,
                                  certificate=CERTIFICATES.get('https://10.79.0.%d:8090' % i, 'certificate of https://10.79.0.%d:8090' % i))
                             for i, (n, m) in enumerate(zip(('head', 'worker-01', 'worker-02', 'worker-03'),
                                                            [self.config['machines'][0]] * 4), 10)]
        url = {m['name']: m['url'] for m in self.app.machines}
        self.put(controller_view(attempts=[attempt_view(workers=['worker-01', 'worker-02'], worker_slots=36)]))
        host = dict(cpus=16, load1=3.5, memory_total_bytes=64 * 1024**3, memory_available_bytes=10 * 1024**3, secret='x')
        self.owners.statuses[url['head']] = status_view(head_worker_slots=0, host=host, oom_retries=3, memory_waits=7,
                                                        attempts=[dict(name='build-1-a1', state='running', progress=None)])
        self.owners.statuses[url['worker-01']] = status_view(workers=[dict(attempt='build-1-a1', slots=36, state='running')])
        self.owners.statuses[url['worker-02']] = status_view(free_bytes=None, total_bytes=None)
        result = self.app.cluster()
        hosts = {m['name']: m for m in result['machines']}
        self.assertEqual((hosts['head']['state'], hosts['head']['max_slots']), ('coordinating', 0))
        self.assertEqual(hosts['head']['host'], dict(cpus=16, load1=3.5, memory_total_bytes=64 * 1024**3,
                                                     memory_available_bytes=10 * 1024**3))
        self.assertEqual(hosts['head']['observed_at'], '2026-11-26T12:00:00Z')
        self.assertEqual(hosts['head']['oom_retries'], 3)
        self.assertIsNone(hosts['worker-01']['oom_retries'])
        self.assertEqual(hosts['head']['memory_waits'], 7)
        self.assertIsNone(hosts['worker-01']['memory_waits'])
        self.assertEqual(hosts['worker-01']['state'], 'serving')
        self.assertEqual((hosts['worker-02']['state'], hosts['worker-02']['allocated_slots'], hosts['worker-02']['attempts']),
                         ('preparing', 36, ['build-1-a1']))
        self.assertIsNone(hosts['worker-02']['free_bytes'])
        self.assertIsNone(hosts['worker-02']['host'])
        self.assertEqual((hosts['worker-03']['state'], hosts['worker-03']['free_bytes']), ('unreachable', None))
        self.assertIs(self.app.cluster(), result)
        for private in ('never-leak', 'worker_slots', 'secret', 'certificate'):
            self.assertNotIn(private, json.dumps(result))

    def test_cluster_reports_different_reservations_while_workers_prepare(self):
        slots = {'worker-01': 8, 'head': 36}
        self.app.machines = [dict(m, role='worker') for m in self.config['machines']]
        self.put(controller_view(attempts=[attempt_view(workers=list(slots), worker_slots_by_host=slots)]))
        self.owners.statuses[HEAD] = status_view(max_slots=36)
        self.owners.statuses[WORKER] = status_view(max_slots=8)
        result = self.app.cluster()
        self.assertEqual({m['name']: m['allocated_slots'] for m in result['machines']}, slots)
        self.assertTrue(all(m['state'] == 'preparing' for m in result['machines']))

    def test_cluster_idle_foreign_workload_and_malformed_status(self):
        self.owners.statuses[HEAD] = status_view()
        self.owners.statuses[WORKER] = status_view()
        self.assertEqual(self.app.cluster()['machines'][1]['state'], 'available')
        self.fresh()
        self.owners.statuses[WORKER] = status_view(workers=[dict(attempt='private-project-a1', slots=2, state='running')])
        host = self.app.cluster()['machines'][1]
        self.assertEqual((host['state'], host['attempts']), ('serving', []))
        self.assertNotIn('private-project', json.dumps(host))
        for status in (status_view(free_bytes=-1), status_view(version=2), status_view(workers=[dict(attempt='x')])):
            with self.subTest(status=status):
                self.fresh()
                self.owners.statuses[WORKER] = status
                self.assertEqual(self.app.cluster()['machines'][1]['state'], 'unreachable')

    # Logs

    def test_ended_attempt_log_comes_from_the_controller(self):
        self.put(controller_view(state='failed', attempts=[attempt_view(outcome='abandoned'),
                                                                          attempt_view('build-1-a2', outcome='failed')]))
        self.owners.logs[('controller', 'build-1', 'attempts/2/log')] = (b'final failure\n', True)
        result = self.app.log('build-1')
        self.assertEqual((result['attempt'], result['text'], result['truncated'], result['phase']),
                         ('build-1-a2', 'final failure\n', True, 'failed'))
        [url] = [u for u, _, _ in self.owners.calls if '/attempts/' in u]
        self.assertEqual(url, CONTROLLER + '/v1/observation/requests/build-1/attempts/2/log?tail=' + str(observer.TAIL_BYTES))
        self.assertEqual(self.owners.count('/v1/observation/status'), 0)

    def test_running_attempt_log_comes_from_its_head_with_a_bounded_tail(self):
        self.app.machines = [dict(self.config['machines'][1], role='head')] + self.config['machines'][:1]
        self.put(controller_view(attempts=[attempt_view(machine='worker-01')]))
        self.owners.logs[('host', WORKER, '/v1/observation/attempts/build-1-a1/log')] = (b'late output\n', False)
        result = self.app.log('build-1')
        self.assertEqual((result['text'], result['truncated']), ('late output\n', False))
        url, receiver, timeout = [c for c in self.owners.calls if '/attempts/' in c[0]][0]
        self.assertEqual(url, WORKER + '/v1/observation/attempts/build-1-a1/log?tail=' + str(observer.TAIL_BYTES))
        self.assertEqual((receiver, timeout), (('host', CERTIFICATES[WORKER]), observer.LOG_SECONDS))
        self.assertIs(self.app.log('build-1'), result)
        self.assertEqual(self.owners.count('/attempts/build-1-a1/log'), 1)

    def test_invalid_log_answers_are_sanitized(self):
        self.put(controller_view(attempts=[attempt_view()]))
        key = ('host', HEAD, '/v1/observation/attempts/build-1-a1/log')
        for response in (Response(b'private-response', {'Content-Length': str(observer.TAIL_BYTES + 1), 'Cuenca-Log-Truncated': 'false'}),
                         Response(b'private-response', {'Content-Length': '1000', 'Cuenca-Log-Truncated': 'false'}),
                         Response(b'private-response', {'Content-Length': '16'}),
                         Response(b'x' * (observer.TAIL_BYTES + 1), {'Cuenca-Log-Truncated': 'false'})):
            with self.subTest(headers=response.headers):
                self.fresh()
                self.owners.logs[key] = response
                result = self.app.log('build-1')
                self.assertEqual((result['text'], result['error']), ('', 'Logs are not available yet.'))
                self.assertNotIn('private-response', json.dumps(result))
        # An attempt head outside the machine list has no log.
        self.fresh()
        self.put(controller_view(attempts=[attempt_view(machine='private-head')]))
        self.assertIn('error', self.app.log('build-1'))

    def test_preparation_log_comes_from_the_controller(self):
        preparation = dict(number=2, machine='head', placed=None, ended=None, outcome='failed', reason='source', reused=False)
        for i in range(3):
            name = 'build-' + str(i)
            self.put(controller_view(name, state='failed', failure='preparation', reason='source', preparation=preparation))
            self.owners.logs[('controller', name, 'preparations/2/log')] = (b'capture output\n', False)
            result = self.app.log(name)
            self.assertEqual((result['phase'], result['attempt'], result['text']), ('failed', None, 'capture output\n'))
        self.assertIn(CONTROLLER + '/v1/observation/requests/build-0/preparations/2/log?tail=' + str(observer.TAIL_BYTES),
                      [u for u, _, _ in self.owners.calls])
        # Before a preparation ended, there is no log yet.
        self.put(controller_view('build-9', state='preparing'))
        self.assertEqual(self.app.log('build-9')['error'], 'Logs are not available yet.')
        # A preparation placed after the last attempt is the latest step, so its diagnostic is the log.
        ended = attempt_view('build-8-a1', placed='2026-11-24T15:00:00Z', ended='2026-11-24T15:10:00Z', outcome='abandoned')
        self.put(controller_view('build-8', state='failed', failure='preparation', reason='source', attempts=[ended],
                                 preparation=dict(preparation, placed='2026-11-24T15:11:00Z')))
        self.owners.logs[('controller', 'build-8', 'preparations/2/log')] = (b'second capture\n', False)
        self.owners.logs[('controller', 'build-8', 'attempts/1/log')] = (b'attempt output\n', False)
        self.assertEqual((self.app.log('build-8')['attempt'], self.app.log('build-8')['text']), (None, 'second capture\n'))
        # An attempt after the preparation keeps the attempt log.
        self.put(controller_view('build-8', state='failed', failure='build', attempts=[ended],
                                 preparation=dict(preparation, placed='2026-11-24T14:59:00Z')))
        self.assertEqual((self.app.log('build-8')['attempt'], self.app.log('build-8')['text']), ('build-8-a1', 'attempt output\n'))

    # Concurrency

    def test_a_blocked_log_does_not_block_other_logs_or_the_queue(self):
        preparation = dict(number=1, machine='head', placed=None, ended=None, outcome='failed', reason='source', reused=False)
        for name in ('build-a', 'build-b'):
            self.put(controller_view(name, state='failed', preparation=preparation))
            self.owners.logs[('controller', name, 'preparations/1/log')] = (b'output of ' + name.encode(), False)
        entered, release = threading.Event(), threading.Event()

        def block():
            entered.set()
            release.wait(10)
        self.owners.hooks[CONTROLLER + '/v1/observation/requests/build-a/preparations/1/log?tail=' + str(observer.TAIL_BYTES)] = block
        results = []
        first = threading.Thread(target=lambda: results.append(self.app.log('build-a')))
        second = threading.Thread(target=lambda: results.append(self.app.log('build-a')))
        first.start()
        self.assertTrue(entered.wait(5))
        second.start()
        try:
            started = time.monotonic()
            self.assertEqual(self.app.log('build-b')['text'], 'output of build-b')
            self.assertEqual(len(self.app.queue()['requests']), 2)
            self.assertLess(time.monotonic() - started, 2)
        finally:
            release.set()
            first.join(5)
            second.join(5)
        self.assertEqual([r['text'] for r in results], ['output of build-a'] * 2)
        # Two concurrent reads of one log made one upstream call.
        self.assertEqual(self.owners.count('/requests/build-a/preparations/1/log'), 1)

    def test_flights_are_bounded_and_keep_failures_briefly(self):
        flights = observer.Flights(size=4)
        for i in range(10):
            flights.get('key-' + str(i), 60, lambda: i)
        self.assertEqual(len(flights.entries), 4)
        calls = []

        def fail():
            calls.append(1)
            raise OSError('private')
        for _ in range(3):
            with self.assertRaises(observer.Unavailable):
                flights.get('failing', 60, fail)
        self.assertEqual(len(calls), 1)
        with self.assertRaises(FileNotFoundError):
            flights.get('missing', 60, lambda: (_ for _ in ()).throw(FileNotFoundError()))

    def test_flights_never_evict_an_entry_in_flight(self):
        flights = observer.Flights(size=2)
        entered, release = threading.Event(), threading.Event()
        calls = []

        def slow():
            calls.append('slow')
            entered.set()
            release.wait(10)
            return 'slow value'
        results = []
        first = threading.Thread(target=lambda: results.append(flights.get('busy', 60, slow)))
        first.start()
        self.assertTrue(entered.wait(5))
        try:
            # Idle entries make room; the busy key stays in the table.
            for i in range(5):
                self.assertEqual(flights.get('idle-' + str(i), 60, lambda: i), i)
                self.assertIn('busy', flights.entries)
            self.assertLessEqual(len(flights.entries), 2)
            # A second caller of the busy key waits for the same computation.
            second = threading.Thread(target=lambda: results.append(flights.get('busy', 60, slow)))
            second.start()
            time.sleep(0.1)
            # When every entry is held, a new key is unavailable instead of evicting one.
            blocker = threading.Event()
            other = threading.Thread(target=lambda: flights.get('held', 60, lambda: blocker.wait(10)))
            other.start()
            deadline = time.monotonic() + 5
            while 'held' not in flights.entries and time.monotonic() < deadline:
                time.sleep(0.01)
            with self.assertRaises(observer.Unavailable):
                flights.get('new-key', 60, lambda: 'never')
            blocker.set()
            other.join(5)
        finally:
            release.set()
            first.join(5)
            second.join(5)
        self.assertEqual(results, ['slow value'] * 2)
        self.assertEqual(calls, ['slow'])
        self.assertTrue(all(entry.users == 0 for entry in flights.entries.values()))

    def test_shared_host_fixture_projects_progress_and_totals(self):
        # testdata/host-observation.json is decoded strictly as Go's ObservedStatus.
        status = json.loads((Path(__file__).parent / 'testdata' / 'host-observation.json').read_text())
        self.owners.statuses[HEAD] = status
        self.owners.statuses[WORKER] = None
        self.put(controller_view(attempts=[attempt_view('build-1-a2', started='2026-11-26T11:00:00Z',
                                                                       confirmed=True)]))
        view = self.projected()
        self.assertEqual(view['progress'], dict(observed_at='2026-11-26T11:59:58Z', stale=False,
                                                head=dict(workers=1, capacity=8, assigned=3, jobs_done=120),
                                                workers=dict(workers=2, capacity=32, assigned=9, jobs_done=410)))
        head = {m['name']: m for m in self.app.cluster()['machines']}['head']
        self.assertEqual((head['state'], head['max_slots'], head['free_bytes'], head['total_bytes'], head['revision']),
                         ('coordinating', 8, 123456789, 987654321, 'a' * 40))
        self.assertEqual(head['attempts'], ['build-1-a2'])
        self.assertEqual(head['observed_at'], '2026-11-26T12:00:00Z')
        self.assertEqual(head['host'], dict(cpus=16, load1=3.5, memory_total_bytes=68719476736,
                                            memory_available_bytes=10737418240))

    # Diff of a patch build

    REPOSITORY = 'https://github.com/example-org/rh'

    def patched(self, files=(), deleted=(), repository=REPOSITORY, name='build-1'):
        view = controller_view(name)
        view['request'].update(patch='d' * 64, repository=repository)
        self.put(view)
        self.owners.patches[name] = dict(version=2, base='a' * 40, files=list(files), deleted=list(deleted))

    def base(self, path, data):
        self.owners.raw['/example-org/rh/' + 'a' * 40 + '/' + urllib.parse.quote(path)] = data

    @staticmethod
    def changed(path, text=None, content='text', mode=0o644):
        return dict(path=path, mode=mode, size=len(text or ''), content=content, text=text)

    def test_request_names_its_repository_and_patch_only(self):
        self.patched(repository=self.REPOSITORY)
        view = self.projected()
        self.assertEqual((view['repository'], view['patch']), (self.REPOSITORY, True))
        self.assertNotIn('d' * 64, json.dumps(view))
        for bad in ('https://github.com/../x', 'https://gitlab.com/o/r', 'https://github.com/o/r/tree/main',
                    'https://github.com/o/..', 'javascript:alert(1)', 7):
            self.patched(repository=bad)
            self.assertIsNone(self.projected()['repository'], bad)
        self.put(controller_view())
        self.assertEqual((self.projected()['repository'], self.projected()['patch']), (None, False))

    def test_patch_diff_compares_with_the_github_base(self):
        self.base('lean-toolchain', b'leanprover/lean4:v4.0.0\n')
        self.base('Main.lean', b'def a := 1\ndef b := 2\n')
        self.base('Old.lean', b'theorem gone : True := trivial\n')
        self.base('Same.lean', b'same\n')
        self.base('Dir/Space name.lean', b'x\n')
        self.patched(files=[self.changed('Main.lean', 'def a := 1\ndef b := 3 -- <script>\n'),
                            self.changed('New.lean', 'def n := 0\n', mode=0o755),
                            self.changed('Data.bin', content='binary'),
                            self.changed('Same.lean', 'same\n'),
                            self.changed('Dir/Space name.lean', 'y\n')],
                     deleted=['Old.lean'])
        diff = self.app.diff('build-1')
        self.assertEqual(set(diff), {'updated_at', 'request_id', 'base', 'repository', 'base_available', 'complete',
                                     'files', 'omitted_files'})
        self.assertEqual((diff['base'], diff['repository'], diff['base_available'], diff['omitted_files']),
                         ('a' * 40, self.REPOSITORY, True, 0))
        files = {f['path']: f for f in diff['files']}
        self.assertEqual([f['path'] for f in diff['files']], sorted(files))
        self.assertEqual({path: (f['change'], f['mode'], f['note']) for path, f in files.items()}, {
            'Main.lean': ('modified', '0644', None), 'New.lean': ('added', '0755', None),
            'Data.bin': (None, '0644', 'binary'), 'Same.lean': ('modified', '0644', 'unchanged'),
            'Dir/Space name.lean': ('modified', '0644', None), 'Old.lean': ('deleted', None, None)})
        self.assertEqual(files['Main.lean']['diff'].splitlines(),
                         ['--- a/Main.lean', '+++ b/Main.lean', '@@ -1,2 +1,2 @@', ' def a := 1', '-def b := 2',
                          '+def b := 3 -- <script>'])
        self.assertTrue(files['New.lean']['diff'].startswith('--- /dev/null\n+++ b/New.lean\n'))
        self.assertTrue(files['Old.lean']['diff'].endswith('-theorem gone : True := trivial'))
        self.assertIsNone(files['Data.bin']['diff'])
        # The base of each shown file comes from GitHub at the base commit; nothing else does.
        raw = sorted(url[len(observer.RAW_ORIGIN):] for url, _, _ in self.owners.calls if url.startswith(observer.RAW_ORIGIN))
        self.assertEqual(raw, sorted('/example-org/rh/' + 'a' * 40 + '/' + p for p in
                                     ('lean-toolchain', 'Main.lean', 'New.lean', 'Same.lean', 'Dir/Space%20name.lean', 'Old.lean')))
        self.assertTrue(all(receiver is None for url, receiver, _ in self.owners.calls if url.startswith(observer.RAW_ORIGIN)))
        self.assertNotIn('d' * 64, json.dumps(diff))
        # The diff is kept: a second read asks nobody.
        calls = len(self.owners.calls)
        self.assertIs(self.app.diff('build-1'), diff)
        self.assertEqual(len(self.owners.calls), calls)

    def test_patch_diff_without_a_readable_base_claims_no_change_kind(self):
        # A private repository answers 404 for every file, also for lean-toolchain.
        files = [self.changed('Main.lean', 'def a := 1\n')]
        for repository in (self.REPOSITORY, 'https://gitlab.com/o/r'):
            with self.subTest(repository=repository):
                self.owners.calls.clear()
                self.patched(files=files, deleted=['Old.lean'], repository=repository)
                self.app.diffs = observer.Flights()
                diff = self.app.diff('build-1')
                self.assertFalse(diff['base_available'])
                # Only a failed read of a GitHub repository can pass later.
                self.assertEqual(diff['complete'], repository != self.REPOSITORY)
                self.assertEqual([(f['path'], f['change'], f['diff'], f['note']) for f in diff['files']],
                                 [('Main.lean', None, None, 'base_unavailable'), ('Old.lean', 'deleted', None, 'base_unavailable')])
                self.assertLessEqual(self.owners.count(observer.RAW_ORIGIN), 1)

    def test_patch_diff_shows_line_ends_as_git_does(self):
        # Git's lines end at line feeds only. A missing last line feed and a
        # carriage return are changes that the diff shows; a removed Lean
        # comment is a removed line.
        self.assertEqual(observer.unified('A.lean', 'a\nb', 'a\nb\n').split('\n')[3:],
                         [' a', '-b', '\\ No newline at end of file', '+b'])
        self.assertEqual(observer.unified('A.lean', 'a\r\nb\n', 'a\nb\n').split('\n')[3:], ['-a\u240d', '+a', ' b'])
        self.assertEqual(observer.unified('A.lean', '-- c\nd\x0ce\n', 'd\x0ce\n').split('\n')[3:], ['--- c', ' d\x0ce'])

    def test_patch_diff_rendering_has_a_time_budget(self):
        self.base('lean-toolchain', b'leanprover/lean4:v4.0.0\n')
        self.base('A.lean', b'a\n')
        self.base('B.lean', b'b\n')
        self.patched(files=[self.changed('A.lean', 'a2\n'), self.changed('B.lean', 'b2\n')])
        with patch.object(observer, 'DIFF_RENDER_SECONDS', -1):
            diff = self.app.diff('build-1')
        self.assertEqual([(f['path'], f['change'], f['diff'], f['note']) for f in diff['files']],
                         [('A.lean', 'modified', None, 'omitted'), ('B.lean', 'modified', None, 'omitted')])
        self.assertTrue(diff['complete'])

    def test_patch_diff_is_bounded(self):
        self.base('lean-toolchain', b'leanprover/lean4:v4.0.0\n')
        self.base('Big.lean', b'x' * (observer.BASE_BYTES + 1))
        self.base('Long.lean', b'')
        self.patched(files=[self.changed('Big.lean', 'y\n'), self.changed('Huge.lean', content='large'),
                            self.changed('Long.lean', ''.join('line %d\n' % i for i in range(4000)))]
                     + [self.changed('More/%03d.lean' % i, 'z\n') for i in range(observer.DIFF_FILES)])
        with patch.object(observer, 'DIFF_FILE_BYTES', 4096):
            diff = self.app.diff('build-1')
        files = {f['path']: f for f in diff['files']}
        self.assertEqual((files['Big.lean']['change'], files['Big.lean']['note']), ('modified', 'large'))
        self.assertEqual((files['Huge.lean']['change'], files['Huge.lean']['note']), (None, 'large'))
        long = files['Long.lean']
        self.assertEqual((long['change'], long['note']), ('modified', 'truncated'))
        self.assertLessEqual(len(json.dumps(long['diff'])), 4096)
        self.assertTrue(long['diff'].endswith('\n+line %d' % (long['diff'].count('\n') - 3)))
        # Only DIFF_FILES bases are read; the rest of the files say so.
        self.assertEqual(self.owners.count(observer.RAW_ORIGIN), 1 + observer.DIFF_FILES)
        self.assertEqual(files['More/099.lean']['note'], 'omitted')
        # The answer stays within its bound and counts the files that it leaves out.
        self.app.diffs = observer.Flights()
        with patch.object(observer, 'DIFF_ANSWER', 2048):
            small = self.app.diff('build-1')
        self.assertLessEqual(len(json.dumps(small, separators=(',', ':'))), 2048 + 512)
        self.assertGreater(small['omitted_files'], 0)
        self.assertEqual(len(small['files']) + small['omitted_files'], len(diff['files']))

    def test_patch_diff_refuses_foreign_plain_and_invalid_patches(self):
        self.put(controller_view())
        with self.assertRaises(FileNotFoundError):
            self.app.diff('build-1')
        self.patched(name='foreign')
        self.owners.controllers['foreign']['request']['project'] = 'private-project'
        for name in ('foreign', 'missing', '../build-1'):
            with self.subTest(name=name), self.assertRaises(FileNotFoundError):
                self.app.diff(name)
        for bad in (dict(base='c' * 40), dict(files=[self.changed('../escape', 'x')]), dict(deleted=['/abs']),
                    dict(files=[self.changed('A.lean', 'x', content='binary')]), dict(files=[self.changed('A.lean', 'x', mode=0o777)]),
                    dict(files=[self.changed('A.lean', 'a\x00b')]), dict(version=1)):
            with self.subTest(bad=bad):
                self.patched()
                self.owners.patches['build-1'].update(bad)
                self.app.diffs = observer.Flights()
                with self.assertRaises(observer.Unavailable):
                    self.app.diff('build-1')

    # HTTP

    def test_http_authentication_routes_and_no_mutation(self):
        self.put(controller_view(state='queued'))
        server = observer.Server(('127.0.0.1', 0), observer.handler(self.app))
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)

        def call(path, authenticated=True, method='GET'):
            with closing(http.client.HTTPConnection(*server.server_address, timeout=5)) as connection:
                headers = {'Authorization': 'Bearer ' + self.tokens['observer-token']} if authenticated else {}
                connection.request(method, path, headers=headers)
                response = connection.getresponse()
                return response.status, response.read(), dict(response.headers)
        self.assertEqual(call('/v1/queue', False)[0], 401)
        status, body, headers = call('/v1/queue')
        self.assertEqual((status, headers['Cache-Control']), (200, 'no-store'))
        self.assertEqual(json.loads(body)['requests'][0]['id'], 'build-1')
        self.assertEqual(call('/v1/request/build-1', False)[0], 401)
        status, body, _ = call('/v1/request/build-1')
        self.assertEqual((status, json.loads(body)['request']['state']), (200, 'queued'))
        for path in ('/v1/log/../build-1', '/v1/log/%2e%2e', '/v1/queue?secret=x', '/v1/hosts',
                     '/v1/request/missing', '/v1/request/../build-1', '/v1/request/build-1?x=y',
                     '/v1/request/', '/v1/requests/build-1'):
            self.assertEqual(call(path)[0], 404)
        self.assertEqual(call('/v1/queue', method='POST')[0], 501)
        # The diff route serves patch builds only.
        self.assertEqual(call('/v1/diff/build-1', False)[0], 401)
        for path in ('/v1/diff/build-1', '/v1/diff/../build-1', '/v1/diff/'):
            self.assertEqual(call(path)[0], 404)
        # Another value never authenticates a dashboard call.
        for value in ('upstream-token' + 'u' * 40, self.tokens['observer-token'] + 'x'):
            with closing(http.client.HTTPConnection(*server.server_address, timeout=5)) as connection:
                connection.request('GET', '/v1/queue', headers={'Authorization': 'Bearer ' + value})
                self.assertEqual(connection.getresponse().status, 401)
        # An unavailable controller gives 503 without detail.
        self.fresh()
        self.owners.hooks[CONTROLLER + '/v1/observation/requests?limit=100'] = lambda: (_ for _ in ()).throw(OSError('private'))
        status, body, _ = call('/v1/queue')
        self.assertEqual(status, 503)
        self.assertNotIn(b'private', body)


if __name__ == '__main__':
    unittest.main()
