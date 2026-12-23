import hashlib
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('archive_store', ROOT/'runtime/archive_store.py')
a = importlib.util.module_from_spec(spec)
spec.loader.exec_module(a)

class Conflict(Exception):
    response = {'ResponseMetadata': {'HTTPStatusCode': 412}}

class Storage:
    def __init__(self): self.object=None;self.writes=0;self.reads=0
    def put_object(self, **args):
        self.writes+=1
        assert args['IfNoneMatch']=='*'
        if self.object is not None: raise Conflict()
        self.object=args['Body'].read()
        assert len(self.object)==args['ContentLength']
    def get_object(self, **args):
        self.reads+=1
        return dict(ContentLength=len(self.object),Body=io.BytesIO(self.object))

class ArchiveTests(unittest.TestCase):
    def setUp(self):
        self.temp=tempfile.TemporaryDirectory();self.addCleanup(self.temp.cleanup)
        self.root=Path(self.temp.name);self.source=self.root/'source.tar.gz'
        self.data=b'verified runtime fixture';self.source.write_bytes(self.data)
        self.release=dict(archive_sha256=hashlib.sha256(self.data).hexdigest(), archive_bytes=len(self.data))
        self.s3=Storage()

    def test_storage_config_rejects_invalid_regions(self):
        path = self.root.resolve() / 'store.json'
        cfg = dict(endpoint='https://s3.example.org', bucket='private-cache', credentials_file='/config/key')
        for invalid in ('', '/', 'a b', None):
            path.write_text(json.dumps(dict(cfg, region=invalid)))
            path.chmod(0o600)
            with self.assertRaisesRegex(ValueError, 'region'):
                a.load_config(path)

    def test_publish_readback_idempotency_and_restore(self):
        receipt=a.publish(self.s3,'private-bucket',self.release,self.source)
        self.assertTrue(receipt['verified']);self.assertEqual(self.s3.reads,1)
        self.assertEqual(a.publish(self.s3,'private-bucket',self.release,self.source),receipt)
        target=self.root/'restored.tar.gz'
        self.assertEqual(a.restore(self.s3,'private-bucket',self.release,target),receipt)
        self.assertEqual(target.read_bytes(),self.data)
    def test_local_mismatch_never_uploads(self):
        self.source.write_bytes(b'x'*len(self.data))
        with self.assertRaises(ValueError):a.publish(self.s3,'private-bucket',self.release,self.source)
        self.assertEqual(self.s3.writes,0)
    def test_existing_wrong_object_is_never_overwritten_or_restored(self):
        self.s3.object=b'x'*len(self.data)
        with self.assertRaises(ValueError):a.publish(self.s3,'private-bucket',self.release,self.source)
        target=self.root/'failed.tar.gz'
        with self.assertRaises(ValueError):a.restore(self.s3,'private-bucket',self.release,target)
        self.assertFalse(target.exists());self.assertEqual(list(self.root.glob('.runtime-*')),[])
        self.assertEqual(self.s3.object,b'x'*len(self.data))
    def test_restore_never_overwrites_existing_file(self):
        with self.assertRaises(FileExistsError):a.restore(self.s3,'private-bucket',self.release,self.source)
        self.assertEqual(self.s3.reads,0)
    def test_symlink_source_and_oversized_release_are_rejected(self):
        link=self.root/'link';link.symlink_to(self.source)
        with self.assertRaises(OSError):a.publish(self.s3,'private-bucket',self.release,link)
        with self.assertRaises(ValueError):a.descriptor(dict(self.release,archive_bytes=a.MAX_ARCHIVE+1))
