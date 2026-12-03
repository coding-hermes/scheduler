import http.server
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import unittest

RUNNER = Path(__file__).with_name('bunker_agent_runner.py')
SECRET = 'test-secret-runner-12345'


class Handler(http.server.BaseHTTPRequestHandler):
    status = 200
    content = '```sh\nprintf artifact > result.txt\n```'
    received = None

    def do_POST(self):
        type(self).received = (self.path, self.headers.get('Authorization'),
                               json.loads(self.rfile.read(int(self.headers['Content-Length']))))
        self.send_response(self.status)
        self.end_headers()
        self.wfile.write(json.dumps({'provider': 'example', 'usage': {'total_tokens': 7},
                                   'choices': [{'message': {'content': self.content}}]}).encode())

    def log_message(self, *args):
        pass


class RunnerTest(unittest.TestCase):
    def setUp(self):
        self.server = http.server.HTTPServer(('127.0.0.1', 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.tmp = tempfile.TemporaryDirectory(dir=os.environ.get('TMPDIR'))
        Handler.status = 200
        Handler.content = '```sh\nprintf artifact > result.txt\n```'
        Handler.received = None

    def tearDown(self):
        self.server.shutdown()
        self.thread.join()
        self.server.server_close()
        self.tmp.cleanup()

    def invoke(self):
        env = os.environ.copy()
        env.update(ROUTER_URL='http://127.0.0.1:%d' % self.server.server_port,
                   ROUTER_API_KEY=SECRET, MODEL='test/model', PROMPT='generate',
                   JOB_DIR=self.tmp.name)
        proc = subprocess.run([sys.executable, str(RUNNER)], env=env, input='',
                              text=True, capture_output=True, timeout=10)
        self.assertNotIn(SECRET, proc.stdout + proc.stderr)
        return proc, json.loads(proc.stdout)

    def test_success_script_mode_no_stdin(self):
        Handler.content = '```sh\nread value || true\nprintf artifact > result.txt\n```'
        proc, result = self.invoke()
        self.assertEqual(proc.returncode, 0)
        self.assertEqual((result['model_http'], result['command_exit'], result['total_tokens']), (200, 0, 7))
        self.assertEqual(Path(self.tmp.name, 'result.txt').read_text(), 'artifact')
        self.assertEqual(Handler.received[0:2], ('/v1/chat/completions', 'Bearer ' + SECRET))
        self.assertEqual(Handler.received[2]['model'], 'test/model')
        self.assertEqual(sorted(os.listdir(self.tmp.name)), ['result.txt'])

    def test_http_error_does_not_execute(self):
        Handler.status = 403
        proc, result = self.invoke()
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual((result['model_http'], result['error']), (403, 'model_http_error'))
        self.assertEqual(os.listdir(self.tmp.name), [])

    def test_secret_in_command_is_rejected(self):
        Handler.content = '```sh\nprintf ' + SECRET + ' > secret.txt\n```'
        proc, result = self.invoke()
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(result['error'], 'secret_in_command')
        self.assertEqual(os.listdir(self.tmp.name), [])

    def test_environment_does_not_leak(self):
        Handler.content = '```sh\nenv > env.txt\n```'
        proc, result = self.invoke()
        self.assertEqual(proc.returncode, 0)
        self.assertNotIn(SECRET, Path(self.tmp.name, 'env.txt').read_text())
        self.assertEqual(result['command_exit'], 0)

    def test_missing_block_fails(self):
        Handler.content = 'no commands'
        proc, result = self.invoke()
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(result['error'], 'missing_command_block')


if __name__ == '__main__':
    unittest.main()
