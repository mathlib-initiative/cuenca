"""Unpack two toolchain archives, and keep and retire their cache namespaces without a live host."""
import copy
import hashlib
import io
import shutil
import json
from pathlib import Path
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import native_cache_config as cache
import toolchain_fetch as fetch
from toolchain_fixture import PIN, PIN2, SET


def archive(label):
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode='w') as tar:
        files = {'bin/' + name: label.encode() for name in fetch.TOOLS}
        for tool in ('lean', 'leanir', 'leantar'):
            files['libexec/cuenca-lake/' + tool] = label.encode()
        files['share/cuenca/driver-v1'] = b'1\n'
        for name, data in files.items():
            info = tarfile.TarInfo('lean/default/' + name)
            info.size, info.mode = len(data), 0o755
            tar.addfile(info, io.BytesIO(data))
    return stream.getvalue()


class ToolchainLifecycle(unittest.TestCase):
    def test_each_driver_is_complete_and_uses_the_same_compiler(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with tarfile.open(fileobj=io.BytesIO(archive('compiler'))) as tar:
                tar.extractall(root, filter='data')
            bundle = root / 'lean'
            default, other = bundle / 'default', bundle / 'second'
            self.assertEqual(fetch.capabilities(bundle), [default])
            other.symlink_to(default)
            with self.assertRaisesRegex(ValueError, 'driver directory'):
                fetch.capabilities(bundle)
            other.unlink()
            helper = default / 'libexec/cuenca-lake/leanir'
            helper.chmod(0o644)
            with self.assertRaisesRegex(ValueError, 'leanir'):
                fetch.capabilities(bundle)
            helper.chmod(0o755)
            shutil.copytree(default, other)
            shutil.rmtree(other / 'libexec')
            self.assertEqual(fetch.capabilities(bundle), [default, other])
            (other / 'bin/lean').write_text('different compiler')
            with self.assertRaisesRegex(ValueError, 'different Lean'):
                fetch.capabilities(bundle)
            (other / 'bin/cuenca-build-driver').unlink()
            with self.assertRaisesRegex(ValueError, 'bin/cuenca-build-driver'):
                fetch.capabilities(bundle)
            (other / 'bin/cuenca-build-driver').symlink_to(default / 'bin/cuenca-build-driver')
            with self.assertRaisesRegex(ValueError, 'bin/cuenca-build-driver'):
                fetch.capabilities(bundle)
            (other / 'share/cuenca/driver-v1').write_bytes(b'2\\n')
            with self.assertRaisesRegex(ValueError, 'driver-v1'):
                fetch.capabilities(bundle)
            other.rename(bundle / 'Unsupported')
            with self.assertRaisesRegex(ValueError, 'driver directory'):
                fetch.capabilities(bundle)
            default.rename(bundle / 'primary')
            with self.assertRaisesRegex(ValueError, 'default driver'):
                fetch.capabilities(bundle)

    def test_two_archives_and_catalogs_keep_warm_state_then_retire_one(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            archives = root / 'archives'
            source, payload, installed = (root / n for n in ('operator', 'payload', 'catalog'))
            data = {PIN: archive('rc1'), PIN2: archive('rc2')}
            spec = copy.deepcopy(SET)
            for pin, body in data.items():
                spec['toolchains'][pin]['amd64'].update(sha256=hashlib.sha256(body).hexdigest(), bytes=len(body))
            by_url = {spec['toolchains'][pin]['amd64']['url']: body for pin, body in data.items()}
            def decompress(command, stdout, **kwargs):
                stdout.write(Path(command[-1]).read_bytes())
            with patch.object(fetch.urllib.request, 'urlopen', side_effect=lambda request, **kw: io.BytesIO(by_url[request.full_url])) as download, \
                 patch.object(fetch.subprocess, 'run', side_effect=decompress):
                table = fetch.install(spec, 'amd64', archives)
                self.assertEqual(download.call_count, 2)
                # The public cache host refuses the default Python user agent.
                self.assertEqual(download.call_args.args[0].get_header('User-agent'), 'cuenca-toolchain-fetch/1')
                # Relocating an identical archive does not invalidate its digest directory.
                spec['toolchains'][PIN]['amd64']['url'] += '.mirror'
                self.assertEqual(fetch.install(spec, 'amd64', archives), table)
                self.assertEqual(download.call_count, 2)
            self.assertEqual({entry['directory'] for entry in table.values()}, {str(path) for path in archives.iterdir()})
            project = source / 'demo'
            project.mkdir(parents=True)
            reader = b'[[cache.service]]\nname="cuenca"\nkind="s3"\nartifactEndpoint="https://cache.example/a"\nrevisionEndpoint="https://cache.example/r"\n'
            (project / 'config.toml').write_bytes(reader)
            mapping = b'"2026-03-17"\n'
            relative = fetch.key(PIN) + '/start.jsonl'
            (project / fetch.key(PIN)).mkdir()
            (project / relative).write_bytes(mapping)
            (project / 'profile.json').write_text(json.dumps(dict(config='config.toml', config_sha256=hashlib.sha256(reader).hexdigest(),
                scope='owner/demo', mappings=[dict(path=relative, sha256=hashlib.sha256(mapping).hexdigest())],
                mathlib_cache_directory='/state/artifact-cache/mathlib-demo')))
            cache.stage_catalog(source, payload / 'native-lake-cache', table, ['demo'])
            cache.install(payload, table, True, installed)
            first, second = table[PIN]['cache_key'], table[PIN2]['cache_key']
            self.assertEqual(len(cache.validate_payload(installed / first / 'demo', first)['mappings']), 1)
            self.assertEqual(cache.validate_payload(installed / second / 'demo', second)['mappings'], [])
            # Rebuild Lake for rc2: keep its namespace and warm bytes. The build user
            # removes the old archive directory (software.clean).
            body = archive('rc2-rebuilt')
            spec['toolchains'][PIN2]['amd64'].update(sha256=hashlib.sha256(body).hexdigest(), bytes=len(body))
            by_url[spec['toolchains'][PIN2]['amd64']['url']] = body
            with patch.object(fetch.urllib.request, 'urlopen', side_effect=lambda request, **kw: io.BytesIO(by_url[request.full_url])) as download, \
                 patch.object(fetch.subprocess, 'run', side_effect=decompress):
                table = fetch.install(spec, 'amd64', archives)
                self.assertEqual(download.call_count, 1)
            self.assertEqual(table[PIN2]['cache_key'], second)
            # A key that leaves the table leaves the installed catalog; the host
            # service removes its stores.
            remaining = {PIN2: table[PIN2]}
            cache.install(payload, remaining, True, installed)
            self.assertFalse((installed / first).exists())
            self.assertTrue((installed / second / 'demo').is_dir())
            self.assertTrue(Path(table[PIN2]['directory']).is_dir())

    def test_bad_archive_never_publishes_a_directory(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            with patch.object(fetch.urllib.request, 'urlopen', return_value=io.BytesIO(b'corrupt')), \
                 patch.object(fetch.subprocess, 'run') as decompress:
                with self.assertRaisesRegex(ValueError, 'size or digest'):
                    fetch.install(SET, 'amd64', root / 'archives')
                decompress.assert_not_called()
            self.assertEqual(list((root / 'archives').iterdir()), [])
