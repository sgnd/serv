package wire

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
)

// What a connection remembers is part of the machine of an app when the
// client is the app's own program: it is copied and hashed with it.

// Clone is a connection that goes on from here on its own. Arguments and
// rows are never changed once they are there.
func (p *Postgres) Clone() *Postgres {
	c := *p
	copies := map[*pgStatement]*pgStatement{}
	statement := func(st *pgStatement) *pgStatement {
		if copies[st] == nil {
			copied := *st
			copies[st] = &copied
		}
		return copies[st]
	}
	c.stmts = make(map[string]*pgStatement, len(p.stmts))
	for name, st := range p.stmts {
		c.stmts[name] = statement(st)
	}
	c.portals = make(map[string]*pgPortal, len(p.portals))
	c.waiting = nil
	for name, po := range p.portals {
		copied := *po
		copied.stmt = statement(po.stmt)
		c.portals[name] = &copied
		if po == p.waiting {
			c.waiting = &copied
		}
	}
	if p.waiting != nil && c.waiting == nil { // its name was given to another since
		copied := *p.waiting
		copied.stmt = statement(copied.stmt)
		c.waiting = &copied
	}
	if p.tx != nil {
		tx := *p.tx
		tx.points = slices.Clone(tx.points)
		c.tx = &tx
	}
	return &c
}

// Size is about how many bytes the connection holds.
func (p *Postgres) Size() uint64 { return p.size }

func (p *Postgres) measure() uint64 {
	const each = 128
	n := uint64(each)
	for name, st := range p.stmts {
		n += each + uint64(len(name)+len(st.sql)+4*(len(st.types)+len(st.kept)+len(st.told)))
	}
	for name, po := range p.portals {
		n += each + uint64(len(name)+len(po.stmt.sql)+len(po.sql)+2*len(po.formats)) + po.res.size
		for _, a := range po.args {
			n += 32
			if s, ok := a.(string); ok {
				n += uint64(len(s))
			}
		}
		for _, name := range po.res.columns {
			n += 16 + uint64(len(name))
		}
	}
	if p.tx != nil {
		n += p.tx.held()
	}
	return n
}

// Hash is a hash of all the connection remembers.
func (p *Postgres) Hash() [32]byte {
	var b []byte
	num := func(values ...int) {
		for _, v := range values {
			b = binary.BigEndian.AppendUint64(b, uint64(v))
		}
	}
	flag := func(values ...bool) {
		for _, v := range values {
			num(int(b2u(v)))
		}
	}
	text := func(values ...string) {
		num(len(values))
		for _, v := range values {
			num(len(v))
			b = append(b, v...)
		}
	}
	value := func(v any) {
		switch v := v.(type) {
		case nil:
			num(0)
		case bool:
			num(1)
			flag(v)
		case json.Number:
			num(2)
			text(v.String())
		case string:
			num(3)
			text(v)
		default:
			num(4)
			text(fmt.Sprint(v))
		}
	}
	statement := func(st *pgStatement) {
		text(st.sql)
		num(st.params)
		for _, kinds := range [][]uint32{st.types, st.kept, st.told} {
			num(len(kinds))
			for _, t := range kinds {
				num(int(t))
			}
		}
	}
	result := func(r pgResult) {
		text(r.columns...)
		num(len(r.types))
		for _, t := range r.types {
			num(int(t))
		}
		num(len(r.rows))
		for _, row := range r.rows {
			num(len(row))
			for _, v := range row {
				value(v)
			}
		}
		text(r.tag, r.notice)
		flag(r.isRows)
	}
	portal := func(po *pgPortal) {
		statement(po.stmt)
		text(po.sql)
		num(len(po.args))
		for _, a := range po.args {
			value(a)
		}
		flag(po.ran, po.typed)
		result(po.res)
		num(po.sent, len(po.formats))
		for _, f := range po.formats {
			num(int(f))
		}
	}
	flag(p.greeted, p.skip, p.inTx, p.failed, p.waiting != nil, p.tx != nil, p.alone)
	num(p.wrote, len(p.stmts))
	for _, name := range slices.Sorted(maps.Keys(p.stmts)) {
		text(name)
		statement(p.stmts[name])
	}
	num(len(p.portals))
	for _, name := range slices.Sorted(maps.Keys(p.portals)) {
		text(name)
		portal(p.portals[name])
		flag(p.portals[name] == p.waiting)
	}
	if p.waiting != nil {
		portal(p.waiting)
		result(p.columnsOf)
	}
	if p.tx != nil {
		flag(p.tx.begun)
		num(p.tx.changes)
		b = append(b, p.tx.base[:]...)
		images := [][]byte{p.tx.image}
		for _, point := range p.tx.points {
			text(point.name)
			num(point.changes)
			images = append(images, point.image)
		}
		for _, image := range images {
			sum := sha256.Sum256(image)
			b = append(b, sum[:]...)
		}
	}
	return sha256.Sum256(b)
}
