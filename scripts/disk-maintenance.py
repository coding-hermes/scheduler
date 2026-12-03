#!/usr/bin/env python3
"""Conservative, opt-in host disk maintenance. See docs/disk-maintenance.md."""
import argparse
import fcntl
import os
import pathlib
import subprocess
import sys


def run(*args, cwd=None):
    return subprocess.check_output(args, cwd=cwd, stderr=subprocess.STDOUT, text=True).strip()


def size(path):
    return run('du', '-sh', '--', str(path)) if path.exists() else '0\t' + str(path)


def blocks(path):
    # du includes ignored files; never follow directory symlinks.
    return int(run('du', '-sk', '--', str(path)).split()[0]) if path.exists() else 0


def main():
    p = argparse.ArgumentParser()
    p.add_argument('--repo', required=True, help='canonical repository for worktree metadata')
    p.add_argument('--root', required=True, help='directory containing eligible worktrees')
    p.add_argument('--base', required=True, help='fully qualified locally verified base ref')
    p.add_argument('--wave-lock', required=True, help='lock shared by every wave dispatcher')
    p.add_argument('--apply', action='store_true', help='execute cache trim and reaping')
    args = p.parse_args()
    root = pathlib.Path(args.root).resolve(strict=True)
    repo = pathlib.Path(args.repo).resolve(strict=True)
    if not args.base.startswith('refs/'):
        raise ValueError('base must be a fully qualified ref')
    # A pre-existing shared lock is mandatory: creating our own would not coordinate.
    with open(args.wave_lock, 'r+') as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError('active wave or maintenance holds the wave lock')
        cache = pathlib.Path(run('go', 'env', 'GOCACHE'))
        if not cache.is_absolute() or cache == pathlib.Path('/'):
            raise ValueError('unsafe GOCACHE')
        base = run('git', 'rev-parse', '--verify', args.base + '^{commit}', cwd=repo)
        records = run('git', 'worktree', 'list', '--porcelain', '-z', cwd=repo).split('\0\0')
        candidates = []
        for record in records:
            fields = record.strip('\0').split('\0')
            if not fields or not fields[0].startswith('worktree '):
                continue
            path = pathlib.Path(fields[0][9:])
            if not path.exists() or path.is_symlink():
                continue
            path = path.resolve()
            if path == repo or path == root or root not in path.parents:
                continue
            if any(x == 'locked' or x.startswith('locked ') or x == 'prunable' or x.startswith('prunable ') for x in fields):
                continue
            candidates.append(path)
        print(f'worktrees before count={len(candidates)} size={size(root)}', flush=True)
        print(f'GOCACHE before {size(cache)}', flush=True)
        if args.apply:
            subprocess.run(['go', 'clean', '-cache'], check=True)
        for path in candidates:
            try:
                head = run('git', 'rev-parse', '--verify', 'HEAD^{commit}', cwd=path)
                ahead = int(run('git', 'rev-list', '--count', base + '..' + head, cwd=path))
                clean = not run('git', 'status', '--porcelain=v1', '--untracked-files=all', cwd=path)
                # Even ignored files can be valuable. Never reap when any exist.
                no_extra = not run('git', 'clean', '-ndx', cwd=path)
                identical = run('git', 'rev-parse', head + '^{tree}', cwd=path) == run('git', 'rev-parse', base + '^{tree}', cwd=path)
                print(f'candidate={path} ahead={ahead} clean={clean} content_identical={identical} no_extra={no_extra}', flush=True)
                if args.apply and ahead == 0 and clean and identical and no_extra:
                    subprocess.run(['git', 'worktree', 'remove', '--', str(path)], cwd=repo, check=True)
            except (subprocess.CalledProcessError, OSError) as exc:
                raise RuntimeError(f'cannot verify/remove {path}: {exc}') from exc
        remaining = sum(path.exists() for path in candidates)
        print(f'worktrees after count={remaining} size={size(root)}', flush=True)
        print(f'GOCACHE after {size(cache)}', flush=True)
        if blocks(cache) >= 40 * 1024 * 1024:
            raise RuntimeError('GOCACHE remains at or above 40 GiB')
        usage = os.statvfs('/')
        print(run('df', '-h', '/'), flush=True)
        if usage.f_bavail * 100 < (usage.f_blocks - usage.f_bfree + usage.f_bavail) * 15:
            raise RuntimeError('CRITICAL: root filesystem has less than 15% free')


if __name__ == '__main__':
    try:
        main()
    except (OSError, ValueError, RuntimeError, subprocess.CalledProcessError) as exc:
        print(f'disk-maintenance FAILED: {exc}', file=sys.stderr)
        sys.exit(1)
