#!/usr/bin/env python3
"""Tests for pr-watch against a fake GitHub, no network."""
import json, os, subprocess, sys, tempfile, threading, unittest
from http.server import BaseHTTPRequestHandler, HTTPServer

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "pr-watch")

PR = {"number": 7, "title": "thing", "state": "open", "merged": False,
      "head": {"sha": "aaa"}, "user": {"login": "other"}}

class FakeGitHub(BaseHTTPRequestHandler):
    fail = 0
    def log_message(self, *a):
        pass
    def do_GET(self):
        if FakeGitHub.fail:
            self.send_response(500)
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        body = b"[]"
        if self.path.startswith("/repos/o/r/pulls?"):
            body = json.dumps([PR]).encode()
        elif self.path.startswith("/repos/o/r/issues/7/comments"):
            body = json.dumps([{"id": 1, "user": {"login": "other"}, "body": "look here"}]).encode()
        elif self.path.startswith("/repos/o/r/pulls/7/reviews"):
            body = json.dumps([{"id": 2, "user": {"login": "other"}, "state": "CHANGES_REQUESTED", "body": "fix it"}]).encode()
        elif self.path.startswith("/repos/o/r/commits/aaa/check-runs"):
            body = json.dumps({"total_count": 1, "check_runs": [
                {"name": "ci", "status": "completed", "conclusion": "failure", "html_url": "http://x"}]}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(body)

class T(unittest.TestCase):
    def setUp(self):
        self.srv = HTTPServer(("127.0.0.1", 0), FakeGitHub)
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.srv.server_address[1]
        self.dir = tempfile.mkdtemp()
        self.state = os.path.join(self.dir, "state.json")
    def tearDown(self):
        self.srv.shutdown()
    def run_watch(self, extra=()):
        return subprocess.run([sys.executable, SCRIPT, "--api-base", self.base, "--repos", "o/r",
                               "--login", "me", "--state", self.state, "--interval", "1",
                               "--idle-exit", "2", "--scratch-dir", self.dir] + list(extra),
                              capture_output=True, text=True, timeout=60)
    def test_events_reported_once(self):
        r = self.run_watch()
        self.assertEqual(r.returncode, 0, r.stderr)
        for want in ("comment by other", "review CHANGES_REQUESTED by other", "check ci: failure"):
            self.assertIn(want, r.stdout)
        r2 = self.run_watch(["--idle-exit", "2"])
        self.assertEqual(r2.returncode, 0)
        self.assertNotIn("comment by other", r2.stdout)
    def test_own_events_not_reported(self):
        r = self.run_watch()
        self.assertNotIn("by me:", r.stdout)
    def test_lock_held(self):
        os.makedirs(os.path.dirname(self.state), exist_ok=True)
        import fcntl
        fd = os.open(self.state + ".lock", os.O_CREAT | os.O_RDWR)
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        r = self.run_watch()
        self.assertEqual(r.returncode, 3)
        self.assertIn("lock", r.stderr)
        os.close(fd)
    def test_five_failures(self):
        FakeGitHub.fail = 1
        r = self.run_watch(["--max-failures", "2"])
        self.assertEqual(r.returncode, 1)
        self.assertIn("consecutive API failures", r.stderr)
        FakeGitHub.fail = 0
    def test_long_body_to_scratch(self):
        class Big(FakeGitHub):
            def do_GET(self):
                if self.path.startswith("/repos/o/r/issues/7/comments"):
                    body = json.dumps([{"id": 3, "user": {"login": "other"}, "body": "z" * 3000}]).encode()
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.end_headers()
                    self.wfile.write(body)
                    return
                FakeGitHub.do_GET(self)
        srv = HTTPServer(("127.0.0.1", 0), Big)
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        base = "http://127.0.0.1:%d" % srv.server_address[1]
        r = subprocess.run([sys.executable, SCRIPT, "--api-base", base, "--repos", "o/r",
                            "--login", "me", "--state", self.state, "--interval", "1",
                            "--idle-exit", "2", "--scratch-dir", self.dir],
                           capture_output=True, text=True, timeout=60)
        self.assertIn("[full body in pr-watch-o-r-7.txt]", r.stdout)
        self.assertTrue(os.path.exists(os.path.join(self.dir, "pr-watch-o-r-7.txt")))
        srv.shutdown()
    def test_required_flags(self):
        r = subprocess.run([sys.executable, SCRIPT, "--api-base", self.base, "--state", self.state],
                           capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 2)
        self.assertIn("required", r.stderr)

if __name__ == "__main__":
    unittest.main(verbosity=2)