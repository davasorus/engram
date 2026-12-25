#!/usr/bin/env python3
"""Tiny deterministic OpenAI-compatible embeddings server for CI smoke tests.

Listens on 127.0.0.1:${FAKE_EMBED_PORT:-12345} and returns a 768-dimensional
hashed bag-of-words vector for POST /v1/embeddings. It is intentionally
small and dependency-free; it exists so CI can exercise the real semantic
search and re-embed paths without a model server.
"""
import hashlib
import json
import os
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DIMS = 768


def embed(text):
    vec = [0.0] * DIMS
    for token in re.findall(r"[\w]+", text.lower()):
        digest = hashlib.blake2b(token.encode(), digest_size=8).digest()
        n = int.from_bytes(digest, "big")
        vec[n % DIMS] += 1.0 + ((n >> 32) % 7) / 7.0
    # Normalize so cosine similarity is well-behaved.
    norm = sum(v * v for v in vec) ** 0.5
    if norm:
        vec = [v / norm for v in vec]
    return vec


class Handler(BaseHTTPRequestHandler):
    def log_message(self, fmt, *args):
        pass

    def do_POST(self):
        if self.path.rstrip("/") != "/v1/embeddings":
            self.send_error(404)
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            req = json.loads(self.rfile.read(length) or b"{}")
            text = req.get("input", "")
            if isinstance(text, list):
                text = " ".join(str(x) for x in text)
            body = json.dumps({
                "object": "list",
                "data": [{"object": "embedding", "index": 0, "embedding": embed(str(text))}],
                "model": req.get("model", "fake"),
                "usage": {"prompt_tokens": 1, "total_tokens": 1},
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except Exception as exc:  # pragma: no cover - CI helper
            body = json.dumps({"error": {"message": str(exc)}}).encode()
            self.send_response(500)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)


if __name__ == "__main__":
    port = int(os.environ.get("FAKE_EMBED_PORT", "12345"))
    host = os.environ.get("FAKE_EMBED_HOST", "127.0.0.1")
    ThreadingHTTPServer((host, port), Handler).serve_forever()