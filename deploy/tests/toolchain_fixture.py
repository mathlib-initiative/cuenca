"""Public fake archives; no test downloads or executes them."""
PIN = 'leanprover/lean4:v4.37.0-rc1'
PIN2 = 'leanprover/lean4:v4.37.0-rc2'
CACHE_KEY = 'leanprover--lean4---v4.37.0-rc1_amd64'
SET = dict(version=1, toolchains={
    pin: dict(amd64=dict(url='https://releases.example.org/' + pin.split(':')[1] + '.tar.zst',
                        sha256=digest * 64, bytes=1234, source_commit=digest * 40))
    for pin, digest in [(PIN, 'c'), (PIN2, 'd')]})
TABLE = {pin: dict(cache_key=pin.replace('/', '--').replace(':', '---') + '_amd64', sha256=arches['amd64']['sha256'])
         for pin, arches in SET['toolchains'].items()}
HOST_TABLE = {pin: dict(entry, directory='/opt/cuenca/toolchains/' + entry['sha256']) for pin, entry in TABLE.items()}
