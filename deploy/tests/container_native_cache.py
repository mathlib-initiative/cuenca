"""Test the native cache in the containers of the smoke test (container_smoke.py)."""
import json
import uuid
from pathlib import Path
import shlex
import subprocess


def capture_script(pin):
    return r'''import hashlib,json,os,pathlib,shutil,subprocess
root=pathlib.Path('/state/native-fixture'); (root/'Main').mkdir(parents=True)
(root/'vendor/mathlib').mkdir(parents=True)
def write(name,value): (root/name).write_text(value)
def command(*args,env=None):
 result=subprocess.run(args,cwd=root,env=env,text=True,stdout=subprocess.PIPE,stderr=subprocess.STDOUT)
 if result.returncode: raise RuntimeError(result.stdout)
 return result.stdout.strip()
write('lakefile.toml','name = "native_fixture"\ndefaultTargets = ["Main"]\n[[require]]\nname = "mathlib"\npath = "vendor/mathlib"\n[[lean_lib]]\nname = "Main"\n')
write('vendor/mathlib/lakefile.toml','name = "mathlib"\n[[lean_exe]]\nname = "cache"\nroot = "CacheTool"\n')
write('vendor/mathlib/CacheTool.lean', """def main (args : List String) : IO UInt32 := do
  unless args == ["get"] do
    throw <| IO.userError "expected standard cache get command"
  let some directory ← IO.getEnv "MATHLIB_CACHE_DIR"
    | throw <| IO.userError "missing controlled Mathlib cache directory"
  unless directory == "/state/native-mathlib-cache" do
    throw <| IO.userError "wrong Mathlib cache directory"
  if (← IO.getEnv "LAKE_WRAPPED_EXEC").isSome then
    throw <| IO.userError "dependency preparation inherited execution routing"
  let some attempt ← IO.getEnv "LAKE_DIST_ATTEMPT"
    | throw <| IO.userError "missing preparation attempt ID"
  IO.FS.writeFile (System.FilePath.mk directory / (attempt ++ ".marker"))
    ("get\\n" ++ directory ++ "\\n")
  return 0
""")
write('lean-toolchain',PIN+'\n'); write('.gitignore','.lake/\n')
write('Main/Base.lean','def baseValue : Nat := 1\n')
write('Main.lean','import Main.Base\nexample : baseValue = 1 := rfl\n')
command('lake','update'); command('git','init','-q'); command('git','add','.')
command('git','-c','user.name=Smoke','-c','user.email=smoke@example.invalid','commit','-qm','Native fixture')
for label,value in [('old',1),('new',2)]:
 if label == 'old': write('Main/Old.lean','def oldValue : Nat := 7\n')
 else: (root/'Main/Old.lean').unlink()
 write('Main/Base.lean',f'def baseValue : Nat := {value}\n')
 write('Main.lean',('import Main.Old\n' if label == 'old' else '')+f'import Main.Base\nexample : baseValue = {value} := rfl\n')
 archive=pathlib.Path('/state/native-'+label+'.tar')
 subprocess.run(['cuenca-prep','capture','--format','git-recipe-v2','--source',str(root),'--output',str(archive)],check=True)
 archive.with_suffix('.sha256').write_text(hashlib.sha256(archive.read_bytes()).hexdigest())
env=dict(os.environ,LAKE_CACHE_DIR='/state/native-prime-cache',LAKE_ARTIFACT_CACHE='true',LAKE_RESTORE_ARTIFACTS='true',LAKE_DIST_CACHE_CHANGED_ONLY='1')
for key in ('LAKE_WRAPPED_EXEC','LAKE_DIST_PRODUCED_LOG','LAKE_DIST_CACHE_PACK','LAKE_CACHE_KEY'): env.pop(key,None)
command('/opt/lean/default/bin/lake','--no-ansi','build','+Main.Base','-o','/state/native-prime.jsonl',env=env)
rows=[json.loads(line) for line in pathlib.Path('/state/native-prime.jsonl').read_text().splitlines()]
assert rows[0]=='2026-03-17' and len(rows)==2,rows
assert isinstance(rows[1][1],str) and rows[1][1].endswith('.ltar'),rows
'''.replace('PIN', repr(pin))


def completed_jobs(text):
    records = [dict(token.split('=', 1) for token in shlex.split(line) if '=' in token)
               for line in text.splitlines() if 'msg="job complete"' in line]
    return [row['job_id'] for row in records]


def run_stage(*args, **kwargs):
    try:
        return _run_stage(*args, **kwargs)
    except Exception:
        # Save the diagnostic files before container_smoke.py removes the containers.
        try:
            code = """import json,pathlib
root=pathlib.Path('/state'); result={}
for folder in root.glob('result-native-*'):
 for name in ('result.json','build.log','stub.log','produced.log','lake-outputs.jsonl',
              'head-cache-preparation/lake.log','head-cache-preparation/mathlib-cache-get.log'):
  p=folder/name
  if p.is_file(): result[str(p)]=p.read_text(errors='replace')[-2000000:]
print(json.dumps(result))
"""
            evidence = kwargs['python'](args[2], code)
            (args[0].output / 'native-failure-evidence.json').write_text(evidence)
        except Exception:
            pass
        raise


def _run_stage(args, release, head, worker, prefix, base_command, host_api, *, run, docker, python, files):
    print('Verify head cache restoration, on-demand worker inputs, remote packing, and no-change reuse', flush=True)
    (args.output / 'native-capture.log').write_text(python(head, capture_script(release['source_toolchain'])))
    # The worker's endpoint as the head's peers file names it.
    files(head, {'/state/native-hosts.json': json.dumps([json.loads(docker('exec', head, 'cat', '/config/peers.json'))['worker-1']])})

    def build(label, source, native=False, retain=False, worker_cache=False):
        command = base_command.copy()
        replacements = {'--state': '/state/native-provider', '--result': '/state/result-native-' + label,
                        '--attempt-id': prefix + '-native-' + label, '--bundle': '/state/native-' + source + '.tar',
                        '--digest': docker('exec', head, 'cat', '/state/native-' + source + '.sha256'),
                        '--hosts': '/state/native-hosts.json'}
        for key, value in replacements.items():
            command[command.index(key) + 1] = value
        if retain:
            command += ['--output', 'head']
        if native:
            # A standalone build names its profile file; attempts select by project.
            command += ['--lake-cache-profile', '/state/native-profiles/smoke/profile.json']
            if worker_cache:
                command += ['--worker-cache']
        command += ['--', '+Main']
        with (args.output / ('native-' + label + '.log')).open('w') as log:
            run('docker', 'exec', head, *command, stdout=log, stderr=subprocess.STDOUT, timeout=180)
        result = json.loads(docker('exec', head, 'cat', '/state/result-native-' + label + '/result.json'))
        assert result['state'] == 'succeeded' and result['cleanup'], result
        return result

    scope = 'cuenca/native-smoke/' + release['cache_key']
    setup = r'''import hashlib,json,pathlib,shutil,subprocess,time,urllib.request
scope=SCOPE
store=pathlib.Path('/state/native-store'); (store/'artifacts'/scope).mkdir(parents=True)
rows=[json.loads(line) for line in pathlib.Path('/state/native-prime.jsonl').read_text().splitlines()]
for key,name in rows[1:]:
 shutil.copyfile(pathlib.Path('/state/native-prime-cache/artifacts')/name,store/'artifacts'/scope/(name.split('.')[0]+'.art'))
(store/'health').write_text('ok')
subprocess.Popen(['python3','-m','http.server','8096','--bind','0.0.0.0','--directory',str(store)],stdout=open('/state/native-http.log','w'),stderr=subprocess.STDOUT,start_new_session=True)
for i in range(100):
 try:
  urllib.request.urlopen('http://127.0.0.1:8096/health',timeout=1).read(); break
 except OSError: time.sleep(.05)
else: raise RuntimeError('native smoke HTTP server did not start')
config=pathlib.Path('/state/native-config.toml')
config.write_text('[[cache.service]]\nname = "smoke"\nkind = "s3"\nartifactEndpoint = "http://'+HEAD+':8096/artifacts"\nrevisionEndpoint = "http://'+HEAD+':8096/revisions"\n')
pathlib.Path('/state/native-profiles/smoke').mkdir(parents=True,exist_ok=True)
profile=dict(cache_key=ENVIRONMENT,directory='/state/native-cache',config=str(config),config_sha256=hashlib.sha256(config.read_bytes()).hexdigest(),service='smoke',scope=scope,mappings=[dict(path='/state/native-prime.jsonl',sha256=hashlib.sha256(pathlib.Path('/state/native-prime.jsonl').read_bytes()).hexdigest())])
pathlib.Path('/state/native-profiles/smoke/profile.json').write_text(json.dumps(profile))
'''.replace('SCOPE', repr(scope)).replace('HEAD', repr(head)).replace('ENVIRONMENT', repr(release['cache_key']))
    python(head, setup)
    outbox = '/state/host/cache-outbox/' + release['cache_key']
    inspect_outbox = '''import hashlib,json,pathlib
root=pathlib.Path(PATH)
rows=[]
for p in sorted(root.glob('*.json')):
 r=json.loads(p.read_text()); a=root/r['path']; assert a.is_file() and a.stat().st_size==r['size'] and hashlib.sha256(a.read_bytes()).hexdigest()==r['sha256'],r; rows.append(r)
print(json.dumps(rows))
'''.replace('PATH', repr(outbox))
    before = json.loads(python(worker, inspect_outbox))
    # Only seedless requests opt into the head's ordinary dependency cache command.
    # The tiny dependency runs a real Lake-built executable, with no external
    # downloads. Its marker proves that the configured directory reaches it.
    python(head, """import json,pathlib
p=pathlib.Path('/state/native-profiles/smoke/profile.json'); profile=json.loads(p.read_text())
profile['mathlib_cache_directory']='/state/native-mathlib-cache'
p.write_text(json.dumps(profile))
""")

    def cache_preparation(result, label, *, require_worker=True):
        head_receipt = result['head_cache_preparation']
        worker_receipts = result.get('cache_preparations', [])
        assert len(worker_receipts) <= 1, result
        if require_worker:
            assert len(worker_receipts) == 1, result
        assert head_receipt['dependencies_only'] and head_receipt['mathlib_cache_get'], head_receipt
        assert head_receipt['mathlib_cache_seconds'] > 0, head_receipt
        for receipt in [head_receipt, *worker_receipts]:
            assert receipt['attempt_id'] == prefix + '-native-' + label, receipt
            assert receipt['cache_key'] == release['cache_key'], receipt
        for receipt in worker_receipts:
            assert receipt['participant_id'] == 'worker-1', receipt
            assert receipt['dependencies_only'] and not receipt.get('mathlib_cache_get'), receipt
            assert not receipt['cache_miss'] and receipt['exit_code'] == 0, receipt
            assert receipt['mapping_sha256'] == head_receipt['mapping_sha256'], receipt
        marker = '/state/native-mathlib-cache/' + prefix + '-native-' + label + '.marker'
        assert docker('exec', head, 'cat', marker) == 'get\n/state/native-mathlib-cache'
        python(worker, f'from pathlib import Path; assert not Path({marker!r}).exists()')
        log = docker('exec', head, 'cat', '/state/result-native-' + label + '/head-cache-preparation/mathlib-cache-get.log')
        (args.output / ('native-' + label + '-mathlib-cache-get.log')).write_text(log)

    # Fresh workspaces: the head restores the pinned mapping of Main.Base and
    # compiles Main; the worker prepares the same frozen mapping.
    cached = build('seedless-changed', 'new', native=True, worker_cache=True, retain=True)
    cached_stub = docker('exec', head, 'cat', '/state/result-native-seedless-changed/stub.log')
    assert sorted(completed_jobs(cached_stub)) == ['native_fixture_Main', 'native_fixture_Main:ltar'], cached_stub
    assert cached['remote_jobs'] == 2, cached
    journal = docker('exec', head, 'cat', '/state/result-native-seedless-changed/produced.log').splitlines()
    assert any(path.endswith('/Main/Base.olean') for path in journal), journal
    cache_preparation(cached, 'seedless-changed')
    retained = json.loads(docker('exec', head, 'cuenca-workspace', 'inspect', '--state', '/state/native-provider',
                                '--handle', cached['handles'][0], '--source-format', 'git-recipe-v2'))
    python(head, """import json,pathlib
p=pathlib.Path(DESCRIPTION); d=json.loads(p.read_text()); root=p.parent/d['workspace']
assert not (root/'Main/Old.lean').exists()
for suffix in ('.olean','.trace'):
 assert not (root/('.lake/build/lib/lean/Main/Old'+suffix)).exists()
""".replace('DESCRIPTION', repr(retained['description_file'])))
    docker('exec', head, 'cuenca-workspace', 'release', '--state', '/state/native-provider',
           '--handle', cached['handles'][0], '--source-format', 'git-recipe-v2')
    after = json.loads(python(worker, inspect_outbox))
    new_receipts = [row for row in after if row not in before]
    assert len(new_receipts) == 1 and new_receipts[0]['job_id'] == 'native_fixture_Main:ltar', new_receipts
    assert new_receipts[0]['attempt_id'] == prefix + '-native-seedless-changed', new_receipts
    verify = r'''import hashlib,json,pathlib,shutil
mapping=pathlib.Path('/state/result-native-seedless-changed/lake-outputs.jsonl')
rows=[json.loads(line) for line in mapping.read_text().splitlines()]
assert rows[0]=='2026-03-17' and len(rows)==2,rows
name=rows[1][1]; assert isinstance(name,str) and name.endswith('.ltar'),rows
archive=pathlib.Path('/state/native-cache/artifacts')/name
receipt=RECEIPT
assert archive.stat().st_size==receipt['size'] and hashlib.sha256(archive.read_bytes()).hexdigest()==receipt['sha256'],receipt
profile=json.loads(pathlib.Path('/state/native-profiles/smoke/profile.json').read_text())
profile['mappings'].append(dict(path=str(mapping),sha256=hashlib.sha256(mapping.read_bytes()).hexdigest()))
pathlib.Path('/state/native-profiles/smoke/profile.json').write_text(json.dumps(profile))
# Force the second build to download both accepted archives through the native GET path.
shutil.copyfile(archive,pathlib.Path('/state/native-store/artifacts')/profile['scope']/(name.split('.')[0]+'.art'))
shutil.rmtree('/state/native-cache')
print(json.dumps(dict(mapping_entries=len(rows)-1,archive_sha256=receipt['sha256'],archive_bytes=receipt['size'])))
'''.replace('RECEIPT', repr(new_receipts[0]))
    evidence = json.loads(python(head, verify))
    again = build('nochange', 'new', native=True, worker_cache=True)
    # A cache-only head can finish before a worker's preparation completes.
    # The seedless changed request above proves worker preparation and compilation;
    # this request must cancel unused preparation and still clean up safely.
    cache_preparation(again, 'nochange', require_worker=False)
    nochange_stub = python(head, "from pathlib import Path; p=Path('/state/result-native-nochange/stub.log'); print(p.read_text() if p.exists() else '',end='')")
    assert completed_jobs(nochange_stub) == [] and again.get('remote_jobs', 0) == 0, again
    empty_map = json.loads(python(head, "import json,pathlib; print(json.dumps([json.loads(s) for s in pathlib.Path('/state/result-native-nochange/lake-outputs.jsonl').read_text().splitlines()]))"))
    assert empty_map == ['2026-03-17'], empty_map
    assert json.loads(python(worker, inspect_outbox)) == after, 'no-change build added an outbox pack'
    http_log = docker('exec', head, 'cat', '/state/native-http.log')
    assert http_log.count('GET /artifacts/') >= 3, http_log
    for label in ('seedless-changed', 'nochange'):
        for name in ('build.log', 'stub.log', 'produced.log', 'result.json', 'lake-outputs.jsonl'):
            path = '/state/result-native-' + label + '/' + name
            text = python(head, "from pathlib import Path; p=Path(%r); print(p.read_text() if p.exists() else '',end='')" % path)
            (args.output / ('native-' + label + '-' + name)).write_text(text)
    return dict(passed=True, changed_compiler_jobs=1, changed_pack_jobs=1, restored_dependency=True,
                seedless_worker_cache=True, stale_mapping_isolation=True,
                standard_mathlib_cache_get=True, mathlib_cache_get_head_only=True,
                worker_inputs_on_demand=True,
                deleted_module_absent=True,
                outbox_matches_native_archive=True, nochange_compiler_jobs=0, nochange_pack_jobs=0,
                http_artifact_gets=http_log.count('GET /artifacts/'), **evidence)


def main():
    """Run only the native-cache stage on an image."""
    import argparse
    import uuid
    import container_smoke as smoke
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('release', type=Path)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--toolchains', required=True, type=Path, help='host table with unpacked archive directories')
    args = parser.parse_args()
    base = args.output
    release = json.loads((args.release / 'release.json').read_text())
    for pin, entry in json.loads(args.toolchains.read_text()).items():
        args.output = base / entry['cache_key']
        run_one(args, dict(release, source_toolchain=pin, cache_key=entry['cache_key'],
                           toolchain_sha256=entry['sha256'], toolchain_directory=entry['directory']))


def run_one(args, release):
    import container_smoke as smoke
    table = {release['source_toolchain']: dict(cache_key=release['cache_key'], sha256=release['toolchain_sha256'], directory='/opt/lean')}
    args.output.mkdir(parents=True, exist_ok=False)
    prefix = 'native-smoke-' + uuid.uuid4().hex[:10]
    head, worker = prefix + '-head', prefix + '-worker'
    containers, cleanup_errors = [], []
    report = dict(passed=False, image=release['image'], network_cleanup=False)
    addresses = {'head': head, 'worker-1': worker}
    made = smoke.identities(addresses)

    def files(container, content):
        smoke.run('docker', 'exec', '-i', container, 'python3', '-c', smoke.WRITE_FILES, input=json.dumps(content), capture_output=True, text=True)

    try:
        smoke.docker('network', 'create', '--internal', prefix)
        for name, container in (('head', head), ('worker-1', worker)):
            smoke.docker('run', '-d', '--name', container, '--network', prefix, '--read-only', '--cap-drop', 'ALL',
                         '--security-opt', 'no-new-privileges', '--cpus', '2', '--memory', '2g', '--pids-limit', '2048',
                         '--tmpfs', '/state:rw,exec,size=1g,uid=10001,gid=10001,mode=0700',
                         '--tmpfs', '/config:rw,size=4m,uid=10001,gid=10001,mode=0700',
                         '--tmpfs', '/tmp:rw,exec,size=1g,mode=1777', '--env', 'LEAN_SYSROOT=/opt/lean/default',
                         '--env', 'PATH=/opt/lean/default/bin:/opt/cuenca:/usr/bin:/bin',
                         '--mount', 'type=bind,src=' + release['toolchain_directory'] + ',dst=/opt/lean,readonly',
                         release['image'], 'sleep', 'infinity')
            containers.append(container)
            config = dict(role='worker', overlay_ipv4=container, slots=2, max_workers=2,
                          max_running_attempts=1, cpus=2, memory_mb=2048, image=release['image'],
                          toolchains=table,
                          min_free_bytes=64 * 1024**2, native_cache_outbox=True)
            files(container, {'/config/toolchains.json': json.dumps(table), '/config/config.json': json.dumps(config),
                              **smoke.machine_files(name, addresses, made)})
            cmd = smoke.host_command(config)
            smoke.python(container, "import subprocess;subprocess.Popen(%r,stdout=open('/state/host.log','w'),stderr=subprocess.STDOUT,start_new_session=True)" % cmd)
        command = ['cuenca-build', '--state', '/state/provider', '--result', '/state/result', '--attempt-id', prefix,
                   '--bundle', '/state/not-used.tar', '--digest', '0'*64, '--toolchain-root', '/opt/lean',
                   '--cache-key', release['cache_key'], '--toolchain-sha256', release['toolchain_sha256'], '--source-format', 'git-recipe-v2',
                   '--hosts', '/state/hosts.json', *smoke.BUILD_IDENTITY, '--slots', '1', '--coordinator-listen', '0.0.0.0:0',
                   '--coordinator-host', head]
        report['native_cache'] = run_stage(args, release, head, worker, prefix, command, smoke.host_api,
                                           run=smoke.run, docker=smoke.docker, python=smoke.python, files=files)
        report['passed'] = True
    finally:
        for container in containers:
            try:
                (args.output / (container + '-host.log')).write_text(smoke.docker('exec', container, 'cat', '/state/host.log'))
            except Exception:
                pass
            try:
                smoke.docker('rm', '-f', container)
            except Exception:
                cleanup_errors.append('container ' + container)
        try:
            smoke.docker('network', 'rm', prefix)
            report['network_cleanup'] = True
        except Exception:
            cleanup_errors.append('network ' + prefix)
        report['cleanup_errors'] = cleanup_errors
        report['passed'] = report['passed'] and not cleanup_errors
        (args.output / 'result.json').write_text(json.dumps(report, indent=2) + '\n')
    assert report['passed'], report
    print('PASS: head cache restoration, on-demand worker inputs, remote pack outbox, and zero-job HTTP reuse', flush=True)


if __name__ == '__main__':
    main()
