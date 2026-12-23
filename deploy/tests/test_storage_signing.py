"""Exercise each Python CLI through real SDK signing, without contacting a store."""
import hashlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / 'deploy/runtime'))
sys.path.insert(0, str(ROOT / 'release'))
import archive_store
import native_client
import publish


class StorageSigning(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()
        self.keys = self.root / 'keys.json'
        self.keys.write_text(json.dumps(dict(access_key='example-access', secret_key='example-secret')))
        self.keys.chmod(0o600)
        self.endpoint = 'https://objects.example.org'

    def check_signing(self, command, args, operation, region):
        # Stop where the CLI hands off to the upload operation. Presigning
        # exercises the configured SDK client without sending a request.
        class Signed(Exception):
            pass

        def sign(client, bucket, *unused):
            raw = client.generate_presigned_url('put_object', Params={'Bucket': bucket, 'Key': 'probe'})
            url = urlsplit(raw)
            self.assertEqual((url.scheme, url.netloc, url.path), ('https', 'objects.example.org', '/artifacts/probe'))
            scope, = parse_qs(url.query)['X-Amz-Credential']
            access, _, *parts = scope.split('/')
            self.assertEqual(access, 'example-access')
            self.assertEqual(parts, [region, 's3', 'aws4_request'])
            raise Signed

        with patch.object(sys, 'argv', [command.__file__, *map(str, args)]), \
                patch(operation, new=sign), self.assertRaises(Signed):
            command.main()

    def test_release_missing_key_denied(self):
        from botocore.exceptions import ClientError
        from unittest.mock import Mock
        client = Mock()
        client.head_object.side_effect = ClientError({'Error': {'Code': '403', 'Message': 'private'}}, 'HeadObject')
        with self.assertRaisesRegex(ValueError, 's3:ListBucket') as error:
            publish.put(client, 'example', 'missing', self.root / 'unused', {})
        self.assertNotIn('private', str(error.exception))
        client.upload_file.assert_not_called()

    def test_runtime_archive(self):
        config = self.root / 'store.json'
        release = self.root / 'release.json'
        release.write_text('{}')
        store = dict(endpoint=self.endpoint, bucket='artifacts', credentials_file=str(self.keys))
        for extra, region in [({}, 'auto'), ({'region': 'us-east-2'}, 'us-east-2')]:
            with self.subTest(region=region):
                config.write_text(json.dumps({**store, **extra}))
                config.chmod(0o600)
                self.check_signing(archive_store, ['--config', config, '--release', release, 'publish', 'archive'],
                                   'archive_store.publish', region)

    def test_release_publishers(self):
        binary = self.root / 'cuenca-client-linux-x86_64'
        binary.write_bytes(b'client')
        metadata = dict(schema=1, source_revision='a' * 40, toolchain=native_client.TOOLCHAIN,
                        platform='linux-x86_64', file=binary.name, bytes=binary.stat().st_size,
                        sha256=hashlib.sha256(binary.read_bytes()).hexdigest())
        (self.root / 'build.json').write_text(json.dumps(metadata))
        common = ['--endpoint', self.endpoint, '--credentials', self.keys, '--bucket', 'artifacts',
                  '--public-origin', 'https://release.example.org', '--version', 'v1', '--output', self.root / 'out']
        for extra, region in [([], 'auto'), (['--region', 'eu-west-2'], 'eu-west-2')]:
            with self.subTest(client='cluster', region=region):
                self.check_signing(publish, [*common, *extra, '--runtime', 'runtime', '--tools', 'tools',
                                             '--installer', 'installer'], 'publish.publish', region)
            with self.subTest(client='native', region=region):
                self.check_signing(native_client, ['publish', '--build', self.root, *common, *extra],
                                   'publish.put', region)
