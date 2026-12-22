from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import hashlib
import http.server
import io
import json
from pathlib import Path
import shutil
import sys
import tempfile
import threading
import time
import unittest
from unittest.mock import patch
import urllib.error

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import configure
import native_cache_config as cache
import profile_sync


def sha(data):
    return hashlib.sha256(data).hexdigest()


READER = b'''[[cache.service]]
name = "cuenca"
kind = "s3"
artifactEndpoint = "http://10.79.0.10:8096/artifacts"
revisionEndpoint = "http://10.79.0.10:8096/revisions"
'''


class Gateway(http.server.ThreadingHTTPServer):
    """The profile routes of the cache service's read gateway (go/internal/cacheservice profileFile)."""

    def __init__(self, catalog):
        super().__init__(('127.0.0.1', 0), GatewayHandler)
        self.catalog = catalog
        self.answers = []
        # A (status, headers, body) tuple that every request gets instead.
        self.override = None
        self.daemon_threads = True


class GatewayHandler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def answer(self, status, headers=(), body=b''):
        self.server.answers.append((self.path, status))
        self.send_response(status)
        for name, value in headers:
            self.send_header(name, value)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.server.override is not None:
            return self.answer(*self.server.override)
        parts = self.path.split('/')
        if len(parts) != 5 or parts[1] != 'profiles' or not (self.server.catalog / parts[2] / parts[3]).is_dir():
            return self.answer(404)
        path = self.server.catalog / parts[2] / parts[3] / parts[4]
        if parts[4] != 'profile.json' and (not path.is_file() or sha(path.read_bytes()) + '.jsonl' != parts[4]):
            return self.answer(404)
        data = path.read_bytes()
        tag = '"%s"' % sha(data)
        if self.headers.get('If-None-Match') == tag:
            return self.answer(304, [('ETag', tag)])
        return self.answer(200, [('ETag', tag)], data)


class ProfileSyncTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.environment = CACHE_KEY
        source = self.root / 'operator' / 'rh'
        source.mkdir(parents=True)
        self.external = b'"external"\n'
        (source / 'reader.toml').write_bytes(READER)
        (source / self.environment.rsplit('_', 1)[0]).mkdir()
        (source / self.environment.rsplit('_', 1)[0] / 'base.jsonl').write_bytes(self.external)
        profile = dict(config='reader.toml', config_sha256=sha(READER),
                       scope='owner/repo',
                       mappings=[dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.external), package='Mathlib')])
        (source / 'profile.json').write_text(json.dumps(profile))
        # The replica on the head and the authoritative catalog on the control node start equal.
        self.replica = self.root / 'replica'
        cache.stage_catalog(self.root / 'operator', self.replica, {PIN: TABLE[PIN]})
        self.control = self.root / 'control'
        shutil.copytree(self.replica, self.control)
        self.gateway = Gateway(self.control)
        threading.Thread(target=self.gateway.serve_forever, args=(0.02,), daemon=True).start()
        self.addCleanup(self.gateway.server_close)
        self.addCleanup(self.gateway.shutdown)
        self.origin = 'http://127.0.0.1:%d' % self.gateway.server_address[1]

    def advance(self, data=b'"private"\n', **changes):
        """What the cache service does after a publication: add a private map and select it."""
        directory = self.control / self.environment / 'rh'
        profile = json.loads((directory / 'profile.json').read_bytes())
        (directory / (sha(data) + '.jsonl')).write_bytes(data)
        profile['mappings'] = cache.external_mappings(profile) + [
            dict(path=cache.container_directory('rh', self.environment) + '/' + sha(data) + '.jsonl', sha256=sha(data))]
        profile.update(changes)
        encoded = (json.dumps(profile, sort_keys=True) + '\n').encode()
        (directory / 'profile.json').write_bytes(encoded)
        return encoded

    def sync(self, origin=None, **options):
        return profile_sync.sync_catalog(origin or self.origin, self.replica, **options)

    def profile_bytes(self):
        return (self.replica / self.environment / 'rh' / 'profile.json').read_bytes()

    def leftovers(self):
        return [p.name for p in self.replica.rglob('*') if p.name.startswith('.profile-sync-')]

    def test_attempt_sync_selects_only_its_installed_project(self):
        records = self.root / 'records'
        record = records / 'start-a1' / 'record.json'
        record.parent.mkdir(parents=True)
        record.write_text(json.dumps(dict(spec=dict(cache_key=self.environment, project='rh'))))
        # An unrelated earlier entry must not consume the attempt's time budget.
        (self.replica / self.environment / 'aaa').mkdir()
        ok, lines = self.sync(records=records, attempt='start-a1')
        self.assertTrue(ok, lines)
        self.assertEqual(len(lines), 1)
        self.assertEqual(self.gateway.answers, [(f'/profiles/{self.environment}/rh/profile.json', 304)])
        for invalid in [json.dumps(dict(spec=dict(cache_key=self.environment, project='../rh'))),
                        '[' * 10000 + ']' * 10000]:
            record.write_text(invalid)
            ok, lines = self.sync(records=records, attempt='start-a1')
            self.assertFalse(ok, lines)
            self.assertEqual(len(lines), 2)

    def test_old_private_maps_go_when_no_build_can_read_them(self):
        records = self.root / 'records'
        records.mkdir()
        first, second = b'"first"\n', b'"second"\n'
        replica = self.replica / self.environment / 'rh'

        def attempt(name):
            (records / name).mkdir()
            (records / name / 'record.json').write_text(json.dumps(dict(spec=dict(cache_key=self.environment))))

        # Each sync runs at the start of an attempt of the key, whose record
        # has no end mark yet; that attempt loads the profile after the sync.
        attempt('start-a1')
        self.advance(first)
        ok, lines = self.sync(records=records, attempt='start-a1')
        self.assertTrue(ok, lines)
        self.assertTrue((replica / (sha(first) + '.jsonl')).is_file())
        # Another running attempt of the key can still freeze the first map.
        attempt('running-a1')
        attempt('start-a2')
        self.advance(second)
        ok, lines = self.sync(records=records, attempt='start-a2')
        self.assertTrue(ok, lines)
        self.assertTrue((replica / (sha(first) + '.jsonl')).is_file())
        # After the end of the other attempts, the map goes; the selected map
        # and the external map stay.
        for name in ('start-a1', 'running-a1', 'start-a2'):
            (records / name / 'ended').write_text('')
        attempt('start-a4')
        ok, lines = self.sync(records=records, attempt='start-a4')
        self.assertTrue(ok, lines)
        self.assertIn('removed 1 old maps', lines[0])
        self.assertFalse((replica / (sha(first) + '.jsonl')).exists())
        self.assertTrue((replica / (sha(second) + '.jsonl')).is_file())
        self.assertTrue((replica / (sha(self.external) + '.jsonl')).is_file())
        # A record that cannot be read keeps every map.
        self.advance(b'"third"\n')
        (records / 'broken-a1').mkdir()
        (records / 'broken-a1' / 'record.json').write_text('{')
        ok, lines = self.sync(records=records, attempt='start-a4')
        self.assertTrue((replica / (sha(second) + '.jsonl')).is_file())

    def test_unchanged_profile_gets_304(self):
        before = self.profile_bytes()
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertEqual(lines, ['rh: unchanged ' + sha(before)])
        self.assertEqual(self.gateway.answers, [('/profiles/' + self.environment + '/rh/profile.json', 304)])
        self.assertEqual(self.profile_bytes(), before)

    def test_new_map_is_downloaded_and_profile_replaced(self):
        encoded = self.advance()
        ok, lines = self.sync()
        self.assertTrue(ok, lines)
        self.assertEqual(lines, ['rh: updated to ' + sha(encoded)])
        self.assertEqual(self.profile_bytes(), encoded)
        new_map = self.replica / self.environment / 'rh' / (sha(b'"private"\n') + '.jsonl')
        self.assertEqual(new_map.read_bytes(), b'"private"\n')
        for path in (new_map, self.replica / self.environment / 'rh' / 'profile.json'):
            self.assertEqual(path.stat().st_mode & 0o777, 0o644)
        cache.validate_catalog(self.replica / self.environment, self.environment, allow_retained=True)
        self.assertEqual(self.leftovers(), [])
        # The external map was there; only the private map was asked for.
        self.assertEqual([path for path, _ in self.gateway.answers],
                         ['/profiles/' + self.environment + '/rh/profile.json', '/profiles/' + self.environment + '/rh/' + sha(b'"private"\n') + '.jsonl'])
        self.assertEqual(self.sync(), (True, ['rh: unchanged ' + sha(encoded)]))

    def test_map_with_wrong_digest_is_refused(self):
        before = self.profile_bytes()
        self.advance()
        name = sha(b'"private"\n') + '.jsonl'
        (self.control / self.environment / 'rh' / name).write_bytes(b'"tampered"\n')
        real = GatewayHandler.do_GET

        def serve_tampered(handler):
            if handler.path.endswith(name):
                data = b'"tampered"\n'
                return handler.answer(200, [('ETag', '"%s"' % sha(data))], data)
            return real(handler)
        with patch.object(GatewayHandler, 'do_GET', serve_tampered):
            ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertRegex(lines[0], r'^rh: kept old [a-f0-9]{64}: gateway map does not match its name$')
        self.assertEqual(self.profile_bytes(), before)
        self.assertFalse((self.replica / self.environment / 'rh' / name).exists())
        self.assertEqual(self.leftovers(), [])

    def test_changed_reader_policy_is_refused(self):
        before = self.profile_bytes()
        for changes in (dict(scope='owner/other'),
                        dict(mathlib_cache_directory='/state/elsewhere'),
                        dict(config_sha256='0' * 64)):
            with self.subTest(changes=changes):
                shutil.rmtree(self.control / self.environment / 'rh')
                shutil.copytree(self.replica / self.environment / 'rh', self.control / self.environment / 'rh')
                self.advance(**changes)
                ok, lines = self.sync()
                self.assertTrue(ok)
                self.assertIn('kept old', lines[0])
                self.assertIn('reader policy', lines[0])
                self.assertEqual(self.profile_bytes(), before)

    def test_new_catalog_generation_is_taken(self):
        # The control node gives the project a new generation when its catalog starts over.
        encoded = self.advance(catalog_generation='a' * 32)
        ok, lines = self.sync()
        self.assertTrue(ok, lines)
        self.assertEqual(lines, ['rh: updated to ' + sha(encoded)])
        self.assertEqual(json.loads(self.profile_bytes())['catalog_generation'], 'a' * 32)
        encoded = self.advance(catalog_generation='b' * 32)
        self.assertEqual(self.sync(), (True, ['rh: updated to ' + sha(encoded)]))
        cache.validate_catalog(self.replica / self.environment, self.environment, allow_retained=True)
        self.advance(catalog_generation='not hex')
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertIn('kept old', lines[0])
        self.assertEqual(json.loads(self.profile_bytes())['catalog_generation'], 'b' * 32)

    def test_start_over_after_a_reader_migration_is_taken(self):
        # The control node and the head install the same catalog, then a changed reader configuration (a
        # migration of the installed profiles). Then the project's catalog on the control node starts over.
        operator, key = self.root / 'operator', self.environment

        def install(name, start_over=False):
            stage = self.root / name
            cache.stage_catalog(operator, stage, {PIN: TABLE[PIN]})
            if start_over:
                shutil.rmtree(self.control / key / 'rh')
            else:
                cache.install_key(stage / key, key, True, self.replica / key)
            cache.install_key(stage / key, key, True, self.control / key, mint=True)

        for path in (self.replica / key, self.control / key):
            shutil.rmtree(path)
        install('first')
        self.assertTrue(self.sync()[0])
        first = json.loads(self.profile_bytes())['catalog_generation']
        reader = operator / 'rh' / 'reader.toml'
        reader.write_bytes(READER + b'# changed\n')
        profile = json.loads((operator / 'rh' / 'profile.json').read_text())
        (operator / 'rh' / 'profile.json').write_text(json.dumps(dict(profile, config_sha256=sha(reader.read_bytes()))))
        install('migrated')
        install('over', start_over=True)
        control = json.loads((self.control / key / 'rh' / 'profile.json').read_text())
        self.assertNotEqual(control['catalog_generation'], first)
        ok, lines = self.sync()
        self.assertTrue(ok, lines)
        self.assertRegex(lines[0], '^rh: updated to ')
        self.assertEqual(json.loads(self.profile_bytes()), control)
        cache.validate_catalog(self.replica / key, key, allow_retained=True)

    def test_a_catalog_of_the_earlier_layout_converts_without_losing_its_maps(self):
        # An earlier release installed the reader configuration as config.toml, on the control node and
        # on the head.
        operator, key = self.root / 'operator', self.environment
        stage = self.root / 'stage'
        cache.stage_catalog(operator, stage, {PIN: TABLE[PIN]})
        for path in (self.replica / key, self.control / key):
            shutil.rmtree(path)
        cache.install_key(stage / key, key, True, self.replica / key)
        cache.install_key(stage / key, key, True, self.control / key)
        for directory in (self.replica / key / 'rh', self.control / key / 'rh'):
            profile = json.loads((directory / 'profile.json').read_text())
            (directory / cache.config_name(profile)).rename(directory / 'config.toml')
            profile['config'] = cache.container_directory('rh', key) + '/config.toml'
            (directory / 'profile.json').write_text(json.dumps(profile, sort_keys=True) + '\n')
        encoded = self.advance()
        private = json.loads(encoded)['mappings'][-1]
        self.assertTrue(self.sync()[0])
        self.assertEqual(self.profile_bytes(), encoded)
        # The operator starts the catalog over before the new install converts it.
        generation = cache.start_over('rh', self.control)[key]
        # The new install converts each node; the accepted map stays, and so does the generation.
        cache.install_key(stage / key, key, True, self.replica / key)
        cache.install_key(stage / key, key, True, self.control / key, mint=True)
        control = json.loads((self.control / key / 'rh' / 'profile.json').read_text())
        self.assertEqual((control['catalog_generation'], control['mappings'][-1]), (generation, private))
        self.assertTrue(control['config'].endswith('/' + cache.config_name(control)))
        ok, lines = self.sync()
        self.assertTrue(ok, lines)
        self.assertRegex(lines[0], '^rh: updated to ')
        self.assertEqual(json.loads(self.profile_bytes()), control)
        for catalog in (self.replica, self.control):
            cache.validate_catalog(catalog / key, key, allow_retained=True)

    def test_changed_external_mapping_is_refused(self):
        directory = self.control / self.environment / 'rh'
        profile = json.loads((directory / 'profile.json').read_bytes())
        profile['mappings'] = []
        (directory / 'profile.json').write_text(json.dumps(profile))
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertIn('reader policy', lines[0])

    def test_map_outside_the_project_is_refused(self):
        directory = self.control / self.environment / 'rh'
        profile = json.loads((directory / 'profile.json').read_bytes())
        for sha256 in ('../../x', 'A' * 64):
            with self.subTest(sha256=sha256):
                profile['mappings'] = cache.external_mappings(profile) + [
                    dict(path=cache.container_directory('rh', self.environment) + '/' + sha256 + '.jsonl', sha256=sha256)]
                (directory / 'profile.json').write_text(json.dumps(profile))
                ok, lines = self.sync()
                self.assertTrue(ok)
                self.assertIn('kept old', lines[0])
                self.assertFalse((self.root / 'x.jsonl').exists())

    def test_gateway_down_keeps_a_valid_replica(self):
        before = self.profile_bytes()
        self.gateway.shutdown()
        self.gateway.server_close()
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertRegex(lines[0], r'^rh: kept old [a-f0-9]{64}: gateway unreachable')
        self.assertEqual(self.profile_bytes(), before)

    def test_gateway_down_without_a_valid_replica_fails(self):
        (self.replica / self.environment / 'rh' / (sha(self.external) + '.jsonl')).unlink()
        self.gateway.shutdown()
        self.gateway.server_close()
        ok, lines = self.sync()
        self.assertFalse(ok)
        self.assertRegex(lines[0], r'^rh: no valid replica: .*; gateway: gateway unreachable')
        # The gateway can complete a replica whose profile and reader policy are intact.
        missing = self.root / 'missing'
        shutil.copytree(self.replica, missing)
        restored = Gateway(self.control)
        threading.Thread(target=restored.serve_forever, args=(0.02,), daemon=True).start()
        self.addCleanup(restored.server_close)
        self.addCleanup(restored.shutdown)
        self.advance()
        ok, lines = profile_sync.sync_catalog('http://127.0.0.1:%d' % restored.server_address[1], missing)
        self.assertTrue(ok, lines)
        cache.validate_catalog(missing / self.environment, self.environment, allow_retained=True)

    def test_unchanged_answer_needs_a_complete_replica(self):
        (self.replica / self.environment / 'rh' / (sha(self.external) + '.jsonl')).write_bytes(b'"changed"\n')
        ok, lines = self.sync()
        self.assertFalse(ok)
        self.assertIn('no valid replica', lines[0])

    def test_garbage_answers_keep_the_replica(self):
        before = self.profile_bytes()
        for override in ((200, [('ETag', '"%s"' % sha(b'not json'))], b'not json'),
                         (200, [('ETag', '"%s"' % ('0' * 64))], before),
                         (200, [], before),
                         (500, [], b'error'),
                         (302, [('Location', 'http://10.0.0.1:1/')], b''),
                         (304, [], b'')):
            with self.subTest(status=override[0], headers=override[1]):
                self.gateway.override = override
                ok, lines = self.sync()
                self.assertTrue(ok)
                if override[0] == 304:
                    self.assertIn('unchanged', lines[0])
                else:
                    self.assertIn('kept old', lines[0])
                self.assertEqual(self.profile_bytes(), before)

    def test_answers_are_bounded(self):
        data = b'x' * 100
        self.gateway.override = (200, [('ETag', '"%s"' % sha(data))], data)
        with self.assertRaisesRegex(profile_sync.Unavailable, 'bound'):
            profile_sync.fetch(profile_sync.opener(), self.origin + '/profiles/' + self.environment + '/rh/profile.json', 99, time.monotonic() + 30)
        self.assertEqual(profile_sync.fetch(profile_sync.opener(), self.origin + '/profiles/' + self.environment + '/rh/profile.json', 100,
                                            time.monotonic() + 30), data)
        with self.assertRaisesRegex(profile_sync.Unavailable, 'time limit'):
            profile_sync.fetch(profile_sync.opener(), self.origin + '/profiles/' + self.environment + '/rh/profile.json', 100, 0)

    def test_link_in_place_of_the_profile_is_refused(self):
        profile = self.replica / self.environment / 'rh' / 'profile.json'
        target = self.root / 'elsewhere.json'
        target.write_bytes(profile.read_bytes())
        profile.unlink()
        profile.symlink_to(target)
        self.advance()
        ok, lines = self.sync()
        self.assertFalse(ok)
        self.assertIn('no valid replica', lines[0])
        self.assertTrue(profile.is_symlink())
        self.assertEqual(target.read_bytes(), profile.read_bytes())
        self.assertEqual(self.gateway.answers, [])

    def test_link_in_place_of_a_map_is_refused(self):
        before = self.profile_bytes()
        self.advance()
        target = self.root / 'private.jsonl'
        target.write_bytes(b'"private"\n')
        link = self.replica / self.environment / 'rh' / (sha(b'"private"\n') + '.jsonl')
        link.symlink_to(target)
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertIn('kept old', lines[0])
        self.assertTrue(link.is_symlink())
        self.assertEqual(self.profile_bytes(), before)

    def test_link_in_place_of_a_project_is_refused(self):
        moved = self.root / 'moved'
        (self.replica / self.environment / 'rh').rename(moved)
        (self.replica / self.environment / 'rh').symlink_to(moved)
        ok, lines = self.sync()
        self.assertFalse(ok)
        self.assertIn('catalog', lines[0])

    def test_profile_replacement_is_atomic(self):
        before = self.profile_bytes()
        self.advance()
        with patch.object(profile_sync.os, 'replace', side_effect=OSError('disk failed')):
            ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertIn('kept old', lines[0])
        self.assertEqual(self.profile_bytes(), before)
        self.assertEqual(self.leftovers(), [])
        # The map arrived before the failure; the next run uses it and only replaces the profile.
        self.gateway.answers.clear()
        inode = (self.replica / self.environment / 'rh' / 'profile.json').stat().st_ino
        ok, lines = self.sync()
        self.assertTrue(ok)
        self.assertIn('updated', lines[0])
        self.assertEqual([path for path, _ in self.gateway.answers], ['/profiles/' + self.environment + '/rh/profile.json'])
        self.assertNotEqual((self.replica / self.environment / 'rh' / 'profile.json').stat().st_ino, inode)
        self.assertEqual(self.leftovers(), [])

    def test_sync_takes_the_advance_lock(self):
        taken = []
        real = cache.fcntl.flock
        with patch.object(cache.fcntl, 'flock', side_effect=lambda f, op: (taken.append(op), real(f, op))):
            self.sync()
        self.assertEqual(taken, [cache.fcntl.LOCK_EX])
        self.assertTrue((self.replica / self.environment / '.rh-advance.lock').is_file())
        # Dot names are not projects.
        self.assertEqual(cache.catalog_entries(self.replica / self.environment), ['rh'])

    def test_main_reports_and_exits(self):
        def down(*args, **kwargs):
            raise urllib.error.URLError('refused')

        class Down:
            open = staticmethod(down)
        argv = ['--gateway', 'http://10.79.0.10:8096', '--catalog', str(self.replica), '--timeout', '5']
        with patch.object(profile_sync.os, 'geteuid', return_value=0), \
                patch.object(profile_sync, 'opener', return_value=Down()), \
                patch('sys.stdout', new_callable=io.StringIO) as output:
            self.assertEqual(profile_sync.main(argv), 0)
            self.assertIn('rh: kept old', output.getvalue())
            (self.replica / self.environment / 'rh' / 'profile.json').unlink()
            self.assertEqual(profile_sync.main(argv), 1)
            self.assertIn('rh: no valid replica', output.getvalue())
        with patch.object(profile_sync.os, 'geteuid', return_value=1000), \
                patch('sys.stderr', new_callable=io.StringIO):
            self.assertEqual(profile_sync.main(argv), 1)

    def test_gateway_url_is_a_private_origin(self):
        self.assertEqual(profile_sync.parse_gateway('http://10.79.0.10:8096'), 'http://10.79.0.10:8096')
        self.assertEqual(profile_sync.parse_gateway('http://10.79.0.10:8096/'), 'http://10.79.0.10:8096')
        for value in ('https://10.79.0.10:8096', 'http://10.79.0.10', 'http://8.8.8.8:8096', 'http://127.0.0.1:8096',
                      'http://user@10.79.0.10:8096', 'http://10.79.0.10:8096/profiles', 'http://10.79.0.10:8096?x=1',
                      'http://cache.internal:8096'):
            with self.subTest(value=value), self.assertRaises(ValueError):
                profile_sync.parse_gateway(value)
        with patch('sys.stderr', new_callable=io.StringIO), self.assertRaises(SystemExit):
            profile_sync.main(['--gateway', 'http://8.8.8.8:8096', '--catalog', str(self.replica)])

    def test_reader_configuration_names_the_gateway(self):
        self.assertEqual(profile_sync.gateway(self.replica), 'http://10.79.0.10:8096')
        other = self.replica / self.environment / 'other'
        shutil.copytree(self.replica / self.environment / 'rh', other)
        profile = json.loads((other / 'profile.json').read_bytes())
        config = READER.replace(b'10.79.0.10', b'10.79.0.11')
        (other / (sha(config) + '.toml')).write_bytes(config)
        profile.update(config=cache.container_directory('other', self.environment) + '/' + sha(config) + '.toml', config_sha256=sha(config),
                       scope='owner/other', mappings=[dict(m, path=m['path'].replace('/rh/', '/other/'))
                                                      for m in profile['mappings']])
        (other / 'profile.json').write_text(json.dumps(profile))
        with self.assertRaisesRegex(ValueError, 'one gateway'):
            profile_sync.gateway(self.replica)
        public = READER.replace(b'http://10.79.0.10:8096', b'https://cache.example.org')
        (other / (sha(public) + '.toml')).write_bytes(public)
        profile.update(config=cache.container_directory('other', self.environment) + '/' + sha(public) + '.toml', config_sha256=sha(public))
        (other / 'profile.json').write_text(json.dumps(profile))
        with self.assertRaisesRegex(ValueError, 'not a private gateway'):
            profile_sync.gateway(self.replica)

    def test_replica_is_kept_on_every_host_with_a_native_catalog(self):
        self.assertFalse(profile_sync.replica(dict(role='worker')))
        with patch.object(profile_sync, 'enabled', return_value=True):
            self.assertTrue(profile_sync.replica(dict(role='worker', native_lake_cache=True)))

    def test_attempt_unit_runs_the_sync_before_start(self):
        systemd = self.root / 'systemd'
        configure.install_profile_sync('http://10.79.0.10:8096', systemd)
        dropin = systemd / configure.PROFILE_SYNC_DROPIN
        self.assertEqual(dropin.read_text(), '[Service]\nExecStartPre=+/usr/bin/python3 -I '
                         '/opt/cuenca/deployment/host/profile_sync.py --gateway http://10.79.0.10:8096 '
                         '--catalog /etc/cuenca/native-lake-cache --attempt %i\n')
        self.assertEqual(dropin.stat().st_mode & 0o777, 0o644)
        self.assertEqual(dropin.parent.name, 'cuenca-attempt@.service.d')
        configure.install_profile_sync(None, systemd)
        self.assertFalse(dropin.exists())
        with self.assertRaises(ValueError):
            configure.install_profile_sync('http://8.8.8.8:8096', systemd)

    def test_installation_sync_stops_without_a_valid_replica(self):
        self.advance()
        with patch.object(profile_sync, 'parse_gateway', side_effect=lambda value: value), \
                patch('sys.stdout', new_callable=io.StringIO) as output:
            configure.sync_replica(self.origin, self.replica)
            self.assertIn('profile sync: rh: updated', output.getvalue())
            (self.replica / self.environment / 'rh' / 'profile.json').unlink()
            with self.assertRaises(SystemExit):
                configure.sync_replica(self.origin, self.replica)

    def test_script_runs_isolated(self):
        # python3 -I leaves the script's directory off sys.path; the script adds it.
        import subprocess
        result = subprocess.run([sys.executable, '-I', str(Path(profile_sync.__file__)), '--help'],
                                capture_output=True, text=True, cwd=self.root)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertIn('--gateway', result.stdout)


if __name__ == '__main__':
    unittest.main()
