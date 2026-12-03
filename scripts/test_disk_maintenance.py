import fcntl
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

SCRIPT = Path(__file__).with_name('disk-maintenance.py')


def cmd(*args, cwd=None, env=None):
    return subprocess.run(args, cwd=cwd, env=env, text=True, capture_output=True, check=True).stdout.strip()


class MaintenanceTest(unittest.TestCase):
    def test_safe_reap_and_idempotence(self):
        with tempfile.TemporaryDirectory(dir=os.environ['TMPDIR']) as tmp:
            d = Path(tmp)
            repo, root, cache = d/'repo', d/'trees', d/'cache'
            repo.mkdir(); root.mkdir(); cache.mkdir()
            cmd('git', 'init', '-q', '-b', 'main', str(repo))
            cmd('git', 'config', 'user.email', 'test@example.invalid', cwd=repo)
            cmd('git', 'config', 'user.name', 'Test', cwd=repo)
            (repo/'file').write_text('base')
            cmd('git', 'add', 'file', cwd=repo)
            cmd('git', 'commit', '-qm', 'base', cwd=repo)
            for name in ('safe', 'dirty', 'ignored', 'ahead', 'different'):
                cmd('git', 'worktree', 'add', '-qb', name, str(root/name), 'main', cwd=repo)
            (root/'dirty'/'file').write_text('modified')
            exclude = Path(cmd('git', 'rev-parse', '--git-path', 'info/exclude', cwd=repo))
            if not exclude.is_absolute():
                exclude = repo / exclude
            exclude.write_text('ignored-file\n')
            (root/'ignored'/'ignored-file').write_text('preserve')
            (root/'ahead'/'file').write_text('ahead')
            cmd('git', 'commit', '-qam', 'ahead', cwd=root/'ahead')
            # Base can advance while an old clean tree is behind but non-identical.
            (repo/'other').write_text('new')
            cmd('git', 'add', 'other', cwd=repo)
            cmd('git', 'commit', '-qm', 'advance', cwd=repo)
            # Move safe to current base.
            cmd('git', 'reset', '--hard', 'main', cwd=root/'safe')
            lock = d/'wave.lock'; lock.touch()
            env = dict(os.environ, GOCACHE=str(cache))
            args = ['python3', str(SCRIPT), '--repo', str(repo), '--root', str(root), '--base', 'refs/heads/main', '--wave-lock', str(lock), '--apply']
            out = cmd(*args, env=env)
            self.assertIn('ahead=0 clean=True content_identical=True no_extra=True', out)
            self.assertFalse((root/'safe').exists())
            for name in ('dirty', 'ignored', 'ahead', 'different'):
                self.assertTrue((root/name).exists(), name)
            out2 = cmd(*args, env=env)
            self.assertIn('worktrees after count=4', out2)
            with lock.open('r+') as held:
                fcntl.flock(held, fcntl.LOCK_EX | fcntl.LOCK_NB)
                result = subprocess.run(args, env=env, text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('active wave', result.stderr)


if __name__ == '__main__':
    unittest.main()
