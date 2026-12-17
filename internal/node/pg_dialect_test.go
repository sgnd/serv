package node

import "testing"

// What tools for Postgres write and expect back.
func TestPostgresDialect(t *testing.T) {
	_, addr := pgServer(t)
	p := pgDial(t, addr)
	for _, c := range []struct{ sql, want string }{
		{`CREATE TABLE IF NOT EXISTS "public"."users" (
			"id" BIGSERIAL PRIMARY KEY, "email" VARCHAR(200) NOT NULL UNIQUE, "active" BOOLEAN NOT NULL DEFAULT true, "balance" NUMERIC(10,2) DEFAULT 0,
			"born" DATE, "at" TIMESTAMP WITH TIME ZONE DEFAULT now(), "extra" JSONB DEFAULT '{}'::jsonb)`, "C(CREATE TABLE) Z(I)"},
		{`INSERT INTO "users" ("email", "active", "balance", "born", "at") VALUES ('Ana@x', false, 12.50, '2001-02-03', '2025-01-02T03:04:05.5+07:00') RETURNING "users"."id"`, "T(id:23) D(1) C(INSERT 0 1) Z(I)"},
		{`SELECT "id", "active", "balance", "born", "at", "extra" FROM "public"."users" WHERE "email" ILIKE 'ana%' FOR UPDATE`,
			"T(id:23,active:16,balance:1700,born:1082,at:1184,extra:3802) D(1,f,12.5,2001-02-03,2025-01-01 20:04:05.5+00,{}) C(SELECT 1) Z(I)"},
		{`SELECT count(*)::int AS n, 'x'::text AS x, now() > '2001-01-01'::timestamptz AS late FROM users`, "T(n:20,x:25,late:20) D(1,x,1) C(SELECT 1) Z(I)"},
		{`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`, "T(table_name:25) D(users) C(SELECT 1) Z(I)"},
		{`SELECT column_name, is_nullable FROM information_schema.columns c WHERE c.table_name = 'users' AND ordinal_position < 4`, "T(column_name:25,is_nullable:25) D(id,NO) D(email,NO) D(active,NO) C(SELECT 3) Z(I)"},
		{`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`, "N(WARNING 0A000 serv has no extensions, and one schema; nothing was done) C(CREATE EXTENSION) Z(I)"},
		{`TRUNCATE TABLE "users" RESTART IDENTITY CASCADE`, "C(DELETE 1) Z(I)"},
		{`DROP TABLE IF EXISTS "users" CASCADE`, "C(DROP TABLE) Z(I)"},
		{`SELECT '{1}'::int[]`, "E(ERROR 0A000 serv has no arrays) Z(I)"},
	} {
		if got := p.query(c.sql); got != c.want {
			t.Errorf("%q:\n got %s\nwant %s", c.sql, got, c.want)
		}
	}
	// A client that names no kinds is told those of the columns, and what it
	// sends is kept as the column should hold it.
	p.query("CREATE TABLE e (id SERIAL PRIMARY KEY, ok BOOLEAN, at TIMESTAMPTZ, u UUID, n NUMERIC, raw BYTEA)")
	p.send('P', z("w"), z("INSERT INTO e (ok, at, u, n, raw) VALUES ($1, $2, $3, $4, $5)"), u16(0))
	p.send('D', []byte{'S'}, z("w"))
	p.send('B', z(""), z("w"), u16(5), u16(0), u16(0), u16(0), u16(0), u16(1), u16(5), val("t"), val("2025-01-02T03:04:05+07:00"), val("00112233-4455-6677-8899-aabbccddeeff"), val("-12345.678"), val("\x00\xff"), u16(0))
	p.send('E', z(""), u32(0))
	p.send('P', z("r"), z("SELECT ok, at, u, n, raw FROM e WHERE ok AND at < $1 LIMIT $2"), u16(0))
	p.send('D', []byte{'S'}, z("r"))
	p.send('B', z(""), z("r"), u16(0), u16(2), val("2025-01-02"), val("5"), u16(1), u16(1))
	p.send('E', z(""), u32(0))
	p.send('S')
	want := "1 t(16,1184,2950,1700,17) n 2 C(INSERT 0 1) 1 t(1184,20) T(ok:16,at:1184,u:2950,n:1700,raw:17) 2 D(\x01,\x00\x02\xcd\xa9\x50\xf7\xb7\x40,\x00\x11\x22\x33\x44\x55\x66\x77\x88\x99\xaa\xbb\xcc\xdd\xee\xff,\x00\x03\x00\x01\x40\x00\x00\x03\x00\x01\x09\x29\x1a\x7c,\x00\xff) C(SELECT 1) Z(I)"
	if got := p.until('Z'); got != want {
		t.Errorf("kinds that were not named:\n got %q\nwant %q", got, want)
	}
}
