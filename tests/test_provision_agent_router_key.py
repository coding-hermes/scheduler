import importlib.util
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

spec = importlib.util.spec_from_file_location('provision', Path(__file__).resolve().parents[1] / 'ops/provision_agent_router_key.py')
provision = importlib.util.module_from_spec(spec)
spec.loader.exec_module(provision)


class Router(BaseHTTPRequestHandler):
    records = {}
    lookups = 0
    calls = []
    mode = 'normal'

    def log_message(self, *args):
        pass

    def send_json(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        self.calls.append((self.command, self.path))
        if self.path == '/api/keys':
            key_id = str(len(self.records) + 1)
            key = 'secret-' + key_id
            self.records[key_id] = {'id': key_id, 'key': key, 'name': body['name'], 'access': {'restricted': False, 'allow': []}}
            self.send_json(201, {'id': key_id, 'key': key})
        else:
            key = self.headers.get('Authorization', '').removeprefix('Bearer ')
            rec = next((r for r in self.records.values() if r['key'] == key), None)
            if rec and rec['access']['restricted'] and body['model'] not in rec['access']['allow'] and self.mode != 'allow_denied':
                self.send_json(403, {'error': {'message': 'This API key is not allowed to use model "' + body['model'] + '"'}})
                return
            type(self).lookups += 1
            self.send_json(200, {'choices': []})

    def do_PUT(self):
        body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        self.calls.append((self.command, self.path))
        if self.mode != 'ignore_update':
            self.records[self.path.rsplit('/', 1)[-1]]['access'] = body['access']
        self.send_json(200, {})

    def do_GET(self):
        self.calls.append((self.command, self.path))
        self.send_json(200, {'key': self.records[self.path.rsplit('/', 1)[-1]]})

    def do_DELETE(self):
        self.calls.append((self.command, self.path))
        self.records.pop(self.path.rsplit('/', 1)[-1], None)
        self.send_json(200, {'success': True})


class ProvisionTests(unittest.TestCase):
    def setUp(self):
        Router.records, Router.lookups, Router.calls, Router.mode = {}, 0, [], 'normal'
        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Router)
        self.thread = threading.Thread(target=self.server.serve_forever, daemon=True)
        self.thread.start()
        self.base = 'http://127.0.0.1:' + str(self.server.server_port)
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)

    def make(self, agent):
        path = Path(self.tmp.name) / agent
        keyid = provision.provision(self.base, 'session=test', agent, ['cx/allowed'], 'cx/denied', str(path))
        return keyid, path

    def test_distinct_keys_and_denial_precedes_provider_lookup(self):
        a, path_a = self.make('alice')
        b, path_b = self.make('bob')
        self.assertNotEqual(a, b)
        self.assertNotEqual(path_a.read_text(), path_b.read_text())
        self.assertEqual(path_a.stat().st_mode & 0o777, 0o600)
        self.assertEqual(Router.lookups, 0)
        self.assertEqual(Router.records[a]['access'], {'restricted': True, 'allow': ['cx/allowed']})
        status, _ = provision.request(self.base, '/v1/chat/completions', 'POST', 'Authorization', 'Bearer ' + path_a.read_text().strip(), {'model': 'cx/allowed'})
        self.assertEqual(status, 200)
        self.assertEqual(Router.lookups, 1)

    def test_unrestricted_readback_or_failed_denial_never_handed_off(self):
        for mode in ('ignore_update', 'allow_denied'):
            with self.subTest(mode=mode):
                Router.mode = mode
                with self.assertRaises(provision.ProvisionError):
                    self.make(mode)
                self.assertFalse((Path(self.tmp.name) / mode).exists())
                self.assertEqual(Router.records, {})

    def test_existing_output_and_invalid_input_do_not_create(self):
        path = Path(self.tmp.name) / 'existing'
        path.write_text('keep')
        with self.assertRaises(FileExistsError):
            provision.provision(self.base, 'cookie', 'agent', ['cx/a'], 'cx/b', str(path))
        with self.assertRaises(provision.ProvisionError):
            provision.provision(self.base, 'cookie', 'agent', ['*'], 'cx/b', str(path) + '2')
        self.assertEqual(Router.records, {})
        self.assertEqual(path.read_text(), 'keep')

    def test_cookie_permissions_and_transport(self):
        path = Path(self.tmp.name) / 'cookie'
        path.write_text('session=test')
        os.chmod(path, 0o644)
        with self.assertRaises(provision.ProvisionError):
            provision.private_read(str(path))
        os.chmod(path, 0o600)
        self.assertEqual(provision.private_read(str(path)), 'session=test')
        with self.assertRaises(provision.ProvisionError):
            provision.validate_base('http://remote.example')
        self.assertEqual(provision.validate_base(self.base), self.base)


if __name__ == '__main__':
    unittest.main()
