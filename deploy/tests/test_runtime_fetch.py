"""Each host downloads the pinned runtime over HTTPS, verifies it once, and loads only verified bytes."""
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'host'))
import runtime_fetch as fetch

DATA = b'runtime archive bytes' * 1000
IMAGE = 'sha256:' + 'a' * 64


def request(**changes):
    value = dict(version=1, image=IMAGE, architecture='amd64', url='https://releases.example.org/runtime/a.tar.gz?v=1',
                 sha256=hashlib.sha256(DATA).hexdigest(), bytes=len(DATA), seconds=600)
    value.update(changes)
    return value


class Response(io.BytesIO):
    def __init__(self, body, status=200, headers=None):
        super().__init__(body)
        self.status = status
        self.headers = {'Content-Length': str(len(body))} if headers is None else headers

    def getheader(self, name):
        return self.headers.get(name)


class Connection:
    def __init__(self, response, seen):
        self.response, self.seen, self.sock = response, seen, None

    def __call__(self, host, port, timeout):
        self.seen.append(('connect', host, port))
        return self

    def request(self, method, path, headers):
        self.seen.append((method, path, headers.get('Accept-Encoding')))

    def getresponse(self):
        return self.response

    def close(self):
        pass


class Docker:
    """Fake Docker: inspect answers once the verified archive was loaded."""

    def __init__(self, loaded=False, identity=IMAGE + ' amd64', store=b'[]'):
        self.loaded, self.identity, self.calls, self.archives = loaded, identity, [], []
        self.store = store

    def __call__(self, argv, **kwargs):
        self.calls.append(argv[:3])
        if argv[:2] == ['docker', 'info']:
            return subprocess.CompletedProcess(argv, 0, self.store)
        if argv[:3] == ['docker', 'image', 'inspect']:
            out = (self.identity + '\n').encode() if self.loaded else b''
            return subprocess.CompletedProcess(argv, 0 if self.loaded else 1, out)
        if argv[:2] == ['docker', 'load']:
            self.archives.append(Path(argv[3]).read_bytes())
            self.loaded = True
        return subprocess.CompletedProcess(argv, 0, b'')


class RuntimeFetchTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.directory = Path(temp.name).resolve()
        self.enterContext(patch.object(fetch.platform, 'machine', return_value='x86_64'))
        self.enterContext(patch.object(fetch.platform, 'system', return_value='Linux'))

    def run_fetch(self, response, docker=None, **changes):
        seen = []
        docker = docker or Docker()
        result = fetch.fetch(request(**changes), self.directory, docker, Connection(response, seen))
        return result, docker, seen

    def leftovers(self):
        return sorted(p.name for p in self.directory.iterdir() if not p.name.endswith('.lock'))

    def test_download_is_verified_then_loaded_then_identified_and_removed(self):
        result, docker, seen = self.run_fetch(Response(DATA))
        self.assertEqual(result, dict(version=1, verified=True, image=IMAGE, architecture='amd64',
                                      sha256=request()['sha256'], bytes=len(DATA), downloaded=True))
        self.assertEqual(seen, [('connect', 'releases.example.org', 443), ('GET', '/runtime/a.tar.gz?v=1', 'identity')])
        self.assertEqual(docker.archives, [DATA])
        self.assertEqual(docker.calls, [['docker', 'info', '--format'], ['docker', 'image', 'inspect'], ['docker', 'load', '-i'], ['docker', 'image', 'inspect']])
        self.assertEqual(self.leftovers(), [])

    def test_loaded_image_needs_no_download(self):
        result, docker, seen = self.run_fetch(Response(b'unused'), Docker(loaded=True))
        self.assertFalse(result['downloaded'])
        self.assertEqual(seen, [])
        self.assertEqual(docker.calls, [['docker', 'info', '--format'], ['docker', 'image', 'inspect']])

    def test_containerd_store_fails_before_download_or_load(self):
        docker = Docker(store=b'[["driver-type","io.containerd.snapshotter.v1"]]')
        seen = []
        with self.assertRaisesRegex(ValueError, 'classic Docker image store'):
            fetch.fetch(request(), self.directory, docker, Connection(Response(DATA), seen))
        self.assertEqual(seen, [])
        self.assertEqual(docker.archives, [])
        self.assertEqual(docker.calls, [['docker', 'info', '--format']])
        self.assertEqual(self.leftovers(), [])

    def test_invalid_docker_store_response_fails_before_download(self):
        for response in (b'not-json', b'{}', b'[["driver-type"]]'):
            with self.subTest(response=response), self.assertRaises(ValueError):
                self.run_fetch(Response(DATA), Docker(store=response))

    def test_redirect_wrong_size_encoding_digest_or_excess_never_loads(self):
        cases = {
            'redirects are not followed': Response(b'', 302, {'Location': 'https://elsewhere.example/x', 'Content-Length': '0'}),
            'size differs': Response(DATA[:-1]),
            'encoding differs': Response(DATA, headers={'Content-Length': str(len(DATA)), 'Content-Encoding': 'gzip'}),
            'checksum differs': Response(DATA[:-1] + b'X'),
            'exceeds the pinned size': Response(DATA + b'extra', headers={'Content-Length': str(len(DATA))}),
        }
        for message, response in cases.items():
            with self.subTest(message=message):
                docker = Docker()
                with self.assertRaisesRegex(ValueError, message):
                    self.run_fetch(response, docker)
                self.assertEqual(docker.archives, [])
                self.assertEqual(self.leftovers(), [])

    def test_loaded_image_with_another_identity_is_refused(self):
        with self.assertRaisesRegex(ValueError, 'identity differs'):
            self.run_fetch(Response(DATA), Docker(identity='sha256:' + 'b' * 64 + ' amd64'))

    def test_only_https_urls_without_credentials_and_exact_pins_are_accepted(self):
        for url in ('http://releases.example.org/a', 'https://user:secret@releases.example.org/a',
                    'https://releases.example.org/a#fragment', 'https:///a', 'ftp://releases.example.org/a',
                    'https://releases.example.org/a b', 'https://releases.example.org:bad/a'):
            with self.subTest(url=url), self.assertRaises(ValueError):
                fetch.validate(request(url=url))
        for change in (dict(bytes=0), dict(bytes=True), dict(sha256='A' * 64), dict(image='latest'),
                       dict(architecture='sparc'), dict(seconds=10), dict(version=2), dict(extra=1)):
            with self.subTest(change=change), self.assertRaises(ValueError):
                fetch.validate(request(**change))
        self.assertEqual(fetch.validate(request(url='https://releases.example.org:8443/r.tar')).port, 8443)

    def test_architecture_must_match_the_host(self):
        with self.assertRaisesRegex(ValueError, 'architecture'):
            self.run_fetch(Response(DATA), architecture='arm64')

    def test_command_reports_failures_without_a_traceback(self):
        with patch.object(fetch.os, 'geteuid', return_value=1000), patch.object(fetch.sys, 'stderr', io.StringIO()) as err:
            self.assertEqual(fetch.main(), 1)
        self.assertIn('requires root', err.getvalue())
        self.assertNotIn('Traceback', err.getvalue())


if __name__ == '__main__':
    unittest.main()
