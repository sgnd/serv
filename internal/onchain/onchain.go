// Package onchain handles an app that lives in contracts only (the contract
// contracts/ServSite.sol and what extends it). Nothing here runs the app:
// reads are free calls answered by the chain's nodes, writes are
// transactions. The HTTP handler is a local client for the user's own
// device, the way a browser is; it is not a server of the app.
package onchain

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
)

const (
	maxPart    = 24575 // ServSite.MAX_PART
	maxHeaders = 32
	maxSend    = 64 << 10
)

// File is one file of a site to publish.
type File struct {
	ContentType string
	Data        []byte
}

// App is one app in a contract.
type App struct {
	c    *evm.Client
	addr chain.Address
}

func New(c *evm.Client, addr chain.Address) *App { return &App{c: c, addr: addr} }

func (a *App) Address() chain.Address { return a.addr }

// Deploy puts the contract of a build artifact (the JSON `forge build`
// writes) on the chain.
func Deploy(ctx context.Context, c *evm.Client, artifact []byte) (*App, error) {
	var parsed struct {
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
	}
	if err := json.Unmarshal(artifact, &parsed); err != nil {
		return nil, fmt.Errorf("build artifact: %w", err)
	}
	code, err := hex.DecodeString(strings.TrimPrefix(parsed.Bytecode.Object, "0x"))
	if err != nil || len(code) == 0 {
		return nil, errors.New("build artifact holds no bytecode; was the contract compiled?")
	}
	addr, err := c.Create(ctx, code)
	if err != nil {
		return nil, fmt.Errorf("deploying the contract: %w", err)
	}
	return New(c, addr), nil
}

// Publish stores the files in the contract. Parts and files the contract
// already holds are skipped, so a second run with the same files sends
// nothing. It returns the number of transactions sent. Files that are in the
// contract but not in files stay.
func (a *App) Publish(ctx context.Context, files map[string]File) (int, error) {
	sent := 0
	for _, path := range slices.Sorted(maps.Keys(files)) {
		f := files[path]
		if f.ContentType == "" {
			return sent, fmt.Errorf("%s has no content type", path)
		}
		var sums [][32]byte
		digest := sha256.New()
		digest.Write([]byte(f.ContentType))
		for part := range slices.Chunk(f.Data, maxPart) {
			sum := sha256.Sum256(part)
			sums = append(sums, sum)
			digest.Write(sum[:])
			at, err := a.c.Call(ctx, a.addr, evm.CallData("parts(bytes32)", evm.Bytes32(sum)))
			if err != nil {
				return sent, err
			}
			if len(at) != 32 {
				return sent, fmt.Errorf("%s is not a ServSite contract", a.addr)
			}
			if [32]byte(at) != ([32]byte{}) {
				continue
			}
			if err := a.c.Send(ctx, a.addr, evm.CallData("putPart(bytes)", evm.Bytes(part))); err != nil {
				return sent, fmt.Errorf("storing a part of %s: %w", path, err)
			}
			sent++
		}
		have, err := a.c.Call(ctx, a.addr, evm.CallData("fileDigest(string)", evm.String(path)))
		if err != nil {
			return sent, err
		}
		if string(have) == string(digest.Sum(nil)) {
			continue
		}
		call := evm.CallData("setFile(string,string,bytes32[])", evm.String(path), evm.String(f.ContentType), evm.Bytes32Array(sums))
		if err := a.c.Send(ctx, a.addr, call); err != nil {
			return sent, fmt.Errorf("publishing %s: %w", path, err)
		}
		sent++
	}
	return sent, nil
}

// Request asks the contract for a path, as ERC-5219 defines it.
func (a *App) Request(ctx context.Context, path string, query [][2]string) (status int, contentType string, body []byte, err error) {
	var resource, params []evm.Arg
	for seg := range strings.SplitSeq(path, "/") {
		if seg != "" {
			resource = append(resource, evm.String(seg))
		}
	}
	for _, kv := range query {
		params = append(params, evm.Tuple(evm.String(kv[0]), evm.String(kv[1])))
	}
	out, err := a.c.Call(ctx, a.addr, evm.CallData("request(string[],(string,string)[])", evm.Array(resource...), evm.Array(params...)))
	if err != nil {
		return 0, "", nil, err
	}
	// (uint256 status, string body, (string,string)[] headers)
	code, err1 := out.Uint(0)
	bodyAt, err2 := out.Uint(32)
	headersAt, err3 := out.Uint(64)
	if err := errors.Join(err1, err2, err3); err != nil {
		return 0, "", nil, err
	}
	if body, err = out.BytesAt(bodyAt); err != nil {
		return 0, "", nil, err
	}
	n, err := out.Uint(headersAt)
	if err != nil {
		return 0, "", nil, err
	}
	base := headersAt + 32
	for i := range min(n, maxHeaders) {
		rel, err := out.Uint(base + 32*i)
		if err != nil {
			return 0, "", nil, err
		}
		item := base + rel
		keyAt, err1 := out.Uint(item)
		valueAt, err2 := out.Uint(item + 32)
		if err := errors.Join(err1, err2); err != nil {
			return 0, "", nil, err
		}
		key, err1 := out.BytesAt(item + keyAt)
		value, err2 := out.BytesAt(item + valueAt)
		if err := errors.Join(err1, err2); err != nil {
			return 0, "", nil, err
		}
		if strings.EqualFold(string(key), "Content-Type") {
			contentType = string(value)
		}
	}
	if code < 100 || code > 599 {
		return 0, "", nil, fmt.Errorf("contract answered with status %d", code)
	}
	return int(code), contentType, body, nil
}

// Send calls a function of the contract in a transaction signed with the
// client's account. signature is like "sign(string)"; args are its
// arguments as text.
func (a *App) Send(ctx context.Context, signature string, args []string) error {
	open, end := strings.IndexByte(signature, '('), strings.LastIndexByte(signature, ')')
	if open <= 0 || end != len(signature)-1 {
		return fmt.Errorf("%q is not a function signature like sign(string)", signature)
	}
	var types []string
	if inner := signature[open+1 : end]; inner != "" {
		types = strings.Split(inner, ",")
	}
	if len(types) != len(args) {
		return fmt.Errorf("%s takes %d arguments, %d given", signature, len(types), len(args))
	}
	encoded := make([]evm.Arg, len(args))
	for i, text := range args {
		var err error
		if encoded[i], err = evm.ParseArg(types[i], text); err != nil {
			return err
		}
	}
	return a.c.Send(ctx, a.addr, evm.CallData(signature, encoded...))
}

// Handler is the local client: it turns the browser's requests on this
// device into reads of the contract. A write goes through
//
//	POST /_serv/send   {"call":"sign(string)","args":["hello"]}
//
// and is signed with the user's own account, when the client was started
// with one. The page is code from the chain and is not trusted with that
// account: only the calls named in allow are signed.
func (a *App) Handler(allow ...string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /_serv/send", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Call string   `json:"call"`
			Args []string `json:"args"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxSend)).Decode(&req); err != nil {
			http.Error(w, `send JSON like {"call":"sign(string)","args":["hello"]}`, http.StatusBadRequest)
			return
		}
		if !slices.Contains(allow, req.Call) {
			http.Error(w, "this client does not sign "+strconv.Quote(req.Call)+"; the person who started it allows calls with -allow", http.StatusForbidden)
			return
		}
		switch err := a.Send(r.Context(), req.Call, req.Args); {
		case errors.Is(err, evm.ErrNoKey):
			http.Error(w, "this client was started without an account, so it can only read; start it with SERV_KEY set", http.StatusForbidden)
		case errors.Is(err, evm.ErrTooCostly):
			http.Error(w, "not sent: the transaction could cost more than the limit of this client", http.StatusForbidden)
		case err != nil:
			slog.Warn("send failed", "err", err)
			http.Error(w, "the chain did not take the transaction", http.StatusBadGateway)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("/_serv/", http.NotFound)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "a write goes through POST /_serv/send", http.StatusMethodNotAllowed)
			return
		}
		var query [][2]string
		values := r.URL.Query()
		for _, k := range slices.Sorted(maps.Keys(values)) {
			for _, v := range values[k] {
				query = append(query, [2]string{k, v})
			}
		}
		status, contentType, body, err := a.Request(r.Context(), r.URL.Path, query)
		if err != nil {
			slog.Warn("read failed", "err", err)
			http.Error(w, "the chain did not answer the read", http.StatusBadGateway)
			return
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(status)
		_, _ = w.Write(body) // nothing to do when the browser went away
	})
	return node.Guard(mux)
}
