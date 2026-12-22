from toolchain_fixture import PIN, CACHE_KEY, SET, TABLE, HOST_TABLE
import hashlib
import json
import os
from pathlib import Path
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import native_cache_config as cache
import launch


def sha(data):
    return hashlib.sha256(data).hexdigest()


def select_map(directory, path, map_sha, environment, expected):
    """What the cache service does when it publishes (go/internal/cacheservice advance):
    keep the external maps and select one private accepted map."""
    directory = Path(directory)
    assert sha((directory / 'profile.json').read_bytes()) == expected
    profile = cache.validate_payload(directory, environment, allow_retained=True)
    data = Path(path).read_bytes()
    assert sha(data) == map_sha
    (directory / (map_sha + '.jsonl')).write_bytes(data)
    profile['mappings'] = cache.external_mappings(profile) + [
        dict(path=cache.profile_directory(profile) + '/' + map_sha + '.jsonl', sha256=map_sha)]
    encoded = (json.dumps(profile, sort_keys=True) + '\n').encode()
    (directory / 'profile.json').write_bytes(encoded)
    return dict(profile_sha256=sha(encoded), map_sha256=map_sha, profile=profile)


class NativeCacheConfigTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name).resolve()
        # The operator's catalog: one directory per controller project.
        self.source = self.root / 'operator' / 'rh'; self.source.mkdir(parents=True)
        self.destination = self.root / 'payload' / 'native-lake-cache'
        self.environment = CACHE_KEY
        self.config = b'''[[cache.service]]
name = "cuenca"
kind = "s3"
artifactEndpoint = "https://cache.example.org/artifacts"
revisionEndpoint = "https://cache.example.org/revisions"
hasPackageScopes = true
'''
        (self.source / self.environment.rsplit('_', 1)[0]).mkdir()
        self.mapping = b'"2026-03-17"\n'
        (self.source / 'reader.toml').write_bytes(self.config)
        (self.source / (self.environment.rsplit('_', 1)[0] + '/base.jsonl')).write_bytes(self.mapping)
        self.profile = dict(config='reader.toml', config_sha256=sha(self.config),
                            scope='cuenca/rh/' + self.environment,
                            mappings=[dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.mapping))])
        self.write_profile()

    def write_profile(self):
        (self.source / 'profile.json').write_text(json.dumps(self.profile))

    def stage(self):
        return cache.stage(self.source, self.destination, self.environment, 'rh')

    def host_config(self, **changes):
        return dict(dict(role='worker', max_running_attempts=1, overlay_ipv4='10.79.0.10', slots=4, max_workers=2, cpus=3,
                         memory_mb=6144, image='sha256:' + 'b' * 64, toolchains=HOST_TABLE), **changes)

    def test_stages_a_project_native_scope_without_rewriting_it(self):
        self.profile['scope'] = 'owner/project.v2'
        self.write_profile()
        self.assertEqual(self.stage()['scope'],self.profile['scope'])

    def test_stages_only_public_pinned_inputs_and_rewrites_paths(self):
        (self.source / 'credentials.json').write_text('never copied')
        generated = self.stage()
        # The reader configuration is named by its SHA-256, on the control node and on every head.
        self.assertEqual(generated['config'], cache.CONTAINER_ROOT + '/' + self.environment + '/rh/' + sha(self.config) + '.toml')
        self.assertEqual(generated['directory'], '/state/native-lake-cache/' + self.environment)

        self.assertEqual(generated['mappings'][0]['path'], cache.CONTAINER_ROOT + '/' + self.environment + '/rh/' + sha(self.mapping) + '.jsonl')
        self.assertEqual({p.name for p in self.destination.iterdir()}, {'profile.json', sha(self.config) + '.toml', sha(self.mapping) + '.jsonl'})
        self.assertEqual(cache.validate_payload(self.destination, self.environment), generated)
        (self.source / (self.environment.rsplit('_', 1)[0] + '/base.jsonl')).write_text('later edit')
        self.assertEqual((self.destination / (sha(self.mapping) + '.jsonl')).read_bytes(), self.mapping)
        self.assertTrue(all(p.stat().st_mode & 0o777 == 0o644 for p in self.destination.iterdir()))

    def test_environment_digest_and_unknown_fields_fail_closed(self):
        for field, value in [('cache_key', 'b' * 64), ('config_sha256', '0' * 64), ('upload_key', 'secret')]:
            with self.subTest(field=field):
                original = dict(self.profile)
                self.profile[field] = value; self.write_profile()
                with self.assertRaises(ValueError): self.stage()
                self.assertFalse(self.destination.exists())
                self.profile = original

    def test_mapping_authority_cannot_escape_private_view(self):
        for scope in ('org/../repo', 'org/./repo', 'org/repo/..', 'org/repo/.'):
            with self.subTest(scope=scope):
                self.profile['mappings'] = [dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.mapping),
                                                  service='upstream', scope=scope)]
                with self.assertRaisesRegex(ValueError, 'authority'):
                    cache.validate_profile(self.profile, self.environment)

    def test_dependency_package_rejects_paths_and_options(self):
        for name in ('', '../mathlib', 'mathlib/child', '--help', '.', 'foo-bar', 'x' * 201):
            with self.subTest(package=name):
                self.profile['mappings'] = [dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.mapping), package=name)]
                with self.assertRaisesRegex(ValueError, 'package'):
                    cache.validate_profile(self.profile, self.environment)

    def test_mathlib_cache_directory_is_explicit_and_pinned(self):
        for value in ('relative', '/state/../private', '/state//cache', ''):
            with self.subTest(directory=value):
                self.profile['mathlib_cache_directory'] = value
                with self.assertRaisesRegex(ValueError, 'Mathlib'):
                    cache.validate_profile(self.profile, self.environment)
        self.profile['mathlib_cache_directory'] = '/state/artifact-cache/mathlib'
        self.write_profile()
        generated = self.stage()
        self.assertEqual(generated['mathlib_cache_directory'], self.profile['mathlib_cache_directory'] + '/' + self.environment)
        changed = dict(generated, mathlib_cache_directory='/state/other')
        self.assertNotEqual(cache.profile_identity(generated), cache.profile_identity(changed))

    def test_invalid_mapping_cleans_incomplete_payload(self):
        self.profile['mappings'][0]['sha256'] = '0' * 64; self.write_profile()
        with self.assertRaisesRegex(ValueError, 'digest'): self.stage()
        self.assertFalse(self.destination.exists())

    def test_credential_settings_and_authenticated_urls_are_rejected(self):
        for contents in [self.config + b'key = "secret"\n', self.config.replace(b'https://cache.', b'https://user:secret@cache.'),
                         self.config.replace(b'/artifacts"', b'/artifacts?token=secret"'),
                         b'[registry]\nkey="secret"\n' + self.config]:
            with self.subTest(contents=contents):
                with self.assertRaises(ValueError): cache.validate_reader_config(contents, 'cuenca')

    def test_native_reader_requires_revision_endpoint_even_for_explicit_maps(self):
        missing = b'\n'.join(line for line in self.config.split(b'\n') if not line.startswith(b'revisionEndpoint'))
        (self.source / 'reader.toml').write_bytes(missing)
        self.profile['config_sha256'] = sha(missing); self.write_profile()
        with self.assertRaisesRegex(ValueError, 'revisionEndpoint'):
            self.stage()
        self.assertFalse(self.destination.exists())
        # The endpoint is mandatory native syntax, even when cache add receives
        # an explicit local map and no request to the revision route is needed.
        cache.validate_reader_config(self.config.replace(b'https://cache.example.org', b'http://10.79.0.10:8096'), 'cuenca')

    def test_http_exception_is_only_an_rfc1918_listener_with_explicit_port(self):
        for endpoint in (b'http://10.79.0.10:8096', b'http://10.79.0.11:8097', b'http://192.168.0.1:8096',
                         b'http://172.16.5.4:1', b'http://172.31.255.254:65535'):
            with self.subTest(endpoint=endpoint):
                cache.validate_reader_config(self.config.replace(b'https://cache.example.org', endpoint), 'cuenca')
        for endpoint in (b'http://10.79.0.10', b'http://10.79.0.10:', b'http://10.79.0.10:0', b'http://10.79.0.10:65536',
                         b'http://10.79.0.10:08096', b'http://010.79.0.10:8096', b'http://127.0.0.1:8096',
                         b'http://0.0.0.0:8096', b'http://8.8.8.8:8096', b'http://169.254.169.254:80',
                         b'http://192.0.2.10:8096', b'http://100.64.0.1:8096', b'http://172.32.0.1:8096',
                         b'http://[fd00::1]:8096', b'http://cache.internal:8096', b'http://user@10.79.0.10:8096',
                         b'http://10.79.0.10:8096@elsewhere', b'http://10.79.0.10:8096?token=secret'):
            with self.subTest(endpoint=endpoint), self.assertRaises(ValueError):
                cache.validate_reader_config(self.config.replace(b'https://cache.example.org', endpoint), 'cuenca')

    def test_rfc1918_check_excludes_other_is_private_ranges(self):
        for host in ('10.0.0.1', '172.16.0.1', '172.31.255.255', '192.168.255.1'):
            self.assertTrue(cache.is_rfc1918(host), host)
        for host in ('0.0.0.0', '127.0.0.1', '169.254.1.1', '192.0.2.1', '198.18.0.1', '100.64.0.1',
                     '172.15.255.255', '172.32.0.0', '8.8.8.8', '::1', 'fd00::1', '010.0.0.1', None, 167772161):
            self.assertFalse(cache.is_rfc1918(host), host)

    def test_paths_cannot_escape_or_follow_links_or_block_on_fifo(self):
        for name in ['../reader.toml', '/etc/passwd', './reader.toml', 'nested/../reader.toml']:
            with self.assertRaises(ValueError): cache.relative_file(self.source, name)
        linked = self.source / 'link'; linked.symlink_to(self.source / 'reader.toml')
        with self.assertRaises(ValueError): cache.read_regular(linked, cache.MAX_PROFILE)
        fifo = self.source / 'fifo'; os.mkfifo(fifo)
        with self.assertRaises(ValueError): cache.read_regular(fifo, cache.MAX_PROFILE)

    def test_oversized_inputs_and_modified_payload_are_rejected(self):
        large = self.source / 'large'; large.write_bytes(b'x' * (cache.MAX_PROFILE + 1))
        with self.assertRaises(ValueError): cache.read_regular(large, cache.MAX_PROFILE)
        self.stage()
        (self.destination / 'credentials.json').write_text('not allowed')
        with self.assertRaisesRegex(ValueError, 'unreferenced'): cache.validate_payload(self.destination, self.environment)
        (self.destination / 'credentials.json').unlink()
        (self.destination / (sha(self.mapping) + '.jsonl')).write_text('changed')
        with self.assertRaisesRegex(ValueError, 'digest'): cache.validate_payload(self.destination, self.environment)

    def test_install_clears_disabled_config_without_touching_artifact_state(self):
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        installed = self.root / 'etc' / 'native-lake-cache'
        state = self.root / 'state'; state.mkdir(); (state / 'artifact').write_text('keep')
        cache.install_key(self.destination, self.environment, True, installed)
        self.assertEqual(cache.validate_catalog(installed, self.environment)['rh']['cache_key'], self.environment)
        # An installed flat profile is not a project directory: no migration, a refusal.
        (installed / 'profile.json').write_text('{}')
        with self.assertRaisesRegex(ValueError, 'unexpected entry'):
            cache.install_key(self.destination, self.environment, True, installed)
        empty = self.root / 'empty'; empty.mkdir()
        cache.install_key(empty / "native-lake-cache", self.environment, False, installed)
        self.assertFalse(installed.exists())
        self.assertEqual((state / 'artifact').read_text(), 'keep')

    def test_reconfigure_preserves_publisher_map_over_stale_operator_state(self):
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        installed = self.root / 'etc' / 'native-lake-cache'
        cache.install_key(self.destination, self.environment, True, installed)
        original = (installed / 'rh' / 'profile.json').read_bytes()
        data = b'"2026-03-17"\n["1111111111111111","2222222222222222.ltar"]\n'
        path = self.root/'next.jsonl'; path.write_bytes(data)
        updated = select_map(installed / 'rh', path, sha(data), self.environment, sha(original))
        cache.install_key(self.destination, self.environment, True, installed)
        self.assertEqual(sha((installed/'rh'/'profile.json').read_bytes()), updated['profile_sha256'])
        self.assertEqual((installed/'rh'/(sha(data)+'.jsonl')).read_bytes(), data)
        # Policy changes need deliberate migration, not an implicit map reset.
        changed = json.loads((self.destination/'rh'/'profile.json').read_text())
        changed['scope'] = 'cuenca/another/' + self.environment
        (self.destination/'rh'/'profile.json').write_text(json.dumps(changed))
        with self.assertRaisesRegex(ValueError, 'changes native cache scope'):
            cache.install_key(self.destination, self.environment, True, installed)
        self.assertEqual(sha((installed/'rh'/'profile.json').read_bytes()), updated['profile_sha256'])

    def test_install_updates_readers_and_external_maps_but_keeps_private_maps(self):
        self.profile['mappings'].insert(0, dict(self.profile['mappings'][0], package='mathlib'))
        self.write_profile()
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        installed = self.root / 'installed'
        cache.install_key(self.destination, self.environment, True, installed)
        project = installed / 'rh'
        live_map = self.root / 'live.jsonl'
        live_map.write_bytes(b'"2026-03-17"\n["1111111111111111","2222222222222222.ltar"]\n')
        live = select_map(project, live_map, sha(live_map.read_bytes()), self.environment,
                          sha((project / 'profile.json').read_bytes()))
        self.config += (b'\n[[cache.service]]\nname = "upstream"\nkind = "s3"\n'
                        b'artifactEndpoint = "https://upstream.example/artifacts"\n'
                        b'revisionEndpoint = "https://upstream.example/revisions"\n')
        (self.source / 'reader.toml').write_bytes(self.config)
        self.profile['config_sha256'] = sha(self.config)
        new_map = b'"2026-03-17"\n["3333333333333333","4444444444444444.ltar"]\n'
        (self.source / self.profile['mappings'][0]['path']).write_bytes(new_map)
        for mapping in self.profile['mappings']:
            mapping['sha256'] = sha(new_map)
        self.profile['mathlib_cache_directory'] = '/state/artifact-cache/mathlib'
        self.write_profile()
        shutil.rmtree(self.destination)
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        cache.install_key(self.destination, self.environment, True, installed)
        result = cache.validate_catalog(installed, self.environment, allow_retained=True)['rh']
        self.assertEqual(result['mappings'][1:], live['profile']['mappings'][1:])
        self.assertEqual(result['mappings'][0]['sha256'], sha(new_map))
        self.assertEqual((project / Path(result['config']).name).read_bytes(), self.config)
        self.assertEqual((project / (sha(new_map) + '.jsonl')).read_bytes(), new_map)
        self.assertEqual(result['mathlib_cache_directory'], '/state/artifact-cache/mathlib/' + self.environment)

    def test_reinstall_refuses_an_installed_profile_with_unknown_fields(self):
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        installed = self.root / 'etc' / 'native-lake-cache'
        cache.install_key(self.destination, self.environment, True, installed)
        data = b'"2026-03-17"\n["1111111111111111","2222222222222222.ltar"]\n'
        path = self.root / 'next.jsonl'; path.write_bytes(data)
        select_map(installed / 'rh', path, sha(data), self.environment, sha((installed / 'rh' / 'profile.json').read_bytes()))
        # A field of an earlier release: the current schema refuses the file.
        old = json.loads((installed / 'rh' / 'profile.json').read_text())
        (installed / 'rh' / 'profile.json').write_text(json.dumps(dict(old, remote_pack=True)))
        with self.assertRaisesRegex(ValueError, 'fields differ'):
            cache.validate_catalog(installed, self.environment, allow_retained=True)
        with self.assertRaisesRegex(ValueError, 'fields differ'):
            cache.install_key(self.destination, self.environment, True, installed)
        (installed / 'rh' / 'profile.json').write_text(json.dumps(old))
        # An installed profile that names a missing map is refused before any change.
        (installed / 'rh' / (sha(data) + '.jsonl')).unlink()
        before = (installed / 'rh' / 'profile.json').read_bytes()
        with self.assertRaisesRegex(ValueError, 'installed native cache profile of rh'):
            cache.plan_key(self.destination, self.environment, True, installed)
        self.assertEqual((installed / 'rh' / 'profile.json').read_bytes(), before)

    def baseline_payload(self):
        self.config += b"\n# new read-only baselines\n"
        (self.source / 'reader.toml').write_bytes(self.config)
        self.profile['config_sha256'] = sha(self.config)
        self.profile['mappings'].insert(0, dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.mapping), package='mathlib'))
        self.write_profile()
        payload = self.root / 'baselines' / 'native-lake-cache'
        cache.stage(self.source, payload, self.environment, 'rh')
        return payload

    def test_baseline_migration_keeps_live_private_maps_and_old_config(self):
        original = self.stage()
        old_config = self.config
        first = (self.destination / 'profile.json').read_bytes()
        live_map = self.root / 'live.jsonl'
        live_map.write_bytes(b'"2026-03-17"\n["1111111111111111","2222222222222222.ltar"]\n')
        live = select_map(self.destination, live_map, sha(live_map.read_bytes()), self.environment, sha(first))
        self.profile['mathlib_cache_directory'] = '/state/artifact-cache/mathlib'
        payload = self.baseline_payload()
        result = cache.advance_baselines(self.destination, payload, self.environment, live['profile_sha256'])
        updated = cache.validate_payload(self.destination, self.environment, allow_retained=True)
        self.assertEqual(updated, result['profile'])
        self.assertEqual(updated['mathlib_cache_directory'], '/state/artifact-cache/mathlib/' + self.environment)
        self.assertEqual(updated['mappings'][1:], live['profile']['mappings'])
        self.assertEqual(updated['mappings'][0]['package'], 'mathlib')
        self.assertEqual(updated['config'], cache.CONTAINER_ROOT + '/' + self.environment + '/rh/' + sha(self.config) + '.toml')
        self.assertEqual((self.destination / (sha(old_config) + '.toml')).read_bytes(), old_config)
        self.assertEqual((self.destination / Path(updated['config']).name).read_bytes(), self.config)
        self.assertEqual((self.destination / Path(original['mappings'][0]['path']).name).read_bytes(), self.mapping)
        self.assertEqual((self.destination / 'profile.json').read_bytes(), (json.dumps(updated, sort_keys=True) + '\n').encode())
        with self.assertRaisesRegex(ValueError, 'digest'):
            cache.advance_baselines(self.destination, payload, self.environment, live['profile_sha256'])
        again = cache.advance_baselines(self.destination, payload, self.environment, result['profile_sha256'])
        self.assertEqual(again['profile_sha256'], result['profile_sha256'])

    def test_baseline_migration_replaces_old_external_maps(self):
        self.profile['mappings'].insert(0, dict(self.profile['mappings'][0], package='batteries'))
        self.write_profile()
        current = self.stage()
        before = (self.destination / 'profile.json').read_bytes()
        self.profile['mappings'] = [dict(path=self.environment.rsplit('_', 1)[0] + '/base.jsonl', sha256=sha(self.mapping))]
        payload = self.baseline_payload()
        result = cache.advance_baselines(self.destination, payload, self.environment, sha(before))
        self.assertEqual([m.get('package') for m in result['profile']['mappings']], ['mathlib', None])
        self.assertEqual(result['profile']['mappings'][1], current['mappings'][1])

    def test_baseline_migration_is_atomic_and_resumes_after_interruption(self):
        self.stage()
        before = (self.destination / 'profile.json').read_bytes()
        payload = self.baseline_payload()
        with patch.object(Path, 'replace', side_effect=OSError('publication interrupted')):
            with self.assertRaises(OSError):
                cache.advance_baselines(self.destination, payload, self.environment, sha(before))
        self.assertEqual((self.destination / 'profile.json').read_bytes(), before)
        cache.validate_payload(self.destination, self.environment, allow_retained=True)
        immutable = self.destination / (sha(self.config) + '.toml')
        inode = immutable.stat().st_ino
        result = cache.advance_baselines(self.destination, payload, self.environment, sha(before))
        self.assertEqual(immutable.stat().st_ino, inode)
        self.assertEqual(cache.validate_payload(self.destination, self.environment, allow_retained=True), result['profile'])

    def test_baseline_migration_rejects_private_endpoint_changes(self):
        self.stage()
        before = (self.destination / 'profile.json').read_bytes()
        payload = self.baseline_payload()
        incoming = json.loads((payload / 'profile.json').read_bytes())
        changed = self.config.replace(b'https://cache.example.org/artifacts', b'https://other.example.org/artifacts')
        (payload / (sha(self.config) + '.toml')).rename(payload / (sha(changed) + '.toml'))
        (payload / (sha(changed) + '.toml')).write_bytes(changed)
        incoming['config_sha256'] = sha(changed)
        incoming['config'] = incoming['config'].replace(sha(self.config), sha(changed))
        (payload / 'profile.json').write_text(json.dumps(incoming))
        with self.assertRaisesRegex(ValueError, 'private cache service'):
            cache.advance_baselines(self.destination, payload, self.environment, sha(before))
        self.assertEqual((self.destination / 'profile.json').read_bytes(), before)
        self.assertFalse((self.destination / (sha(changed) + '.toml')).exists())

    def test_baseline_migration_rejects_policy_changes_and_corrupt_payload(self):
        self.stage()
        before = (self.destination / 'profile.json').read_bytes()
        payload = self.baseline_payload()
        profile_path = payload / 'profile.json'
        incoming = json.loads(profile_path.read_bytes())
        for field, value in [('cache_key', 'b' * 64), ('directory', '/state/other'),
                             ('service', 'other'), ('scope', 'cuenca/other')]:
            with self.subTest(field=field):
                profile_path.write_text(json.dumps(dict(incoming, **{field: value})))
                with self.assertRaises(ValueError):
                    cache.advance_baselines(self.destination, payload, self.environment, sha(before))
                self.assertEqual((self.destination / 'profile.json').read_bytes(), before)
        profile_path.write_text(json.dumps(incoming))
        (payload / (sha(self.config) + '.toml')).write_bytes(b'corrupt')
        with self.assertRaisesRegex(ValueError, 'digest'):
            cache.advance_baselines(self.destination, payload, self.environment, sha(before))
        self.assertEqual((self.destination / 'profile.json').read_bytes(), before)

    def test_profile_service_is_constant_and_outbox_is_available_on_every_host(self):
        staged = self.stage()
        self.assertEqual(staged['service'], cache.SERVICE)
        self.assertEqual(cache.validate_payload(self.destination, self.environment)['service'], 'cuenca')
        for role in ('head', 'worker'):
            config = self.host_config(role=role, native_cache_outbox=True)
            command = launch.runtime_command(config, 'host')
            self.assertEqual(command[command.index('--cache-outbox') + 1], '/state/host/cache-outbox')
            attempt = launch.runtime_command(config, 'attempt', 'attempt-1')
            self.assertEqual(attempt[attempt.index('--cache-outbox') + 1], '/state/host/cache-outbox')
        self.assertNotIn('--cache-outbox', launch.runtime_command(self.host_config(), 'host'))
        # The operator profile sets neither the service nor remote packing.
        for field, value in (('service', 'cuenca'), ('remote_pack', True)):
            with self.subTest(field=field):
                (self.source / 'profile.json').write_text(json.dumps(dict(self.profile, **{field: value})))
                with self.assertRaisesRegex(ValueError, 'fields differ'):
                    cache.load_operator_profile(self.source, self.environment)
        with self.assertRaises(ValueError): cache.outbox_arguments(self.host_config(native_cache_outbox='yes'))

    def test_attempt_and_host_select_profiles_by_project(self):
        config = self.host_config(native_lake_cache=True, native_cache_outbox=True)
        # The attempt selects its project's profile from the catalog; the host
        # refuses attempts of projects without a profile.
        attempt = launch.runtime_command(config, 'attempt', 'attempt-1')
        host = launch.runtime_command(config, 'host')
        for command in (attempt, host):
            self.assertEqual(command[command.index('--lake-cache-profiles') + 1], cache.CONTAINER_ROOT)
            self.assertEqual(command[command.index('--cache-outbox') + 1], '/state/host/cache-outbox')
            self.assertNotIn('--lake-cache-profile', command)
            self.assertNotIn('--lake-cache-project', command)
        self.assertNotIn('--lake-cache-profiles', launch.runtime_command(self.host_config(), 'host'))
        with self.assertRaises(ValueError): cache.arguments(self.host_config(max_running_attempts=0, native_lake_cache=True))
        with self.assertRaises(ValueError): cache.arguments(self.host_config(native_lake_cache='yes'))

    # Per-project catalog

    def operator_catalog(self, **tauceti):
        catalog = self.root / 'operator-catalog'
        shutil.copytree(self.source, catalog / 'rh')
        shutil.copytree(self.source, catalog / 'tauceti')
        profile = dict(self.profile, scope='TauCetiProject/TauCeti')
        profile.update(tauceti)
        (catalog / 'tauceti' / 'profile.json').write_text(json.dumps(profile))
        return catalog

    def test_catalog_stages_each_project_under_its_own_paths_and_one_store(self):
        staged = cache.stage_catalog_key(self.operator_catalog(), self.destination, self.environment, ['rh', 'tauceti'])
        self.assertEqual(set(staged), {'rh', 'tauceti'})
        for project, profile in staged.items():
            root = cache.CONTAINER_ROOT + '/' + self.environment + '/' + project
            self.assertEqual(profile['config'], root + '/' + sha(self.config) + '.toml')
            self.assertEqual(profile['mappings'][0]['path'], root + '/' + sha(self.mapping) + '.jsonl')
            self.assertEqual(profile['directory'], '/state/native-lake-cache/' + self.environment)
        self.assertEqual(cache.validate_catalog(self.destination, self.environment), staged)
        self.assertEqual(staged['tauceti']['scope'], 'TauCetiProject/TauCeti')
        # Paths do not enter the identity that retained evidence is compared with.
        other = cache.stage(self.source, self.root / 'other', self.environment, 'other')
        self.assertEqual(cache.profile_identity(other), cache.profile_identity(staged['rh']))

    def test_monorepo_profiles_keep_separate_mathlib_directories(self):
        cases = ['/state/artifact-cache/mathlib', '/state/artifact-cache/mathlib/' + self.environment]
        self.profile['mathlib_cache_directory'] = '/state/artifact-cache/mathlib'; self.write_profile()
        for path in cases:
            with self.subTest(path=path):
                catalog = self.operator_catalog(scope=self.profile['scope'], mathlib_cache_directory=path)
                with self.assertRaises(ValueError):
                    cache.stage_catalog_key(catalog, self.destination, self.environment, ['rh', 'tauceti'])
                self.assertFalse(self.destination.exists())
                shutil.rmtree(catalog)
        catalog = self.operator_catalog(scope=self.profile['scope'], mathlib_cache_directory='/state/artifact-cache/mathlib-tauceti')
        staged = cache.stage_catalog_key(catalog, self.destination, self.environment, ['rh', 'tauceti'])
        self.assertEqual(cache.validate_catalog(self.destination, self.environment), staged)
        self.assertNotEqual(staged['rh']['config'], staged['tauceti']['config'])

    def test_operator_catalog_must_match_the_native_controller_projects(self):
        self.assertEqual(set(cache.load_operator_catalog(self.source.parent, self.environment, ['rh'])), {'rh'})
        # A flat profile is not a project directory.
        with self.assertRaisesRegex(ValueError, 'not a project directory'):
            cache.load_operator_catalog(self.source, self.environment, ['rh'])
        catalog = self.operator_catalog()
        self.assertEqual(set(cache.load_operator_catalog(catalog, self.environment)), {'rh', 'tauceti'})
        for projects in (['rh'], ['rh', 'tauceti', 'third']):
            with self.subTest(projects=projects), self.assertRaisesRegex(ValueError, 'differ'):
                cache.load_operator_catalog(catalog, self.environment, projects)
        (catalog / 'Not-A-Project').mkdir()
        with self.assertRaisesRegex(ValueError, 'not a project'):
            cache.load_operator_catalog(catalog, self.environment)

    def test_installed_profile_belongs_to_exactly_one_project(self):
        cache.stage(self.source, self.destination / 'rh', self.environment, 'rh')
        cache.validate_payload(self.destination / 'rh', self.environment, project='rh')
        with self.assertRaisesRegex(ValueError, 'another project'):
            cache.validate_payload(self.destination / 'rh', self.environment, project='tauceti')
        # A copied directory keeps the paths of its project and is refused elsewhere.
        shutil.copytree(self.destination / 'rh', self.destination / 'tauceti')
        with self.assertRaisesRegex(ValueError, 'another project'):
            cache.validate_catalog(self.destination, self.environment)
        # A profile must live in its project's directory of the catalog.
        with self.assertRaisesRegex(ValueError, 'config path differs'):
            cache.profile_directory(dict(config=cache.CONTAINER_ROOT + '/config.toml'))
        with self.assertRaises(ValueError):
            cache.container_directory(None, self.environment)

    def test_catalog_install_adds_a_project_and_retires_a_removed_one(self):
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        installed = self.root / 'etc' / 'native-lake-cache'
        cache.install_key(self.destination, self.environment, True, installed)
        rh = (installed / 'rh' / 'profile.json').read_bytes()
        payload = self.root / 'two'
        cache.stage_catalog_key(self.operator_catalog(), payload / 'native-lake-cache', self.environment, ['rh', 'tauceti'])
        cache.install_key(payload / "native-lake-cache", self.environment, True, installed)
        self.assertEqual(cache.catalog_entries(installed), ['rh', 'tauceti'])
        self.assertEqual((installed / 'rh' / 'profile.json').read_bytes(), rh)
        # A catalog without tauceti retires it and keeps rh's installed profile.
        self.assertEqual(sorted(cache.plan_key(self.destination, self.environment, True, installed)), ['rh'])
        cache.install_key(self.destination, self.environment, True, installed)
        self.assertEqual(cache.catalog_entries(installed), ['rh'])
        self.assertEqual((installed / 'rh' / 'profile.json').read_bytes(), rh)

    def test_control_install_gives_each_new_project_a_catalog_generation_and_keeps_it(self):
        installed = self.root / 'control' / 'catalog'
        generation = lambda name: json.loads((installed / name / 'profile.json').read_text()).get('catalog_generation')
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        # A head never makes one; it takes the control node's with the profile sync.
        head = self.root / 'head' / 'rh' / 'profile.json'
        cache.install_key(self.destination, self.environment, True, self.root / 'head', mint=False)
        self.assertIsNone(json.loads(head.read_text()).get('catalog_generation'))
        # A head's reinstall keeps the generation that its replica took.
        head.write_text(json.dumps(dict(json.loads(head.read_text()), catalog_generation='c' * 32)))
        cache.install_key(self.destination, self.environment, True, self.root / 'head', mint=False)
        self.assertEqual(json.loads(head.read_text())['catalog_generation'], 'c' * 32)
        cache.install_key(self.destination, self.environment, True, installed, mint=True)
        first = generation('rh')
        self.assertRegex(first, r'^[a-f0-9]{32}$')
        cache.validate_catalog(installed, self.environment)
        # A reinstall keeps it, also when it changes the reader configuration.
        self.config += b'# changed\n'
        (self.source / 'reader.toml').write_bytes(self.config)
        self.profile['config_sha256'] = sha(self.config)
        self.write_profile()
        shutil.rmtree(self.destination)
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        cache.install_key(self.destination, self.environment, True, installed, mint=True)
        self.assertEqual(generation('rh'), first)
        self.assertEqual(cache.validate_catalog(installed, self.environment, allow_retained=True)['rh']['config_sha256'], sha(self.config))
        # A project that the install adds gets its own.
        payload = self.root / 'two'
        cache.stage_catalog_key(self.operator_catalog(), payload / 'native-lake-cache', self.environment, ['rh', 'tauceti'])
        cache.install_key(payload / 'native-lake-cache', self.environment, True, installed, mint=True)
        self.assertEqual(generation('rh'), first)
        self.assertRegex(generation('tauceti'), r'^[a-f0-9]{32}$')
        self.assertNotEqual(generation('tauceti'), first)
        # An install that finds no directory of the project adds the project with a new generation.
        shutil.rmtree(installed / 'rh')
        cache.install_key(payload / 'native-lake-cache', self.environment, True, installed, mint=True)
        self.assertNotIn(generation('rh'), (None, first))
        # An operator profile cannot name a generation.
        self.profile['catalog_generation'] = '0' * 32
        self.write_profile()
        with self.assertRaisesRegex(ValueError, 'fields differ'):
            cache.load_operator_profile(self.source, self.environment)

    def test_start_over_gives_a_new_generation_in_place_and_keeps_the_accepted_maps(self):
        import control_install
        self.assertEqual(cache.CONTROL_CATALOG, control_install.CATALOG)
        catalog = self.root / 'catalog'
        cache.stage_catalog_key(self.source.parent, self.destination, self.environment, ['rh'])
        cache.install_key(self.destination, self.environment, True, catalog / self.environment, mint=True)
        project = catalog / self.environment / 'rh'
        live_map = self.root / 'live.jsonl'
        live_map.write_bytes(b'"2026-03-17"\n["1111111111111111","2222222222222222.ltar"]\n')
        select_map(project, live_map, sha(live_map.read_bytes()), self.environment, sha((project / 'profile.json').read_bytes()))
        before = json.loads((project / 'profile.json').read_text())
        taken = []
        real = cache.fcntl.flock
        with patch.object(cache.fcntl, 'flock', side_effect=lambda f, op: (taken.append(op), real(f, op))):
            changed = cache.start_over('rh', catalog)
        after = json.loads((project / 'profile.json').read_text())
        self.assertEqual(taken, [cache.fcntl.LOCK_EX])
        self.assertEqual(changed, {self.environment: after['catalog_generation']})
        self.assertNotEqual(after['catalog_generation'], before['catalog_generation'])
        self.assertEqual(dict(after, catalog_generation=None), dict(before, catalog_generation=None))
        cache.validate_catalog(catalog / self.environment, self.environment, allow_retained=True)
        self.assertEqual(cache.catalog_entries(catalog / self.environment), ['rh'])
        with self.assertRaisesRegex(ValueError, 'no project tauceti'):
            cache.start_over('tauceti', catalog)
        # A profile of another cache key that is not valid stops the command before any change.
        other = catalog / self.environment.replace('amd64', 'arm64') / 'rh'
        other.mkdir(parents=True)
        (other / 'profile.json').write_text('{}')
        with self.assertRaises(ValueError):
            cache.start_over('rh', catalog)
        self.assertEqual(json.loads((project / 'profile.json').read_text()), after)
        with self.assertRaises(SystemExit):
            cache.main(['start-over'])

    def test_the_staged_check_runs_the_install_check_of_the_control_catalog(self):
        payload = self.root / 'control-payload'
        cache.stage_catalog(self.source.parent, payload / 'native-lake-cache', {PIN: TABLE[PIN]}, ['rh'])
        (payload / 'control.json').write_text(json.dumps(dict(toolchains={PIN: TABLE[PIN]})))
        installed = self.root / 'control' / 'catalog'
        with patch.object(cache, 'CONTROL_CATALOG', installed):
            cache.check_staged(payload)
            cache.install(payload, {PIN: TABLE[PIN]}, True, installed, mint=True)
            cache.check_staged(payload)
            profile = installed / self.environment / 'rh' / 'profile.json'
            profile.write_text(json.dumps(dict(json.loads(profile.read_text()), remote_pack=True)))
            with self.assertRaisesRegex(ValueError, 'fields differ'):
                cache.check_staged(payload)

    def test_a_whole_catalog_install_gives_each_project_its_generation_before_it_is_visible(self):
        payload = self.root / 'two'
        cache.stage_catalog_key(self.operator_catalog(), payload / 'native-lake-cache', self.environment, ['rh', 'tauceti'])
        installed = self.root / 'control' / 'catalog'
        real, calls = cache.new_generation, []

        def fail_second(directory):
            calls.append(directory)
            if len(calls) == 2:
                raise OSError('interrupted')
            return real(directory)

        with patch.object(cache, 'new_generation', side_effect=fail_second), self.assertRaises(OSError):
            cache.install_key(payload / 'native-lake-cache', self.environment, True, installed, mint=True)
        # No installed profile is without its generation.
        self.assertEqual(cache.catalog_entries(installed), ['rh'])
        self.assertRegex(json.loads((installed / 'rh' / 'profile.json').read_text())['catalog_generation'], r'^[a-f0-9]{32}$')


if __name__ == '__main__':
    unittest.main()
