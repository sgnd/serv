"""The API: a number that is kept in Redis."""
import http.server
import os
import socket


def redis(*words):
    """Send one command and return its answer; enough for this example."""
    text = f"*{len(words)}\r\n" + "".join(f"${len(w)}\r\n{w}\r\n" for w in words)
    with socket.create_connection((os.environ["REDIS_HOST"], 6379)) as s:
        s.sendall(text.encode())
        answer = s.makefile("rb")
        head = answer.readline().decode().strip()
        if head[0] == "$" and head != "$-1":
            return answer.readline().decode().strip()
        return None


class API(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.answer(redis("GET", "count") or "0")

    def do_POST(self):
        count = str(int(redis("GET", "count") or 0) + 1)
        redis("SET", "count", count)
        self.answer(count)

    def answer(self, text):
        self.send_response(200)
        self.send_header("Content-Length", str(len(text)))
        self.end_headers()
        self.wfile.write(text.encode())


http.server.HTTPServer(("", 3000), API).serve_forever()
