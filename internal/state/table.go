package state

import (
	"hash/maphash"
	"iter"
	"strings"
)

// table is a map of a machine: see flat. A copy of it is a picture that stays
// as it is, and is made at once however much there is: what changes the
// table makes new nodes and leaves the old ones alone. So a question is
// answered from a picture while the next entries are applied.
//
// It is a binary tree by key that is also a heap by a number drawn from the
// key, which keeps it shallow. The numbers differ from computer to computer,
// so nobody can choose keys that make it deep, and nothing that counts
// depends on them: the order of the keys does not.
type table struct {
	root *node
	len  int
}

type node struct {
	key         string
	value       []byte
	rank        uint64
	left, right *node
}

var rankSeed = maphash.MakeSeed()

func (t table) get(key string) ([]byte, bool) {
	for n := t.root; n != nil; {
		switch c := strings.Compare(key, n.key); {
		case c < 0:
			n = n.left
		case c > 0:
			n = n.right
		default:
			return n.value, true
		}
	}
	return nil, false
}

// at is the value of key, nil when there is none.
func (t table) at(key string) []byte {
	v, _ := t.get(key)
	return v
}

// set keeps value itself: nobody may change it afterwards.
func (t *table) set(key string, value []byte) {
	if _, ok := t.get(key); !ok {
		t.len++
	}
	t.root = t.root.with(key, value, maphash.String(rankSeed, key))
}

func (t *table) del(key string) {
	if _, ok := t.get(key); ok {
		t.len--
		t.root = t.root.without(key)
	}
}

// with is the tree with one value more, or another value.
func (n *node) with(key string, value []byte, rank uint64) *node {
	if n == nil {
		return &node{key: key, value: value, rank: rank}
	}
	c := *n
	switch o := strings.Compare(key, n.key); {
	case o < 0:
		c.left = n.left.with(key, value, rank)
		if l := c.left; l.rank > c.rank { // l is new: it may be changed
			c.left, l.right = l.right, &c
			return l
		}
	case o > 0:
		c.right = n.right.with(key, value, rank)
		if r := c.right; r.rank > c.rank {
			c.right, r.left = r.left, &c
			return r
		}
	default:
		c.value = value
	}
	return &c
}

// without is the tree without key, which is in it.
func (n *node) without(key string) *node {
	o := strings.Compare(key, n.key)
	if o == 0 {
		return join(n.left, n.right)
	}
	c := *n
	if o < 0 {
		c.left = n.left.without(key)
	} else {
		c.right = n.right.without(key)
	}
	return &c
}

// join makes one tree of two; the keys of a come before those of b.
func join(a, b *node) *node {
	switch {
	case a == nil:
		return b
	case b == nil:
		return a
	case a.rank > b.rank:
		c := *a
		c.right = join(a.right, b)
		return &c
	}
	c := *b
	c.left = join(a, b.left)
	return &c
}

// cut takes out the keys from start on and before end, which are this many. It
// looks at no more nodes than a few values take, however many go.
func (t *table) cut(start, end string, many int) {
	before, rest := t.root.split(start)
	_, after := rest.split(end)
	t.root, t.len = join(before, after), t.len-many
}

// split makes two trees of one: the keys before key, and the others.
func (n *node) split(key string) (before, others *node) {
	if n == nil {
		return nil, nil
	}
	c := *n
	if n.key < key {
		c.right, others = n.right.split(key)
		return &c, others
	}
	before, c.left = n.left.split(key)
	return before, &c
}

// from gives the keys that begin with prefix and their values, in order.
func (t table) from(prefix string) iter.Seq2[string, []byte] {
	return func(yield func(string, []byte) bool) {
		for k, v := range t.since(prefix) {
			if !strings.HasPrefix(k, prefix) || !yield(k, v) {
				return
			}
		}
	}
}

// since gives the keys that are not before start and their values, in order.
func (t table) since(start string) iter.Seq2[string, []byte] {
	return func(yield func(string, []byte) bool) { t.root.since(start, yield) }
}

func (n *node) since(start string, yield func(string, []byte) bool) bool {
	if n == nil {
		return true
	}
	if n.key >= start && (!n.left.since(start, yield) || !yield(n.key, n.value)) {
		return false
	}
	return n.right.since(start, yield)
}
