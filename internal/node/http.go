package node

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/sgnd/serv/internal/state"
)

// Handler serves the services of the app over HTTP.
//
//	GET    /status
//	GET    /kv/{key}       PUT /kv/{key}       DELETE /kv/{key}
//	GET    /cache/{key}    PUT /cache/{key}?ttl=<seconds>
//	GET    /queue/{name}   POST /queue/{name}  POST /queue/{name}/pop
//	POST   /blob           GET /blob/{sha256 hex}
//	POST   /deploy         the app's code (WebAssembly); answers with its hash
//	POST   /app/{path...}  a request the app may answer with writes
//	GET    /app/{path...}  a question to the app; its writes are dropped
//
// The handler has no sign-in: whoever reaches it writes with the node's
// account. Listen on a local address only.
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		s := n.Status()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{ // a failed write to the client has no one to report to
			"applied": s.Applied,
			"head":    hex.EncodeToString(s.Head[:]),
			"root":    hex.EncodeToString(s.Root[:]),
		})
	})
	mux.HandleFunc("GET /kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		var v []byte
		var ok bool
		n.View(func(m *state.Machine) { v, ok = m.KV(r.PathValue("key")) })
		reply(w, v, ok)
	})
	mux.HandleFunc("PUT /kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func(body []byte) []byte { return state.EncodeKVSet(r.PathValue("key"), body) })
	})
	mux.HandleFunc("DELETE /kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func([]byte) []byte { return state.EncodeKVDel(r.PathValue("key")) })
	})
	mux.HandleFunc("GET /cache/{key}", func(w http.ResponseWriter, r *http.Request) {
		var v []byte
		var ok bool
		n.View(func(m *state.Machine) { v, ok = m.Cache(r.PathValue("key"), uint64(time.Now().Unix())) })
		reply(w, v, ok)
	})
	mux.HandleFunc("PUT /cache/{key}", func(w http.ResponseWriter, r *http.Request) {
		ttl, err := strconv.ParseUint(r.URL.Query().Get("ttl"), 10, 64)
		if err != nil || ttl == 0 {
			http.Error(w, "ttl must be a number of seconds above 0", http.StatusBadRequest)
			return
		}
		n.write(w, r, func(body []byte) []byte { return state.EncodeCacheSet(r.PathValue("key"), body, ttl) })
	})
	mux.HandleFunc("GET /queue/{name}", func(w http.ResponseWriter, r *http.Request) {
		var l uint64
		n.View(func(m *state.Machine) { l = m.QueueLen(r.PathValue("name")) })
		_, _ = io.WriteString(w, strconv.FormatUint(l, 10))
	})
	mux.HandleFunc("POST /queue/{name}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func(body []byte) []byte { return state.EncodeQueuePush(r.PathValue("name"), body) })
	})
	mux.HandleFunc("POST /queue/{name}/pop", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func([]byte) []byte { return state.EncodeQueuePop(r.PathValue("name")) })
	})
	mux.HandleFunc("POST /blob", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, state.EncodeBlobPut)
	})
	mux.HandleFunc("GET /blob/{sum}", func(w http.ResponseWriter, r *http.Request) {
		raw, err := hex.DecodeString(r.PathValue("sum"))
		if err != nil || len(raw) != 32 {
			http.Error(w, "blob address must be 64 hex characters", http.StatusBadRequest)
			return
		}
		var v []byte
		var ok bool
		n.View(func(m *state.Machine) { v, ok = m.Blob([32]byte(raw)) })
		reply(w, v, ok)
	})
	mux.HandleFunc("POST /deploy", func(w http.ResponseWriter, r *http.Request) {
		code, err := io.ReadAll(http.MaxBytesReader(w, r.Body, state.MaxApp))
		if err != nil {
			http.Error(w, "app code is larger than "+strconv.Itoa(state.MaxApp)+" bytes", http.StatusRequestEntityTooLarge)
			return
		}
		sum, err := n.Deploy(r.Context(), code)
		if err != nil {
			slog.Error("deploy failed", "err", err)
			http.Error(w, "deploy failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, hex.EncodeToString(sum[:]))
	})
	mux.HandleFunc("POST /app/{path...}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func(body []byte) []byte {
			return state.EncodeCall(append([]byte(r.PathValue("path")+"\n"), body...))
		})
	})
	mux.HandleFunc("GET /app/{path...}", func(w http.ResponseWriter, r *http.Request) {
		var out []byte
		var err error
		n.View(func(m *state.Machine) {
			out, err = m.Query([]byte(r.PathValue("path")+"\n"+r.URL.RawQuery), uint64(time.Now().Unix()))
		})
		if err != nil {
			appError(w, err)
			return
		}
		_, _ = w.Write(out)
	})
	return mux
}

func appError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrNoApp):
		http.Error(w, "no app is deployed", http.StatusNotFound)
	case errors.Is(err, state.ErrAppFailed):
		slog.Warn("app failed", "err", err)
		http.Error(w, "the app failed; nothing was changed", http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

func reply(w http.ResponseWriter, v []byte, ok bool) {
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(v)
}

// write reads the request body, sends the entry encode builds from it, and
// answers with what the entry gave back.
func (n *Node) write(w http.ResponseWriter, r *http.Request, encode func(body []byte) []byte) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, state.MaxValue))
	if err != nil {
		http.Error(w, "body is larger than "+strconv.Itoa(state.MaxValue)+" bytes", http.StatusRequestEntityTooLarge)
		return
	}
	res, err := n.Write(r.Context(), encode(body))
	switch {
	case errors.Is(err, state.ErrBadEntry), errors.Is(err, state.ErrNoApp), errors.Is(err, state.ErrAppFailed):
		appError(w, err)
	case err != nil:
		slog.Error("write failed", "err", err)
		http.Error(w, "write failed", http.StatusBadGateway)
	case !res.Found:
		w.WriteHeader(http.StatusNoContent) // pop on an empty queue
	case len(res.Value) == 32 && r.URL.Path == "/blob":
		_, _ = io.WriteString(w, hex.EncodeToString(res.Value))
	default:
		_, _ = w.Write(res.Value)
	}
}
