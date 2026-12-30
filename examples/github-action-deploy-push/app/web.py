#!/usr/bin/env python3
"""Tiny HTTP service used by the deploy-push example.

It prints its build identity (APP_VERSION / BUILD_TIME, set from the compose
file) and every variable loaded from the compose `env_file: .env`, so a deploy
is visible on the wire. No third-party dependencies.
"""

import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer

VERSION = os.environ.get("APP_VERSION", "dev")
BUILD_TIME = os.environ.get("BUILD_TIME", "unknown")
PORT = int(os.environ.get("PORT", "8080"))

# Names declared in .env (kept in sync with the file) so the response can list
# exactly the variables that came from env_file. Values are read at startup.
ENV_FILE_VARS = ("APP_GREETING",)
ENV_VARS = {name: os.environ.get(name, "<unset>") for name in ENV_FILE_VARS}


class Handler(BaseHTTPRequestHandler):
    def _json(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path in ("/", "/version"):
            self._json(200, {
                "version": VERSION,
                "build_time": BUILD_TIME,
                "env": ENV_VARS,
            })
            return
        if self.path == "/healthz":
            self._json(200, {"status": "ok", "version": VERSION})
            return
        self._json(404, {"error": "not found"})

    def log_message(self, fmt, *args):
        # Keep container logs quiet; dockroll captures stdout/stderr.
        pass


if __name__ == "__main__":
    HTTPServer(("0.0.0.0", PORT), Handler).serve_forever()
