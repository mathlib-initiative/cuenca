import hashlib
import importlib.util
import io
import json
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[1]
spec = importlib.util.spec_from_file_location('publisher', ROOT/'release/publish.py')
publisher = importlib.util.module_from_spec(spec)
spec.loader.exec_module(publisher)
# The runtime builder writes the control archive that the publisher checks.
spec = importlib.util.spec_from_file_location('runtime_builder', ROOT/'deploy/runtime/build.py')
builder = importlib.util.module_from_spec(spec)
spec.loader.exec_module(builder)
REV = 'a'*40

class Publication(unittest.TestCase):
    def test_public_metadata_excludes_private_fields_and_credential_urls(self):
        raw={'cuenca_revision':REV,'archive_remote_host':'private-host','future_secret':'secret',
             'toolchain_provenance':{'source_repository':'https://github.com/leanprover/lean4'}}
        result=publisher.public_runtime(raw)
        self.assertNotIn('archive_remote_host',result)
        self.assertNotIn('future_secret',result)
        for url in ('https://secret@example.org/repo','https://example.org/repo?token=x','http://example.org/repo'):
            raw['toolchain_provenance']['source_repository']=url
            self.assertNotIn('toolchain_provenance', publisher.public_runtime(raw))

    def test_sources_must_match_the_runtime_commit(self):
        # ControlPublication covers the control archive.
        self.enterContext(patch.object(publisher,'check_control'))
        with tempfile.TemporaryDirectory() as temporary:
            root=Path(temporary);tools=root/'tools.tar.gz';installer=root/'install.py'
            with tarfile.open(tools,'w:gz') as bundle:
                raw=json.dumps({'source_revision':REV}).encode()
                member=tarfile.TarInfo('cuenca-source.json');member.size=len(raw)
                bundle.addfile(member,io.BytesIO(raw))
            installer.write_bytes(b'installer')
            answers=[(REV+'\n').encode(),b'installer']
            with patch.object(publisher.subprocess,'check_output',side_effect=answers):
                publisher.verify_sources(root,{'cuenca_revision':REV},tools,installer,None)
            with patch.object(publisher.subprocess,'check_output',return_value=('b'*40+'\n').encode()):
                with self.assertRaisesRegex(ValueError,'source revisions differ'):
                    publisher.verify_sources(root,{'cuenca_revision':'b'*40},tools,installer,None)
            installer.write_bytes(b'uncommitted change')
            with patch.object(publisher.subprocess,'check_output',side_effect=answers):
                with self.assertRaisesRegex(ValueError,'installer differs'):
                    publisher.verify_sources(root,{'cuenca_revision':REV},tools,installer,None)

    def test_public_runtime_omits_the_control_archive_record(self):
        raw={'cuenca_revision':REV,'control_file':'cuenca-control.tar.gz','control_sha256':'c'*64,'control_bytes':1}
        self.assertEqual(publisher.public_runtime(raw),{'cuenca_revision':REV})

    def test_public_origin_requires_https_without_credentials(self):
        self.assertEqual(publisher.https_origin('https://releases.example.org/'),'https://releases.example.org')
        for origin in ('http://example.org','https://x:y@example.org','https://example.org/path'):
            with self.assertRaises(ValueError):publisher.https_origin(origin)

class ControlPublication(unittest.TestCase):
    """The control archive is published as kind control; release.json must name it."""

    def setUp(self):
        temporary=tempfile.TemporaryDirectory();self.addCleanup(temporary.cleanup)
        self.root=Path(temporary.name)
        self.repo=self.root/'repo';(self.repo/'release').mkdir(parents=True)
        (self.repo/'release/install.py').write_bytes(b'installer\n')
        git=['git','-C',str(self.repo),'-c','user.name=t','-c','user.email=t@example.invalid','-c','commit.gpgsign=false']
        subprocess.run(git+['init','-q'],check=True)
        subprocess.run(git+['add','.'],check=True)
        subprocess.run(git+['commit','-q','-m','source'],check=True)
        self.revision=subprocess.check_output(git+['rev-parse','HEAD'],text=True).strip()
        self.installer=self.repo/'release/install.py'
        self.tools=self.root/'cuenca-tools.tar.gz'
        source_archive(self.tools,self.revision)
        self.runtime=self.root/'runtime';self.runtime.mkdir()
        (self.runtime/'runtime.tar.gz').write_bytes(b'runtime image')
        (self.runtime/'rootfs.tar.zst').write_bytes(b'root filesystem')
        self.release={'cuenca_revision':self.revision,'archive_file':'runtime.tar.gz','archive_bytes':13,
                      'archive_sha256':hashlib.sha256(b'runtime image').hexdigest(),'archive_remote_host':'builder',
                      'rootfs_file':'rootfs.tar.zst','rootfs_bytes':15,'rootfs_sha256':hashlib.sha256(b'root filesystem').hexdigest()}

    def control(self,revision=None):
        binaries=self.root/'bin';binaries.mkdir(exist_ok=True)
        for name in builder.CONTROL_PROGRAMS:(binaries/name).write_bytes(name.encode())
        archive=self.runtime/builder.CONTROL_ARCHIVE;archive.unlink(missing_ok=True)
        return builder.write_control_archive(binaries,revision or self.revision,archive)

    def publish(self,archives=None):
        (self.runtime/'release.json').write_text(json.dumps(self.release))
        uploads=self.uploads={};self.buckets={};self.checked=[]
        def put(s3,bucket,key,path,item):uploads[key]=item;self.buckets[key]=bucket
        with patch.object(publisher,'put',side_effect=put),patch.object(publisher,'verify_public_metadata'), \
             patch.object(publisher,'verify_public_size',side_effect=lambda url,size:self.checked.append((url,size))):
            publisher.publish(None,'bucket','https://releases.example.org','v1',self.repo,self.runtime,
                              self.tools,self.installer,None,self.root/'out',archives)
        return uploads,json.loads((self.root/'out/manifest.json').read_text())

    def test_a_damaged_archive_of_the_same_size_is_refused(self):
        self.release.update(self.control())
        for name, data in (('runtime.tar.gz', b'runtime IMAGE'), ('rootfs.tar.zst', b'root FILESYSTEM')):
            with self.subTest(archive=name):
                original = (self.runtime/name).read_bytes()
                (self.runtime/name).write_bytes(data)
                with self.assertRaisesRegex(ValueError,'archive differs from its release'):
                    self.publish(('public-cache','https://cache.example.org'))
                self.assertEqual(self.uploads,{})
                (self.runtime/name).write_bytes(original)

    def test_runtime_archives_go_to_the_archive_bucket(self):
        self.release.update(self.control())
        uploads,manifest=self.publish(('public-cache','https://cache.example.org'))
        keys=[]
        for kind,field,suffix,size in (('runtime','archive','.tar.gz',13),('rootfs','rootfs','.tar.zst',15)):
            sha=self.release[field+'_sha256'];key='runtimes/'+sha+suffix;url='https://cache.example.org/'+key
            self.assertEqual(self.buckets[key],'public-cache')
            self.assertEqual(manifest['artifacts'][kind],dict(url=url,sha256=sha,bytes=size))
            self.assertEqual(manifest['runtime'][field+'_url'],url)
            self.assertIn((url,size),self.checked)
            keys.append(key)
        self.assertEqual((manifest['runtime']['rootfs_sha256'],manifest['runtime']['rootfs_bytes']),(self.release['rootfs_sha256'],15))
        self.assertNotIn('rootfs_file',manifest['runtime'])
        # The other artifacts stay on the release origin.
        for kind in ('tools','installer','control'):
            self.assertTrue(manifest['artifacts'][kind]['url'].startswith('https://releases.example.org/releases/cuenca/v1/'),kind)
        self.assertEqual({k:b for k,b in self.buckets.items() if k not in keys},{k:'bucket' for k in uploads if k not in keys})

    def test_runtime_directory_without_control_archive_is_refused(self):
        with self.assertRaisesRegex(ValueError,'incompletely'):self.publish()
        self.assertEqual(self.uploads,{})

    def test_control_archive_is_an_artifact_and_not_a_runtime_field(self):
        self.release.update(self.control())
        uploads,manifest=self.publish()
        archive=self.runtime/'cuenca-control.tar.gz'
        expected={'url':'https://releases.example.org/releases/cuenca/v1/cuenca-control.tar.gz',
                  'sha256':hashlib.sha256(archive.read_bytes()).hexdigest(),'bytes':archive.stat().st_size}
        self.assertEqual(manifest['artifacts']['control'],expected)
        self.assertEqual(uploads['releases/cuenca/v1/cuenca-control.tar.gz'],expected)
        self.assertEqual(manifest['source_revision'],self.revision)
        for record in (manifest['runtime'],json.loads((self.root/'out/runtime.json').read_text())):
            self.assertFalse({'control_file','control_sha256','control_bytes','archive_remote_host'}&set(record))

    def test_control_archive_of_another_revision_is_refused(self):
        self.release.update(self.control('b'*40))
        with self.assertRaisesRegex(ValueError,'control archive and runtime source revisions differ'):self.publish()
        self.assertFalse((self.root/'out').exists())

    def test_control_archive_must_match_its_release_record(self):
        self.release.update(self.control(),control_bytes=1)
        with self.assertRaisesRegex(ValueError,'differs from its release'):self.publish()
        self.assertEqual(self.uploads,{})
        self.release.update(self.control());del self.release['control_sha256']
        with self.assertRaisesRegex(ValueError,'incompletely'):self.publish()
        self.release.update(self.control(),control_file='../cuenca-control.tar.gz')
        with self.assertRaisesRegex(ValueError,'release directory'):self.publish()

    def test_control_archive_with_other_members_is_refused(self):
        archive=self.root/'extra.tar.gz'
        source_archive(archive,self.revision,('bin/cuenca-controller','bin/cuenca-cache','bin/cuenca-host'))
        with self.assertRaisesRegex(ValueError,'must hold exactly'):publisher.check_control(archive,self.revision)
        source_archive(archive,self.revision,('bin/cuenca-cache','bin/cuenca-controller'))
        with self.assertRaisesRegex(ValueError,'must hold exactly'):publisher.check_control(archive,self.revision)


def source_archive(path,revision,programs=()):
    with tarfile.open(path,'w:gz') as bundle:
        raw=json.dumps({'source_revision':revision}).encode()
        member=tarfile.TarInfo('cuenca-source.json');member.size=len(raw);member.mode=0o644
        bundle.addfile(member,io.BytesIO(raw))
        for name in programs:
            member=tarfile.TarInfo(name);member.size=1;member.mode=0o755
            bundle.addfile(member,io.BytesIO(b'x'))


if __name__=='__main__':unittest.main()
