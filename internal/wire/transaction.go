package wire

import (
	"bytes"
	"context"
	"strings"

	"github.com/sgnd/serv/internal/state"
)

// transaction is what a connection wrote since BEGIN, on a Database: a copy
// of the SQL database that nobody else sees. COMMIT puts it in place of the
// one it was made of, and fails when that has changed since, as Postgres
// does for transactions that are serializable.
type transaction struct {
	begun  bool // at the first statement that needs the database
	base   []byte
	image  []byte
	points []savepoint
}

type savepoint struct {
	name  string
	image []byte
}

// database is the database of the transaction, as it is now.
func (p *Postgres) database() (Database, bool) {
	if p.tx == nil {
		return nil, false
	}
	db, ok := p.s.(Database)
	if ok && !p.tx.begun {
		p.tx.begun = true
		p.tx.base = db.SQLImage()
		p.tx.image = p.tx.base
	}
	return db, ok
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
		if err == nil {
			p.tx.image = image
		}
		return answer, err
	}
	res, err := p.s.Write(ctx, state.EncodeSQL(sql, args))
	return res.Value, err
}

// commit puts what the transaction wrote in place.
func (p *Postgres) commit() error {
	if p.failed || !p.tx.begun || bytes.Equal(p.tx.base, p.tx.image) {
		return nil
	}
	db, ok := p.database()
	if !ok || !bytes.Equal(db.SQLImage(), p.tx.base) {
		return pgErr("40001", "another connection wrote to the database since this transaction began: try it again")
	}
	db.SetSQLImage(p.tx.image)
	return nil
}

// savepoint carries out SAVEPOINT, RELEASE and ROLLBACK TO.
func (p *Postgres) savepoint(word, sql string) (pgResult, error) {
	if p.tx == nil {
		if _, whole := p.s.(Database); whole {
			return pgResult{}, pgErr("25P01", "%s can only be used after BEGIN", word)
		}
		return pgResult{}, pgErr("0A000", "%s", pgNoTx)
	}
	words := strings.Fields(strings.TrimRight(lead(sql), "; \t\r\n"))[1:]
	if word == "ROLLBACK" {
		for len(words) > 0 && !strings.EqualFold(words[0], "TO") { // ROLLBACK WORK TO
			words = words[1:]
		}
		words = words[min(1, len(words)):]
	}
	if len(words) == 2 && word != "SAVEPOINT" && strings.EqualFold(words[0], "SAVEPOINT") {
		words = words[1:]
	}
	if len(words) != 1 {
		return pgResult{}, pgErr("42601", "%s names one savepoint", word)
	}
	name := pgName(words[0])
	p.database()
	tx := p.tx
	if word == "SAVEPOINT" {
		if len(tx.points) >= pgMaxNamed {
			return pgResult{}, pgErr("53000", "at most %d savepoints in one transaction", pgMaxNamed)
		}
		tx.points = append(tx.points, savepoint{name, tx.image})
		return pgResult{tag: word}, nil
	}
	for i := len(tx.points) - 1; i >= 0; i-- {
		if tx.points[i].name != name {
			continue
		}
		if word == "RELEASE" {
			tx.points = tx.points[:i:i]
		} else { // the savepoint stays
			tx.image, tx.points, p.failed = tx.points[i].image, tx.points[:i+1:i+1], false
		}
		return pgResult{tag: word}, nil
	}
	return pgResult{}, pgErr("3B001", "savepoint %q does not exist", name)
}

// pgName is a name as it stands in SQL: in small letters unless it is quoted.
func pgName(word string) string {
	if quoted, ok := strings.CutPrefix(word, `"`); ok {
		return strings.ReplaceAll(strings.TrimSuffix(quoted, `"`), `""`, `"`)
	}
	return strings.ToLower(word)
}
