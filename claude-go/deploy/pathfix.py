#!/usr/bin/env python3
# pathfix: 18081 → 127.0.0.1:18085, 将老客户端路径 /messages 重写为 /v1/messages
import http.server, urllib.request, urllib.error, os, sys

UP = os.environ.get("PATHFIX_UP", "http://127.0.0.1:18085")
PORT = int(os.environ.get("PATHFIX_PORT", "18081"))
HOP = {"connection","keep-alive","proxy-authenticate","proxy-authorization","te","trailers","transfer-encoding","upgrade","content-length"}

class H(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def _forward(self):
        n = int(self.headers.get("content-length", "0") or 0)
        body = self.rfile.read(n) if n else None
        path = self.path
        if path == "/messages" or path.startswith("/messages?"):
            path = "/v1/messages" + (path.partition("?")[2] and "?" + path.partition("?")[2] or "")
        req = urllib.request.Request(UP + path, data=body, method=self.command)
        for k, v in self.headers.items():
            if k.lower() not in HOP and k.lower() != "host":
                req.add_header(k, v)
        started = False
        try:
            with urllib.request.urlopen(req, timeout=1900) as r:
                ct = r.headers.get("content-type", "application/json")
                if "text/event-stream" in ct.lower():
                    # SSE 必须边收边转: r.read() 会把整条流缓到结束才回, 既让
                    # 客户端等不到首字节(5min 超时), 也把流式回答退化成一次性响应。
                    self.send_response(r.status)
                    for k, v in r.headers.items():
                        if k.lower() not in HOP:
                            self.send_header(k, v)
                    self.send_header("connection", "close")
                    self.end_headers()
                    self.wfile.flush()
                    self.close_connection = True
                    started = True
                    read = getattr(r, "read1", r.read)
                    while True:
                        chunk = read(8192)
                        if not chunk:
                            break
                        self.wfile.write(chunk)
                        self.wfile.flush()
                else:
                    data = r.read()
                    self.send_response(r.status)
                    self.send_header("content-type", ct)
                    self.send_header("content-length", str(len(data)))
                    self.end_headers()
                    self.wfile.write(data)
        except urllib.error.HTTPError as e:
            if started:
                return
            data = e.read()
            self.send_response(e.code)
            self.send_header("content-type", e.headers.get("content-type", "application/json"))
            self.send_header("content-length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
        except Exception as e:
            if started:
                return
            data = ('{"error":{"message":"pathfix: %s","type":"api_error"}}' % e).encode()
            self.send_response(502)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
    do_POST = _forward
    do_GET = _forward
    def log_message(self, fmt, *a):
        sys.stderr.write("[pathfix] %s\n" % (fmt % a))
        sys.stderr.flush()

http.server.ThreadingHTTPServer(("0.0.0.0", PORT), H).serve_forever()
