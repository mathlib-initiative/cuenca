"""S3 access for release publishers and private runtime archives.

Operator tools such as runtime/archive_store.py use the
pinned storage SDK (requirements-storage.txt) with an explicit storage
configuration. The cache service has its own Go client; nothing here runs in
a service.
"""
import json
import os
from pathlib import Path
import re
import stat
from urllib.parse import urlsplit

BUCKET = re.compile(r'[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]\Z')


def owned_file(path, private=False):
    """A bounded regular file of this user without links, and private when asked."""
    path = Path(path).absolute()
    info = path.lstat()
    if (path.resolve() != path or not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
            or info.st_mode & (0o077 if private else 0o022)):
        raise ValueError('storage file has unsafe ownership or permissions: ' + str(path))
    return path


def signing_region(value):
    """Check one SigV4 scope component without a provider-specific list of regions."""
    if not isinstance(value, str) or not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]*', value):
        raise ValueError('invalid S3 signing region')
    return value


def load_config(path):
    """{"endpoint", "bucket", "credentials_file", optional "region"}; other fields are ignored."""
    cfg = json.loads(owned_file(path).read_bytes())
    endpoint = urlsplit(cfg.get('endpoint', ''))
    if (endpoint.scheme != 'https' or not endpoint.hostname or endpoint.username or endpoint.password
            or endpoint.query or endpoint.fragment or endpoint.path not in ('', '/')):
        raise ValueError('invalid storage endpoint')
    if not isinstance(cfg.get('bucket'), str) or not BUCKET.fullmatch(cfg['bucket']):
        raise ValueError('invalid storage bucket')
    if not isinstance(cfg.get('credentials_file'), str) or not Path(cfg['credentials_file']).is_absolute():
        raise ValueError('storage credentials path must be absolute')
    cfg['region'] = signing_region(cfg.get('region', 'auto'))
    return cfg


def credential(path):
    value = json.loads(owned_file(path, private=True).read_bytes())
    if (not isinstance(value, dict) or set(value) != {'access_key', 'secret_key'}
            or any(not isinstance(v, str) or not v or ':' in v or any(ord(c) < 33 for c in v) for v in value.values())):
        raise ValueError('invalid storage credentials')
    return value['access_key'], value['secret_key']


def sdk_client(cfg, *, max_pool_connections=10):
    access, secret = credential(cfg['credentials_file'])
    return s3_client(endpoint=cfg['endpoint'], region=cfg['region'], access_key=access, secret_key=secret,
                     max_pool_connections=max_pool_connections)


def s3_client(*, endpoint, region, access_key, secret_key, max_pool_connections=10):
    """Build a path-style SigV4 client from explicit operator inputs."""
    import boto3
    from botocore.config import Config
    return boto3.client('s3', endpoint_url=endpoint, region_name=region,
                        aws_access_key_id=access_key, aws_secret_access_key=secret_key,
                        config=Config(signature_version='s3v4', s3={'addressing_style': 'path'},
                                      max_pool_connections=max_pool_connections))
