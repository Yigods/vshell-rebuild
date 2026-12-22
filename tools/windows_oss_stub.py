#!/usr/bin/env python3
"""OSS S3 桩（Windows OSS 传输实机测试用）：PUT/GET/DELETE 对象，端口 18295。
服务端 oss 监听器用 OssUrl=http://<宿主 Tailscale IP>:18295，Windows 客户端通过
对象存储轮询与服务端通信。用法: python3 tools/windows_oss_stub.py [port]
"""
import http.server, socketserver, threading, sys
objs = {}; lock = threading.Lock()
class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, *a): pass
    def _send(self, code, data=b""):
        self.send_response(code); self.send_header("Content-Type", "application/octet-stream")
        self.send_header("Content-Length", str(len(data))); self.end_headers()
        if data: self.wfile.write(data)
    def _key(self): return self.path.split("?")[0].rstrip("/").split("/")[-1]
    def do_GET(self):
        with lock: d = objs.get(self._key())
        self._send(404 if d is None else 200, d or b"")
    def do_PUT(self):
        d = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        with lock: objs[self._key()] = d
        self._send(200, b"")
    def do_DELETE(self):
        with lock: objs.pop(self._key(), None)
        self._send(200, b"")
    def do_HEAD(self): self._send(200)
class S(socketserver.ThreadingTCPServer):
    allow_reuse_address = True; daemon_threads = True
if __name__ == "__main__":
    port = int(sys.argv[1]) if len(sys.argv) > 1 else 18295
    with S(("0.0.0.0", port), H) as srv: srv.serve_forever()
