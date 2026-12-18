package wire

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/state"
)

// transaction is what a connection wrote since BEGIN, on a Database: a copy
// of the SQL database that nobody else sees. COMMIT puts it in place of the
// one it was made of, and fails when that has changed since, as Postgres
// does for transactions that are serializable.
type transaction struct {
	begun   bool     // at the first statement that needs the database
	image   []byte   // as it is in the transaction
	base    [32]byte // the hash of what it was made of, once it is another
	changes int      // how often it became another
	points  []savepoint
}

type savepoint struct {
	name    string
	image   []byte
	changes int // images with the same number are one
}

// maxHeld is the most bytes the copies of one transaction take.
const maxHeld = 96 << 20

// together ends the transaction that serv began by itself: the statements
// of one message, or those up to a Sync, are kept together when all went
// well and else not at all, as Postgres does.
func (p *Postgres) together(well bool) (kept bool) {
	if !p.alone {
		return true
	}
	var err error
	if well {
		err = p.commit()
	}
	p.tx, p.alone = nil, false
	if err != nil {
		p.fail(err, "ERROR")
	}
	return err == nil
}

// database is the database of the transaction, as it is now.
func (p *Postgres) database() (Database, bool) {
	db, ok := p.s.(Database)
	if !ok {
		return nil, false
	}
	if p.tx == nil {
		p.tx, p.alone = &transaction{}, true
	}
	if !p.tx.begun {
		p.tx.begun = true
		p.tx.image = db.SQLImage()
	}
	return db, true
}

func (p *Postgres) query(sql string, args []byte) ([]byte, error) {
	if db, ok := p.database(); ok {
		return db.SQLQueryOn(p.tx.image, sql, args)
	}
	return p.s.SQLQuery(sql, args)
}

func (p *Postgres) named(sql string) ([]string, bool, error) {
	if db, ok := p.database(); ok {
		return db.SQLColumnsOn(p.tx.image, sql)
	}
	return p.s.SQLColumns(sql)
}

func (p *Postgres) exec(ctx context.Context, sql string, args []byte) ([]byte, error) {
	if db, ok := p.database(); ok {
		image, answer, err := db.SQLExecOn(p.tx.image, sql, args)
		if err == nil && !bytes.Equal(image, p.tx.image) {
			if p.tx.changes == 0 {
				p.tx.base = p.sum(p.tx.image)
			}
			p.tx.image = image
			p.tx.changes++
		}
		return answer, err
	}
	res, err := p.s.Write(ctx, state.EncodeSQL(sql, args))
	return res.Value, err
}

// commit puts what the transaction wrote in place.
func (p *Postgres) commit() error {
	if p.failed || p.tx.changes == 0 {
		return nil
	}
	db, ok := p.database()
	if !ok || p.sum(db.SQLImage()) != p.tx.base {
		return pgErr("40001", "another connection wrote to the database since this transaction began: try it again")
	}
	db.SetSQLImage(p.tx.image)
	return nil
}

// held is how many bytes the copies of the transaction take.
func (t *transaction) held() uint64 {
	n := uint64(len(t.image))
	last := t.changes
	for _, point := range slices.Backward(t.points) {
		n += uint64(len(point.name))
		if point.changes != last {
			n += uint64(len(point.image))
			last = point.changes
		}
	}
	return n
}

func (p *Postgres) sum(image []byte) [32]byte {
	p.work += uint64(len(image)) / 8
	return sha256.Sum256(image)
}

// transact carries out the statements about transactions. Only the forms
// that mean here what they mean in Postgres are taken.
func (p *Postgres) transact(sql string) (pgResult, error) {
	words, err := pgWords(sql)
	if err != nil {
		return pgResult{}, err
	}
	is := func(i int, word ...string) bool {
		return i < len(words) && slices.Contains(word, strings.ToUpper(words[i]))
	}
	wrong := pgErr("42601", "%s is written in a way that is not understood", strings.ToUpper(words[0]))
	rest := 1
	if is(0, "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT") && is(1, "WORK", "TRANSACTION") {
		rest = 2
	}
	switch {
	case is(0, "BEGIN", "START"):
		if is(0, "START") && !is(1, "TRANSACTION") {
			return pgResult{}, wrong
		}
		for i := rest; i < len(words); i++ { // every transaction is of the strictest kind
			if !is(i, "ISOLATION", "LEVEL", "SERIALIZABLE", "REPEATABLE", "READ", "COMMITTED", "UNCOMMITTED", "WRITE", "ONLY", "NOT", "DEFERRABLE") {
				return pgResult{}, wrong
			}
		}
		return p.begin(), nil
	case is(0, "SAVEPOINT") && len(words) == 2:
		return p.savepoint("SAVEPOINT", words[1])
	case is(0, "RELEASE") && (len(words) == 2 || len(words) == 3 && is(1, "SAVEPOINT")):
		return p.savepoint("RELEASE", words[len(words)-1])
	case is(0, "SAVEPOINT", "RELEASE"):
		return pgResult{}, wrong
	case is(0, "ROLLBACK") && is(rest, "TO") && (len(words) == rest+2 || len(words) == rest+3 && is(rest+1, "SAVEPOINT")):
		return p.savepoint("ROLLBACK", words[len(words)-1])
	case is(rest, "AND") && is(rest+1, "NO") && is(rest+2, "CHAIN"):
		rest += 3
	case is(rest, "AND", "PREPARED"):
		return pgResult{}, pgErr("0A000", "serv has no %s %s", strings.ToUpper(words[0]), strings.ToUpper(strings.Join(words[rest:], " ")))
	}
	if len(words) != rest {
		return pgResult{}, wrong
	}
	if is(0, "COMMIT", "END") {
		return p.end()
	}
	res := pgResult{tag: "ROLLBACK", notice: p.kept()}
	p.over()
	return res, nil
}

func (p *Postgres) begin() pgResult {
	_, whole := p.s.(Database)
	if !p.inTx {
		p.inTx, p.wrote = true, 0
		if whole && p.tx == nil {
			p.tx = &transaction{}
		}
		p.alone = false // what stood before BEGIN in the same message is a part of it
	}
	if whole {
		return pgResult{tag: "BEGIN"}
	}
	return pgResult{tag: "BEGIN", notice: pgNoTx}
}

// end is COMMIT.
func (p *Postgres) end() (pgResult, error) {
	res := pgResult{tag: "COMMIT"}
	if p.failed {
		res = pgResult{tag: "ROLLBACK", notice: p.kept()}
	}
	var err error
	if p.tx != nil {
		err = p.commit()
	}
	p.over()
	return res, err
}

func (p *Postgres) over() {
	p.inTx, p.wrote, p.failed, p.tx, p.alone = false, 0, false, nil, false
}

// savepoint carries out SAVEPOINT, RELEASE and ROLLBACK TO.
func (p *Postgres) savepoint(word, name string) (pgResult, error) {
	if _, whole := p.s.(Database); !whole {
		return pgResult{}, pgErr("0A000", "%s", pgNoTx)
	}
	if !p.inTx {
		return pgResult{}, pgErr("25P01", "%s can only be used after BEGIN", word)
	}
	name = strings.Clone(pgName(name)) // without the text it is a part of
	p.database()
	tx := p.tx
	p.work += 100 * uint64(len(tx.points)+1)
	if word == "SAVEPOINT" {
		if len(tx.points) >= pgMaxNamed {
			return pgResult{}, pgErr("53000", "at most %d savepoints in one transaction", pgMaxNamed)
		}
		if tx.held()+uint64(len(tx.image)) > maxHeld {
			return pgResult{}, pgErr("53200", "the savepoints of one transaction hold at most %d MiB", maxHeld>>20)
		}
		tx.points = append(tx.points[:len(tx.points):len(tx.points)], savepoint{name, tx.image, tx.changes})
		return pgResult{tag: word}, nil
	}
	for i := len(tx.points) - 1; i >= 0; i-- {
		if tx.points[i].name != name {
			continue
		}
		if word == "RELEASE" {
			tx.points = tx.points[:i:i]
		} else { // the savepoint stays
			tx.image, tx.changes = tx.points[i].image, tx.points[i].changes
			tx.points, p.failed = tx.points[:i+1:i+1], false
		}
		return pgResult{tag: word}, nil
	}
	return pgResult{}, pgErr("3B001", "savepoint %q does not exist", name)
}

// pgWords are the words of a short statement, without its comments and the
// ";" at its end. A quoted name is one word, with its quotes.
func pgWords(sql string) ([]string, error) {
	var words []string
	for {
		sql = strings.TrimLeft(lead(sql), ";,")
		sql = lead(sql)
		if sql == "" {
			return words, nil
		}
		n := 0
		if sql[0] == '"' {
			for n = 1; n < len(sql); n++ {
				if sql[n] == '"' {
					if n+1 == len(sql) || sql[n+1] != '"' {
						break
					}
					n++
				}
			}
			n++
		} else {
			for n < len(sql) && identifier(sql[n]) {
				n++
			}
		}
		if n == 0 || n > len(sql) || len(words) >= 16 {
			return nil, pgErr("42601", "a statement about transactions that is not understood")
		}
		words = append(words, sql[:n])
		sql = sql[n:]
	}
}

// pgName is a name as it stands in SQL: in small letters unless it is quoted.
func pgName(word string) string {
	if quoted, ok := strings.CutPrefix(word, `"`); ok {
		return strings.ReplaceAll(strings.TrimSuffix(quoted, `"`), `""`, `"`)
	}
	return strings.ToLower(word)
}
