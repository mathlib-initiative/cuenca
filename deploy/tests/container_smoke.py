#!/usr/bin/env python3
"""Exercise the packaged runtime on three isolated, non-root containers, each a build machine."""
import argparse
import json
import os
from pathlib import Path
import re
import ssl
import subprocess
import sys
import tempfile
import uuid

ROOT = Path(__file__).resolve().parents[1]
sys.path[:0] = [str(ROOT / "host"), str(ROOT / "scripts")]
import identity_fixture  # noqa: E402  identities made with the installer's openssl commands
import launch  # noqa: E402  the deployment's own commands for the host service and an attempt


def run(*args, **kwargs):
    return subprocess.run([str(a) for a in args], check=True, **kwargs)


def docker(*args):
    return run("docker", *args, capture_output=True, text=True).stdout.strip()


def python(container, code):
    try:
        return run("docker", "exec", "-i", container, "python3", "-", input=code, capture_output=True, text=True).stdout.strip()
    except subprocess.CalledProcessError as exc:
        raise RuntimeError((exc.stdout or "") + (exc.stderr or "")) from exc


def capture_code(pin, source_format="git-recipe-v2"):
    return '''import hashlib, json, pathlib, subprocess
root=pathlib.Path('/state/live'); root.mkdir(); (root/'vendor/dep').mkdir(parents=True)
def command(*args): return subprocess.check_output(args,cwd=root,text=True).strip()
def write(path, text): (root/path).write_text(text)
write('lakefile.toml', 'name = "pilot"\\ndefaultTargets = ["Main"]\\n[[require]]\\nname = "dep"\\npath = "vendor/dep"\\n[[lean_lib]]\\nname = "Pilot"\\n[[lean_lib]]\\nname = "Main"\\n')
write('vendor/dep/lakefile.toml', 'name = "dep"\\n[[lean_lib]]\\nname = "Dep"\\n')
write('lean-toolchain', PIN+'\\n'); write('vendor/dep/lean-toolchain', PIN+'\\n')
write('.gitignore', '.lake/\\n'); write('vendor/dep/Dep.lean', 'def depValue : Nat := 7\\n')
(root/'Pilot').mkdir()
# Leave enough queued compiler work for admission after the first job completes.
for i in range(24): write(f'Pilot/M{i}.lean', f'import Dep\\n#eval IO.sleep 250\\ndef val{i} : Nat := depValue\\n')
write('Pilot.lean', ''.join(f'import Pilot.M{i}\\n' for i in range(24)))
write('Main.lean', 'import Pilot\\ndef main : IO Unit := IO.println "baseline"\\n')
command('lake', 'update'); command('git','init','-q'); command('git','add','.')
command('git','-c','user.name=Pilot','-c','user.email=pilot@example.invalid','commit','-qm','Initial fixture')
for name, value in [('a',11),('b',25)]:
 write('vendor/dep/Dep.lean', f'def depValue : Nat := {value}\\n')
 write('Pilot/Extra.lean', f'def label : String := "dirty-{name}"\\n')
 write('Main.lean', 'import Pilot\\nimport Pilot.Extra\\ndef main : IO Unit := IO.println (toString ('+' + '.join(f'val{i}' for i in range(24))+') ++ ":" ++ label)\\n')
 status=command('git','status','--porcelain')
 assert 'vendor/dep/Dep.lean' in status and '?? Pilot/Extra.lean' in status, status
 archive=pathlib.Path('/state/'+name+'.tar')
 subprocess.run(['cuenca-prep','capture','--format',FORMAT,'--source',str(root),'--output',str(archive)],check=True)
 command('lake','build')
 actual=command('lake','env','lean','--run','Main.lean')
 # Keep a matching dependency for the stock consumer of each dirty snapshot.
 consumer=pathlib.Path('/state/check-'+name)
 consumer.mkdir()
 (consumer/'Dep.olean').write_bytes((root/'vendor/dep/.lake/build/lib/lean/Dep.olean').read_bytes())
 (consumer/'Check.lean').write_text('import Main\\n')
 assert actual == str(24*value)+':dirty-'+name, actual
 pathlib.Path('/state/'+name+'.sha256').write_text(hashlib.sha256(archive.read_bytes()).hexdigest())
 pathlib.Path('/state/'+name+'.expected').write_text(actual)
 names={'Dep','Pilot','Main','Extra'}|{'M'+str(i) for i in range(24)}
 hashes={p.name:hashlib.sha256(p.read_bytes()).hexdigest() for p in root.rglob('*') if p.is_file() and p.name.split('.')[0] in names and p.name.endswith(('.olean','.olean.server','.olean.private','.ilean','.ir','.ir.sig','.c'))}
 pathlib.Path('/state/'+name+'.artifacts.json').write_text(json.dumps(hashes))
''' .replace('PIN', repr(pin)).replace('FORMAT', repr(source_format))


# The offline executor needs Bubblewrap and the exported root filesystem of a
# deployed host; these test containers have neither.
EXECUTOR_FLAGS = ("--executor-mode", "--executor-rootfs", "--executor-bubblewrap")


def host_command(config):
    """The deployment's host command, without the offline executor flags.

    This test covers direct execution only. Its attempts get no native
    cache, which needs the sandbox; the normal-client end-to-end build covers
    native execution.
    """
    command = launch.runtime_command(config, "host")
    # The command names the programs in the runtime of the software folder.
    # The test container runs the runtime image itself, so its programs are at its root.
    runtime = os.path.realpath(launch.software.selection(launch.SOFTWARE) / "runtime")
    command = [arg[len(runtime):] if arg.startswith(runtime + "/") else arg for arg in command]
    for flag in EXECUTOR_FLAGS:
        index = command.index(flag)
        del command[index:index + 2]
    # The test container holds the toolchain table in its /config, not in a software folder.
    command[command.index("--toolchains") + 1] = "/config/toolchains.json"
    return command


# The files of a machine's identity in a container, as launch.py names them.
BUILD_IDENTITY = ["--identity-key", "/config/identity/key.pem", "--identity-certificate", "/config/identity/cert.pem"]
# A program that writes files into a container: path to text. A key file is readable by its owner only.
WRITE_FILES = ("import json, pathlib, sys\nfor path, text in json.loads(sys.stdin.read()).items():\n"
               " p = pathlib.Path(path); p.parent.mkdir(parents=True, exist_ok=True); p.write_text(text)\n"
               " p.chmod(0o600 if p.name == 'key.pem' else 0o644)")
# The host API of the machine itself, with the machine's identity (role admin). Arguments: the deployment's host
# directory, the machine's address, the directory of its identities (machine_identities), the method and the path.
HOST_API = '''import sys
sys.path.insert(0, sys.argv[1])
import servicetls
address, directory, method, path = sys.argv[2:6]
identity = servicetls.identity(directory + "/identity")
with servicetls.open_request("https://" + address + ":8090/v1/" + path, method, sys.stdin.buffer if method == "PUT" else None,
                             identity=identity, receiver=identity[1].read_text(), service="host", timeout=120) as response:
    print(response.read().decode() or "null")
'''
# The observer's certificate on the same machine: the observation status and the ordinary status. Same arguments
# as HOST_API without the method and the path.
OBSERVE = '''import json, sys, urllib.error
sys.path.insert(0, sys.argv[1])
import servicetls
address, directory = sys.argv[2:4]
def get(path):
    try:
        return 200, servicetls.call("https://" + address + ":8090" + path, identity=servicetls.identity(directory + "/observer"),
                                    receiver=open(directory + "/identity/cert.pem").read(), service="host", timeout=30)
    except urllib.error.HTTPError as error: return error.code, None
print(json.dumps([get("/v1/observation/status"), get("/v1/status")[0]]))
'''


def check_machine():
    """The service-TLS calls of the test need what production's root programs have: Python with OpenSSL 3.5 or
    later, and root to enter a container's network namespace."""
    if ssl.OPENSSL_VERSION_INFO < (3, 5):
        raise RuntimeError("the container test needs Python with OpenSSL 3.5 or later on this machine, not " + ssl.OPENSSL_VERSION)
    if os.geteuid() != 0:
        raise RuntimeError("the container test needs root on this machine to enter the network namespace of a container")


def machine_identities(container, directory):
    """Copy the machine's and the observer's identities from a container into directory; give the container's address."""
    for name in ("identity", "observer"):
        (directory / name).mkdir(mode=0o700)
        for file in ("key.pem", "cert.pem"):
            path = directory / name / file
            path.write_text(docker("exec", container, "cat", "/config/" + name + "/" + file) + "\n")
            path.chmod(0o600)
    return docker("inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", container)


def machine_call(container, code, *args, stdin=subprocess.DEVNULL):
    """Run a service-TLS program as root on the machine of a container, as production does.

    In production, root runs every service-TLS call with the host's python3 and the deployment's deploy/host
    (for example hostapi.py and the installer's probes), never with the runtime image's Python, whose OpenSSL
    can be older than 3.5. The program runs with this machine's Python and this checkout's deploy/host in the
    container's network namespace: the host service gives the machine's own certificate (role admin) only to
    a caller on the same machine. Gives the standard output.
    """
    pid = docker("inspect", "--format", "{{.State.Pid}}", container)
    with tempfile.TemporaryDirectory() as directory:
        address = machine_identities(container, Path(directory))
        try:
            return run("nsenter", "--target", pid, "--net", "--", sys.executable, "-I", "-c", code,
                       str(ROOT / "host"), address, directory, *args, stdin=stdin, capture_output=True, text=True).stdout
        except subprocess.CalledProcessError as exc:
            raise RuntimeError("service call on %s failed: %s" % (container, (exc.stderr or "").strip())) from exc


def host_api(container, method, path, data=None):
    """Call the host API of a container's machine with the machine's identity (role admin)."""
    return json.loads(machine_call(container, HOST_API, method, path, stdin=data or subprocess.DEVNULL))


def identities(names):
    """Make the identity of each machine and of an observer with this machine's openssl (3.5 or later).

    Gives name to (key, certificate), both PEM; the observer's name is "observer".
    """
    check_machine()
    program = identity_fixture.openssl()
    if program is None:
        raise RuntimeError("the container test needs openssl 3.5 or later on this machine")
    made = {}
    with tempfile.TemporaryDirectory() as temp:
        for name in list(names) + ["observer"]:
            service = "observer" if name == "observer" else "host"
            certificate = identity_fixture.make_identity(program, Path(temp) / name, service, "smoke " + name + " " + service)
            made[name] = ((Path(temp) / name / "key.pem").read_text(), certificate)
    return made


def machine_files(name, addresses, made):
    """The identity, trust file and peers of one machine; every machine is a head of the others.

    The machine trusts its own certificate as admin, the others' as head and the observer's as observer.
    """
    trust = [dict(name=name + "/host", role="admin", certificate=made[name][1]),
             dict(name="control/observer", role="observer", certificate=made["observer"][1])]
    trust += [dict(name=peer + "/host", role="head", certificate=made[peer][1]) for peer in addresses if peer != name]
    peers = {peer: {"url": "https://" + address + ":8090", "certificate": made[peer][1]} for peer, address in addresses.items() if peer != name}
    return {"/config/identity/key.pem": made[name][0], "/config/identity/cert.pem": made[name][1],
            "/config/observer/key.pem": made["observer"][0], "/config/observer/cert.pem": made["observer"][1],
            "/config/trust.json": json.dumps(trust), "/config/peers.json": json.dumps(peers)}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("release", type=Path)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--source-format", choices=["git-recipe-v2"], default="git-recipe-v2")
    parser.add_argument("--require-peak-rss", action="store_true", help="require per-job process memory measurements")
    parser.add_argument("--native-cache", action="store_true", help="also verify native restore, remote pack outbox, and zero-job reuse")
    parser.add_argument("--toolchains", required=True, type=Path, help="host table with verified unpacked archive directories")
    args = parser.parse_args()
    base = args.output
    release = json.loads((args.release / "release.json").read_text())
    for pin, entry in json.loads(args.toolchains.read_text()).items():
        args.output = base / entry['cache_key']
        run_one(args, dict(release, source_toolchain=pin, cache_key=entry['cache_key'],
                           toolchain_sha256=entry['sha256'], toolchain_directory=entry['directory']))


def run_one(args, release):
    table = {release['source_toolchain']: dict(cache_key=release['cache_key'], sha256=release['toolchain_sha256'], directory='/opt/lean')}
    args.output.mkdir(parents=True, exist_ok=False)
    image = release["image"]
    prefix = "cuenca-pilot-" + uuid.uuid4().hex[:10]
    network = prefix
    containers, processes, logs = [], [], []
    report = {"passed": False, "image": image, "builds": {}, "network_cleanup": False}
    head = prefix + "-head"
    workers = [prefix + "-worker-1", prefix + "-worker-2"]
    # A machine's name in the fleet, as its peers and the controller know it.
    machines = {"head": head, "worker-1": workers[0], "worker-2": workers[1]}
    made = identities(machines)

    def files(container, content):
        """Write files into a container: path to text."""
        run("docker", "exec", "-i", container, "python3", "-c", WRITE_FILES, input=json.dumps(content), capture_output=True, text=True)

    try:
        docker("network", "create", "--internal", network)
        for name in [head] + workers:
            docker("run", "-d", "--name", name, "--network", network, "--read-only", "--cap-drop", "ALL",
                   "--security-opt", "no-new-privileges", "--cpus", "2", "--memory", "2g", "--pids-limit", "2048",
                   "--tmpfs", "/state:rw,exec,size=1g,uid=10001,gid=10001,mode=0700",
                   "--tmpfs", "/config:rw,size=4m,uid=10001,gid=10001,mode=0700",
                   "--tmpfs", "/tmp:rw,exec,size=1g,mode=1777",
                   "--env", "LEAN_SYSROOT=/opt/lean/default",
                   "--env", "PATH=/opt/lean/default/bin:/opt/cuenca:/usr/bin:/bin",
                   "--mount", "type=bind,src=" + release["toolchain_directory"] + ",dst=/opt/lean,readonly",
                   image, "sleep", "infinity")
            containers.append(name)
        # Every machine runs the host service with the deployment's own command
        # and files: its configuration, its identity, its trust file, and the
        # other machines as its peers. A container's name stands for the machine's address.
        configs = {}
        for machine, container in machines.items():
            configs[machine] = dict(role="worker", overlay_ipv4=container, slots=2, max_workers=2, max_running_attempts=1, cpus=2, memory_mb=2048,
                                    image=image, toolchains=table,
                                    # The state of these containers is a tmpfs, which shares no storage between files
                                    # and has less room than a machine's reserve.
                                    min_free_bytes=64 * 1024**2)
            if args.native_cache:
                configs[machine]["native_cache_outbox"] = True
            files(container, {"/config/toolchains.json": json.dumps(table), "/config/config.json": json.dumps(configs[machine]),
                              **machine_files(machine, machines, made)})
            cmd = host_command(configs[machine])
            python(container, f"import subprocess; subprocess.Popen({cmd!r}, stdout=open('/state/host.log','w'), stderr=subprocess.STDOUT, start_new_session=True)")
        endpoints = [{"url": "https://" + machines[name] + ":8090", "certificate": made[name][1]} for name in ("worker-1", "worker-2")]
        python(head, f"from pathlib import Path; Path('/state/hosts.json').write_text({json.dumps(endpoints)!r})")
        print("Capture edited dependency files and an untracked source file; verify local baselines", flush=True)
        (args.output / "capture.log").write_text(python(head, capture_code(release["source_toolchain"], args.source_format)))
        commands = {}
        for label in ("a", "b"):
            digest = docker("exec", head, "cat", "/state/" + label + ".sha256")
            cmd = ["cuenca-build", "--state", "/state/provider", "--result", "/state/result-" + label,
                   "--attempt-id", prefix + "-" + label, "--bundle", "/state/" + label + ".tar", "--digest", digest,
                   "--toolchain-root", "/opt/lean", "--toolchain-sha256", release["toolchain_sha256"], "--cache-key", release["cache_key"], "--source-format", args.source_format,
                   "--hosts", "/state/hosts.json", *BUILD_IDENTITY, "--slots", "1",
                   "--coordinator-listen", "0.0.0.0:0", "--coordinator-host", head]
            commands[label] = cmd
            log = (args.output / (label + ".log")).open("w"); logs.append(log)
            processes.append(subprocess.Popen(["docker", "exec", head, *cmd], stdout=log, stderr=subprocess.STDOUT))
        print("Run two builds through both worker hosts", flush=True)
        for process in processes:
            if process.wait(timeout=300) != 0:
                raise RuntimeError("build failed; inspect build logs")
        for log in logs: log.close()

        def verify(label, expected_label):
            result = json.loads(docker("exec", head, "cat", "/state/result-" + label + "/result.json"))
            assert result["state"] == "succeeded" and result["cleanup"], result
            assert result["remote_jobs"] > 0, result
            path = "/tmp/artifacts-" + label
            docker("exec", head, "mkdir", path)
            docker("exec", head, "tar", "-xf", result["artifacts"], "-C", path)
            consumer = "/state/check-" + expected_label
            actual = docker("exec", "-e", "LEAN_PATH=" + path + "/build/lib/lean:" + consumer,
                            head, "lean", "--run", consumer + "/Check.lean")
            expected = docker("exec", head, "cat", "/state/" + expected_label + ".expected")
            assert actual == expected, (actual, expected)
            check = '''import pathlib,hashlib,json
root=pathlib.Path(PATH)
names={'Dep','Pilot','Main','Extra'}|{'M'+str(i) for i in range(24)}
actual={p.name:hashlib.sha256(p.read_bytes()).hexdigest() for p in root.rglob('*') if p.is_file() and p.name.split('.')[0] in names and p.name.endswith(('.olean','.olean.server','.olean.private','.ilean','.ir','.ir.sig','.c'))}
expected=json.loads(pathlib.Path(EXPECTED).read_text())
assert actual and actual==expected,(actual,expected)
print(json.dumps(actual))
'''.replace('PATH', repr(path)).replace('EXPECTED', repr('/state/'+expected_label+'.artifacts.json'))
            result["artifact_hashes"] = json.loads(python(head, check))
            result["verified_output"] = actual
            peaks = []
            for index, worker in enumerate(workers, 1):
                handle = result["handles"][index]
                inspect_provider = ["--source-format", args.source_format]
                receipt = json.loads(docker("exec", worker, "cuenca-workspace", "inspect",
                                            "--state", "/state/host/workspaces", "--handle", handle,
                                            *inspect_provider))
                assert receipt["state"] == "released", receipt
                docker("exec", worker, "test", "!", "-e", "/state/host/workspaces/" + handle + "/data")
                docker("exec", worker, "test", "!", "-e", "/state/host/workspaces/released/" + handle + "/data")
                log = docker("exec", head, "cat", "/state/result-" + label + f"/worker-{index}.log")
                assert 'msg="run done"' in log, "worker executed no jobs"
                if args.require_peak_rss:
                    for line in log.splitlines():
                        if 'msg="run done"' in line:
                            match = re.search(r'\bpeak_rss_bytes=(\d+)\b', line)
                            assert match and int(match[1]) > 0, "job memory measurement is absent"
                            peaks.append(int(match[1]))
            if args.require_peak_rss:
                assert len(peaks) == result["remote_jobs"], "job memory measurement count differs"
                result["peak_rss_bytes"] = max(peaks, default=0)
            # Stock Lake sends full setup maps. The wide module must also
            # exercise closure expansion for all 24 imports on a worker.
            assert result["frontend"] == "default" and result["critical_path_slots"] == 2, result
            stub_log = docker("exec", head, "cat", "/state/result-" + label + "/stub.log")
            complete = [line for line in stub_log.splitlines() if 'msg="job complete"' in line]
            assert complete, "stub log carries no completed jobs"
            setup_bytes = []
            for line in complete:
                assert "schema=2" in line, line
                match = re.search(r"\bsetup_bytes=(\d+)\b", line)
                assert match, line
                setup_bytes.append(int(match[1]))
            assert len(complete) == result["remote_jobs"] and min(setup_bytes) > 0, setup_bytes
            assert max(int(re.search(r"\bexpanded_inputs=(\d+)\b", line)[1]) for line in complete) >= 24
            result["schema"] = 2
            result["max_setup_bytes"] = max(setup_bytes)
            report["builds"][label] = result
            return result

        verify("a", "a"); verify("b", "b")

        for worker in workers + [head]:
            status = host_api(worker, "GET", "status")
            assert status["workers"] == [] and status["info"]["cuenca_revision"] == release["cuenca_revision"], status
            assert status["attempts"] == [] and status["max_running_attempts"] == 1, status
        # The observer's certificate opens the observation routes and no other route.
        for worker in workers + [head]:
            (code, view), ordinary_code = json.loads(machine_call(worker, OBSERVE))
            assert code == 200 and view["version"] == 1 and view["attempts"] == [], (code, view)
            assert ordinary_code == 403, ordinary_code
        if args.native_cache:
            from container_native_cache import run_stage
            report["native_cache"] = run_stage(args, release, head, workers[0], prefix, commands["a"], host_api,
                                               run=run, docker=docker, python=python, files=files)
        report["passed"] = True
    finally:
        cleanup_errors = []
        for name in containers:
            for log in ("host.log", "controller.log", "attempts.log"):
                try:
                    (args.output / (name + "-" + log)).write_text(docker("exec", name, "cat", "/state/" + log))
                except subprocess.CalledProcessError:
                    pass
            try:
                # The build logs of the attempts that a controller placed here.
                (args.output / (name + "-attempt-builds.log")).write_text(docker("exec", name, "sh", "-c", "tail -n +1 /state/attempt-*.log 2>/dev/null || true"))
            except subprocess.CalledProcessError:
                pass
        for name in reversed(containers):
            try:
                docker("rm", "-f", name)
            except subprocess.CalledProcessError as exc:
                cleanup_errors.append(str(exc))
        for process in processes:
            if process.poll() is None:
                process.wait(timeout=20)
        for log in logs:
            log.close()
        try:
            docker("network", "rm", network)
        except subprocess.CalledProcessError as exc:
            cleanup_errors.append(str(exc))
        report["network_cleanup"] = not cleanup_errors
        report["cleanup_errors"] = cleanup_errors
        report["passed"] = report["passed"] and not cleanup_errors
        (args.output / "result.json").write_text(json.dumps(report, indent=2) + "\n")
    if not report["passed"]:
        raise RuntimeError("container cleanup failed")
    # Requests through the controller prepare pinned GitHub sources; the normal end-to-end build covers them.
    print("PASS: complete runtime, dirty sources, concurrent builds, released workspaces", flush=True)


if __name__ == '__main__':
    main()
