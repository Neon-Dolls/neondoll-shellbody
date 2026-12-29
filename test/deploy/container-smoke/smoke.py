import errno
import json
import os
import pty
import re
import select
import signal
import subprocess
import time

podman = os.environ.get('PODMAN', 'podman')
core, body, network = (os.environ[f'SMOKE_{name}'] for name in ('CORE', 'BODY', 'NET'))

def run(*args):
    return subprocess.check_output([podman, *args], text=True, stderr=subprocess.STDOUT, timeout=35).strip()

def wait(label, test, seconds=35):
    t = time.monotonic() + seconds
    while time.monotonic() < t:
        try:
            if value := test():
                return value
        except subprocess.CalledProcessError:
            pass
        time.sleep(.35)
    raise RuntimeError(label)

def chat(suffix):
    args = [podman, 'exec', '-it', body, 'neondoll-shellbody']
    print('+', *args, flush=True)
    pid, fd = pty.fork()
    if pid == 0:
        os.execvp(podman, args)
    output = b''
    try:
        def read_ready(pattern):
            nonlocal output
            t = time.monotonic() + 22
            while time.monotonic() < t:
                if match := re.search(pattern, output):
                    return match
                if select.select([fd], [], [], .4)[0]:
                    try:
                        chunk = os.read(fd, 8192)
                    except OSError as exc:
                        if exc.errno != errno.EIO:  # Linux PTY hangup.
                            raise
                        break
                    if not chunk:
                        break
                    output += chunk
            raise RuntimeError('Missing PTY evidence: ' + repr(pattern))
        m = read_ready(rb'attached \(body_id=([^ )]+) session=([^ )]+)\)')
        os.write(fd, f'smoke-{suffix}-restart\n'.encode())
        read_ready(f'smoke-reply-{suffix}-restart'.encode())
        os.write(fd, b'\x04')
        t = time.monotonic() + 10
        while time.monotonic() < t:
            child, code = os.waitpid(pid, os.WNOHANG)
            if child:
                pid = 0
                if code != 0:
                    raise RuntimeError(f'Ctrl-D exit status {code}')
                print('Ctrl-D: client exited 0', flush=True)
                return tuple(v.decode() for v in m.groups())
            if select.select([fd], [], [], .2)[0]:
                try:
                    output += os.read(fd, 8192)
                except OSError as e:
                    if e.errno != errno.EIO:
                        raise
        raise RuntimeError('Ctrl-D did not detach')
    finally:
        print(output.decode(errors='replace').strip(), flush=True)
        os.close(fd)
        if pid:
            try:
                os.kill(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            os.waitpid(pid, 0)

def require(condition, message):
    if not condition:
        raise RuntimeError(message)


def verify_isolation(name):
    data, = json.loads(run('container', 'inspect', name))
    host = data['HostConfig']
    require(host['NetworkMode'] != 'host' and not host['PortBindings'],
            f'{name}: host networking or published ports')
    require(set(data['NetworkSettings']['Networks']) == {network},
            f'{name}: expected only {network}')
    mounts = [(m['Type'], m.get('Name'), m['Destination']) for m in data['Mounts']]
    require(mounts == [('volume', f'{name}-state', '/state')],
            f'{name}: unexpected mounts {mounts!r}')


def daemon_only():
    processes = run('top', body, 'pid,args').splitlines()[1:]
    require(len(processes) == 1 and processes[0].split()[:3] ==
            ['1', 'neondoll-shellbody', 'daemon'], f'Expected only daemon, got {processes!r}')
    print('Detached process check:', processes[0], flush=True)


def auth_sessions(since):
    return set(re.findall(r'auth session=(\S+)', run('logs', '--since', since, body)))


def main():
    net, = json.loads(run('network', 'inspect', network))
    require(net['internal'] and net['driver'] == 'bridge', 'Expected internal bridge')
    for name in (core, body):
        verify_isolation(name)
    print('Isolation: internal bridge, no published ports, named state volumes only', flush=True)
    inspect_start = ('container', 'inspect', '--format',
                     '{{.State.StartedAt.Format "2006-01-02T15:04:05.999999999Z07:00"}}')
    core_start, body_start = (run(*inspect_start, name) for name in (core, body))
    wait('Body daemon never authenticated', lambda: auth_sessions(body_start))
    first = chat('before')
    require(first[0] == run('exec', core, 'cat', '/state/body-id'), 'Unexpected enrolled Body ID')
    daemon_only()
    run('exec', body, 'test', '!', '-e', '/state/fixture-result')
    require('Core received SMOKE_BODY_RESULT_61A7' not in run('logs', core), 'Stale Core result')
    print('+ podman exec', core, 'touch /state/dispatch', flush=True)
    run('exec', core, 'touch', '/state/dispatch')
    wait('Core did not receive detached fixture result',
         lambda: 'Core received SMOKE_BODY_RESULT_61A7' in run('logs', core), 60)
    require(run('exec', body, 'cat', '/state/fixture-result') == 'SMOKE_BODY_RESULT_61A7',
            'Missing expected marker inside Body')
    run('exec', core, 'test', '!', '-e', '/state/fixture-result')
    print('Detached fixture: Body volume marker and Core result both SMOKE_BODY_RESULT_61A7', flush=True)
    print('+ podman restart', body, flush=True)
    run('restart', body)
    restarted_at = run(*inspect_start, body)
    require(restarted_at != body_start, 'Body did not restart')
    verify_isolation(body)
    wait('Body daemon did not authenticate again', lambda: auth_sessions(restarted_at))
    second = chat('after')
    require(first == second, f'Body/chat IDs changed: {first!r} -> {second!r}')
    daemon_only()
    require(run(*inspect_start, core) == core_start, 'Core restarted during the measured sequence')
    print(f'PASS: same Body ID {first[0]} and chat Session ID {first[1]} without re-enrollment', flush=True)
    print(f'Core kept running: {core_start}', flush=True)


if __name__ == '__main__':
    main()
