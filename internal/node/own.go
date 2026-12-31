package node

import (
	"bufio"
	"context"
	"net"
	"time"

	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// AskDatabase implements wire.OwnStore.
func (n served) AskDatabase(container string, said []byte) (answer []byte, err error) {
	if busy := n.Ask(n.ctx, func(m *state.Machine) { answer, err = m.AskDatabase(container, said, n.Now()) }); busy != nil {
		return nil, busy
	}
	return answer, err
}

// ServeDatabase answers Postgres clients of the database the app brought
// itself on ln, until ctx ends. container is where that one is; it can be
// empty when the app has one only. It closes ln.
func (n *Node) ServeDatabase(ctx context.Context, ln net.Listener, container string) error {
	return serveConns(ctx, ln, "database", pgConns, func(ctx context.Context, c net.Conn) { n.database(ctx, c, container) })
}

// database answers the messages of one connection.
func (n *Node) database(ctx context.Context, c net.Conn, container string) {
	o, out := wire.NewOwn(container), bufio.NewWriter(paced{c})
	var sent []byte
	part := make([]byte, 16<<10)
	until := time.Now().Add(30 * time.Second) // for saying what it is, all of it
	for {
		msgCtx, cancel := context.WithTimeout(ctx, messageTime)
		used, last := o.Answer(msgCtx, served{n, msgCtx, ctx}, out, sent)
		cancel()
		sent = sent[used:]
		if last {
			_ = out.Flush()
			return
		}
		if used > 0 {
			if o.Greeted() {
				until = time.Now().Add(pgIdle) // for the next message, all of it
			}
			continue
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
