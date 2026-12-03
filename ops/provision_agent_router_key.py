#!/usr/bin/env python3
"""Provision one restricted 9router key; see docs/agent-router-key-provisioning.md."""
import argparse
import json
import os
import re
import stat
import sys
import urllib.error
import urllib.parse
import urllib.request


class ProvisionError(Exception):
    pass


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def private_read(path):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_uid != os.geteuid() or st.st_mode & 0o077:
            raise ProvisionError("credential file must be owner-owned and private (mode 0600 or stricter)")
        with os.fdopen(fd, encoding="utf-8") as f:
            fd = -1
            value = f.read().strip()
        if not value or '\n' in value or '\r' in value:
            raise ProvisionError("invalid credential file")
        return value
    finally:
        if fd >= 0:
            os.close(fd)


def validate_base(base):
    p = urllib.parse.urlsplit(base)
    if p.scheme not in ("http", "https") or not p.hostname or p.username or p.password or p.query or p.fragment or p.path not in ("", "/"):
        raise ProvisionError("router URL must be an origin without credentials, path, query, or fragment")
    if p.scheme == "http" and p.hostname not in ("127.0.0.1", "::1", "localhost"):
        raise ProvisionError("non-loopback router URL must use HTTPS")
    return base.rstrip('/')


def request(base, path, method, auth_header, auth, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(base + path, data=data, method=method,
                                 headers={auth_header: auth, "Content-Type": "application/json"})
    try:
        with urllib.request.build_opener(NoRedirect()).open(req, timeout=15) as resp:
            status, raw = resp.status, resp.read(1048577)
    except urllib.error.HTTPError as e:
        with e:
            status, raw = e.code, e.read(1048577)
    except (OSError, ValueError):
        raise ProvisionError("router request failed; check connectivity and reconcile router state") from None
    if len(raw) > 1048576:
        raise ProvisionError("router response too large")
    try:
        parsed = json.loads(raw)
    except (ValueError, UnicodeDecodeError):
        parsed = None
    return status, parsed


def provision(base, cookie, agent, allow, denied, outfile):
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_.-]{0,79}", agent):
        raise ProvisionError("invalid agent identifier")
    if not allow or len(allow) > 200 or any(not x or x != x.strip() or len(x) > 256 or '*' in x for x in allow):
        raise ProvisionError("supply 1-200 explicit, non-wildcard allowlist entries")
    if len({x.lower() for x in allow}) != len(allow) or not denied or denied != denied.strip() or denied.lower() in {x.lower() for x in allow}:
        raise ProvisionError("allowlist must be unique and denied model must be distinct")
    # Reserve the file before creating any router key. Never overwrite or follow links.
    fd = os.open(outfile, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
    key_id = None
    completed = False
    try:
        status, response = request(base, '/api/keys', 'POST', 'Cookie', cookie, {'name': 'agent:' + agent})
        if status != 201 or not isinstance(response, dict):
            raise ProvisionError("key creation failed or outcome unknown; reconcile router keys")
        key_id, key = response.get('id'), response.get('key')
        if not isinstance(key_id, str) or not re.fullmatch(r'[A-Za-z0-9_-]+', key_id) or not isinstance(key, str) or not key or '\n' in key or '\r' in key:
            raise ProvisionError("invalid create response; reconcile router keys")
        path = '/api/keys/' + key_id
        status, _ = request(base, path, 'PUT', 'Cookie', cookie, {'access': {'restricted': True, 'allow': allow}})
        if status != 200:
            raise ProvisionError("could not restrict key")
        status, record = request(base, path, 'GET', 'Cookie', cookie)
        record = record.get('key') if isinstance(record, dict) else None
        access = record.get('access') if isinstance(record, dict) else None
        if status != 200 or not isinstance(access, dict) or access.get('restricted') is not True or access.get('allow') != allow or record.get('id') != key_id:
            raise ProvisionError("restricted key readback mismatch")
        status, denial = request(base, '/v1/chat/completions', 'POST', 'Authorization', 'Bearer ' + key,
                                 {'model': denied, 'messages': [{'role': 'user', 'content': 'access check'}], 'max_tokens': 1})
        message = denial.get('error', {}).get('message', '') if isinstance(denial, dict) and isinstance(denial.get('error'), dict) else ''
        if status != 403 or not isinstance(message, str) or 'not allowed to use model' not in message or denied not in message:
            raise ProvisionError("unlisted-model refusal not verified")
        with os.fdopen(fd, 'w', encoding='utf-8') as f:
            fd = -1
            f.write(key + '\n')
            f.flush()
            os.fsync(f.fileno())
        completed = True
        return key_id
    finally:
        if fd >= 0:
            os.close(fd)
        if not completed:
            try:
                os.unlink(outfile)
            except OSError:
                pass
            if key_id and isinstance(key_id, str) and re.fullmatch(r'[A-Za-z0-9_-]+', key_id):
                try:
                    request(base, '/api/keys/' + key_id, 'DELETE', 'Cookie', cookie)
                except ProvisionError:
                    pass


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--router', required=True)
    p.add_argument('--cookie-file', required=True, help='private file containing dashboard Cookie header')
    p.add_argument('--agent', required=True)
    p.add_argument('--allow', action='append', required=True)
    p.add_argument('--deny-test-model', required=True)
    p.add_argument('--output', required=True, help='new private key file; must not already exist')
    a = p.parse_args()
    try:
        key_id = provision(validate_base(a.router), private_read(a.cookie_file), a.agent, a.allow, a.deny_test_model, a.output)
        print(json.dumps({'agent': a.agent, 'key_id': key_id, 'restricted': True, 'denial_verified': True}))
    except (ProvisionError, OSError):
        # Never print server responses or exception strings; they may contain credentials.
        print('Provisioning failed; reconcile router keys before retrying. No key was handed off.', file=sys.stderr)
        return 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
