"""The page: it asks the API by its name and keeps a list in a volume."""
import html
import http.server
import os
import urllib.request

TITLE = open("/etc/title.txt").read().strip()
VISITS = "/srv/visits/paths"


class Page(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.answer("GET")

    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", 0)))
        with open(VISITS, "a") as f:
            f.write(self.path + "\n")
        self.answer("POST")

    def answer(self, method):
        request = urllib.request.Request(os.environ["API"], method=method)
        with urllib.request.urlopen(request) as said:
            count = said.read().decode()
        paths = open(VISITS).read().split() if os.path.exists(VISITS) else []
        body = f"""<!doctype html><title>{TITLE}</title><h1>{TITLE}</h1>
<p>Counted by the API: {count}. Paths in the volume: {html.escape(", ".join(paths) or "none")}.</p>
<form method="post" action="/again"><button>Count one more</button></form>
""".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


http.server.ThreadingHTTPServer(("", 8000), Page).serve_forever()
