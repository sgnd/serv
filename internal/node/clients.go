package node

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// Clients of Redis and of Postgres at an address of this node. What they
// say and are told is in package wire. There are no passwords, so it is for
// a local address only.

const (
	redisConns = 256             // at one time
	redisIdle  = 5 * time.Minute // a connection without a command
	pgConns    = 64
	pgIdle     = 5 * time.Minute
)

// messageTime is how long the questions of one message may wait for their
// turn, and how long a client may take to read a part of the answer. A write
// has no limit of its own: it takes as long as the chain does, with many
// confirmations longer than any fixed limit, and one that is given up counts
// all the same. It ends by itself when the chain stands still.
var messageTime = 2 * time.Minute

// served is a node as a client works on it, for one message.
type served struct {
	*Node
	ctx  context.Context // of the message
	conn context.Context // of the connection: that of its writes
}

// Write implements wire.Store. A client may read when it may not write: see
// Unpaid.
func (n served) Write(_ context.Context, entry []byte) (state.Result, error) {
	if why, _ := n.refused(false); why != "" {
		return state.Result{}, wire.Refused(why)
	}
	return n.Node.Write(n.conn, entry)
}

// paced is a connection whose other side has messageTime to take each part
// of an answer, from when that part is there.
type paced struct{ net.Conn }

func (p paced) Write(b []byte) (int, error) {
	_ = p.SetWriteDeadline(time.Now().Add(messageTime))
	return p.Conn.Write(b)
}

// Unpaid says why nothing of the app is served now, or nothing. These
// clients are at a local address: what they read is still answered when the
// app is stopped (see refused), and Write refuses the rest.
func (n served) Unpaid() string {
	why, _ := n.refused(true)
	return why
}

// Redis implements wire.Store. Commands that change nothing are answered
// from the state; others are an entry of the log.
func (n served) Redis(ctx context.Context, commands [][][]byte) (reply []byte, _ uint64, err error) {
	writes := false
	if busy := n.Ask(ctx, func(m *state.Machine) { reply, writes, err = m.TryRedis(n.Now(), commands) }); busy != nil {
		return nil, 0, busy
	}
	if err != nil || !writes {
		return reply, 0, err
	}
	res, err := n.Write(ctx, state.EncodeRedis(commands))
	if errors.Is(err, chain.ErrSent) {
		return nil, 0, fmt.Errorf("the outcome of the write is not known: %w", err)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("the write failed: %w", err)
	}
	return res.Value, 0, nil
}

func (n served) SQLQuery(sql string, args []byte) (answer []byte, err error) {
	if busy := n.Ask(n.ctx, func(m *state.Machine) { answer, err = m.SQLQuery(sql, args, n.Now()) }); busy != nil {
		return nil, busy
	}
	return answer, err
}

func (n served) SQLColumns(sql string) (columns []string, reads bool, err error) {
	if busy := n.Ask(n.ctx, func(m *state.Machine) { columns, reads, err = m.SQLColumns(sql, n.Now()) }); busy != nil {
		return nil, false, busy
	}
	return columns, reads, err
}

// ServeRedis answers Redis clients on ln until ctx ends. It closes ln.
func (n *Node) ServeRedis(ctx context.Context, ln net.Listener) error {
	return serveConns(ctx, ln, "redis", redisConns, n.redis)
}

// ServePostgres answers Postgres clients on ln until ctx ends. It closes ln.
func (n *Node) ServePostgres(ctx context.Context, ln net.Listener) error {
	return serveConns(ctx, ln, "postgres", pgConns, n.postgres)
}

// serveConns hands every connection to ln to handle, at most limit at a
// time, until ctx ends. It closes ln and waits for the connections.
func serveConns(ctx context.Context, ln net.Listener, name string, limit int, handle func(context.Context, net.Conn)) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns = map[net.Conn]struct{}{}
	)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() {
		_ = ln.Close() // ends Accept below
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			_ = c.Close() // ends its read
		}
	})
	defer stop()
	defer wg.Wait()
	defer cancel() // before the wait: on an error the connections are closed, not waited for
	slots := make(chan struct{}, limit)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("%s: %w", name, err)
			}
			// Out of file handles, most likely: it passes when a connection ends.
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = c.Close() // full
			continue
		}
		mu.Lock()
		conns[c] = struct{}{}
		mu.Unlock()
		wg.Go(func() {
			defer func() {
				_ = c.Close()
				mu.Lock()
				delete(conns, c)
				mu.Unlock()
				<-slots
			}()
			if ctx.Err() == nil { // else the close may have missed this one
				handle(ctx, c)
			}
		})
	}
}

// redis answers the commands of one connection.
func (n *Node) redis(ctx context.Context, c net.Conn) {
	in, out := bufio.NewReaderSize(c, 4096), bufio.NewWriter(paced{c})
	var talk wire.Redis
	for {
		_ = c.SetReadDeadline(time.Now().Add(redisIdle))
		args, err := wire.ReadRedis(in)
		if err != nil {
			if errors.Is(err, wire.ErrRedis) {
				_, _ = out.WriteString("-ERR " + err.Error() + "\r\n")
				_ = out.Flush()
			}
			return
		}
		cmdCtx, cancel := context.WithTimeout(ctx, messageTime)
		quit := talk.Answer(cmdCtx, served{n, cmdCtx, ctx}, out, args)
		cancel()
		if in.Buffered() == 0 || quit { // answers of commands sent together go out together
			if out.Flush() != nil || quit {
				return
			}
		}
	}
}

// postgres answers the messages of one connection.
func (n *Node) postgres(ctx context.Context, c net.Conn) {
	p, out := wire.NewPostgres(), bufio.NewWriter(paced{c})
	var sent []byte
	part := make([]byte, 16<<10)
	until := time.Now().Add(30 * time.Second) // for saying what it is, all of it
	for {
		for {
			msgCtx, cancel := context.WithTimeout(ctx, messageTime)
			used, _, last := p.Answer(msgCtx, served{n, msgCtx, ctx}, out, sent) // an error of out shows at the flush
			cancel()
			if last {
				_ = out.Flush()
				return
			}
			if used == 0 {
				break
			}
			sent = sent[used:]
			if p.Greeted() {
				until = time.Now().Add(pgIdle) // for the next message, all of it
			}
		}
		if out.Flush() != nil { // answers to what was sent together go out together
			return
		}
		_ = c.SetReadDeadline(until)
		read, err := c.Read(part)
		if err != nil {
			return
		}
		sent = append(sent, part[:read]...)
	}
}
