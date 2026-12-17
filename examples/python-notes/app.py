"""A web server in Python that keeps notes in the SQL database of its app.

GET / lists them, POST / adds the body as one. Nothing in it is special for
serv but the address of the database, SERV_URL.
"""
import json
import os
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer


def sql(path, statement, *args):
    body = json.dumps({"sql": statement, "args": args}).encode()
    request = urllib.request.Request(
        os.environ["SERV_URL"] + path, body, {"Content-Type": "application/json"}
    )
    with urllib.request.urlopen(request) as answer:
        return json.load(answer)


class Notes(BaseHTTPRequestHandler):
    def do_GET(self):
        sent = sql("/_serv/sql/query", "SELECT name FROM sqlite_master WHERE name = 'notes'")
        rows = sql("/_serv/sql/query", "SELECT id, text FROM notes ORDER BY id")["rows"] if sent["rows"] else []
        self.answer(200, rows)

    def do_POST(self):
        text = self.rfile.read(int(self.headers["Content-Length"])).decode()
        sql("/_serv/sql", "CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY, text TEXT)")
        sql("/_serv/sql", "INSERT INTO notes (text) VALUES (?)", text)
        self.answer(201, {"kept": text})

    def answer(self, status, what):
        body = json.dumps(what).encode() + b"\n"
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    HTTPServer(("", int(os.environ["PORT"])), Notes).serve_forever()
