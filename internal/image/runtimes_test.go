package image

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// Two servers that do the same: they count the requests in memory, keep the
// body of the last one in a file, and answer with the processor they see,
// the count and what the file holds.
const (
	pythonServer = `
import os
from http.server import BaseHTTPRequestHandler, HTTPServer

count = 0

class App(BaseHTTPRequestHandler):
    def do_POST(self):
        global count
        count += 1
        with open("/srv/kept", "wb") as f:
            f.write(self.rfile.read(int(self.headers["Content-Length"])))
        with open("/srv/kept") as f:
            body = f"{os.uname().machine} {count} {f.read()}".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass

HTTPServer(("", 80), App).serve_forever()
`
	nodeServer = `
const fs = require("node:fs");
let count = 0;
require("node:http").createServer((request, response) => {
  const parts = [];
  request.on("data", (part) => parts.push(part));
  request.on("end", () => {
    count++;
    fs.writeFileSync("/srv/kept", Buffer.concat(parts));
    response.setHeader("Content-Type", "text/plain");
    response.end(process.arch + " " + count + " " + fs.readFileSync("/srv/kept"));
  });
}).listen(80);
`
)

// TestRuntimesOfImages runs images of Python and Node.js for linux/riscv64 as
// others made them, with a small server put beside their files. The variables
// name the archives of the images. Two nodes that read the same log come to
// the same state after every entry: it covers the whole memory of the
// server, as well as what it stored.
func TestRuntimesOfImages(t *testing.T) {
	for _, c := range []struct {
		name, variable, program, file, server string
	}{
		{"Python", "SERV_TEST_PYTHON", "python3", "app.py", pythonServer},
		{"Node.js", "SERV_TEST_NODE", "node", "app.js", nodeServer},
	} {
		t.Run(c.name, func(t *testing.T) {
			archive := os.Getenv(c.variable)
			if archive == "" {
				t.Skipf("%s names no image", c.variable)
			}
			img, err := os.ReadFile(archive)
			if err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			code, err := Compose(context.Background(), []Container{{
				Name: "web", Archive: img, Front: 80,
				Entrypoint: []string{c.program, "/srv/" + c.file},
				Mounts:     []Mount{{Target: "srv", Files: map[string][]byte{c.file: []byte(c.server)}}},
			}}, nil, nil, sqldb.Engine{}, &log)
			if err != nil {
				t.Fatalf("%v\n%s", err, log.String())
			}
			t.Log(log.String())

			// node reads the log from its first entry, and gives the state
			// after the deploy and after each request.
			node := func() (roots []chain.Hash) {
				a := &app{t: t, m: &state.Machine{Runner: &cgi.Runner{}, SQL: sqldb.Engine{}}}
				for _, e := range state.EncodeApp(code) {
					if _, err := a.apply(e); err != nil {
						t.Fatal(err)
					}
				}
				roots = append(roots, a.m.Root())
				a.says("tea", "riscv64 1 tea")
				roots = append(roots, a.m.Root())
				a.says("milk", "riscv64 2 milk")
				return append(roots, a.m.Root())
			}
			first, second := node(), node()
			for i := range first {
				if first[i] != second[i] {
					t.Errorf("after %d requests one node has the state %x, the other %x", i, first[i], second[i])
				}
				if i > 0 && first[i] == first[i-1] {
					t.Errorf("request %d changed nothing in the state", i)
				}
			}
			t.Logf("state %x", first[len(first)-1])
		})
	}
}
