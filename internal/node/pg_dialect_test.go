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
		{`CREATE EXTENSION IF NOT EXISTS "uuid-ossp"`, "N(WARNING 0A000 serv has no extensions; nothing was done) C(CREATE EXTENSION) Z(I)"},
		{`TRUNCATE TABLE "users" RESTART IDENTITY CASCADE`, "C(DELETE 1) Z(I)"},
		{`DROP TABLE IF EXISTS "users" CASCADE`, "C(DROP TABLE) Z(I)"},
		{`SELECT '{1}'::int[]`, "E(ERROR 0A000 serv has no arrays) Z(I)"},
		// Casts give what Postgres gives, or the error it gives.
		{`SELECT 'yes'::bool, '0'::bool, 2.5::int, -1.5::int, '1 '::int, '2025-01-02T03:04:05Z'::date, 'abcdef'::varchar(3), 12.345::numeric(10,2), 5/2::numeric, '\x4142'::bytea`,
			"T(bool:20,bool:20,int4:20,?column?:20,int4:20,date:25,varchar:25,numeric:701,?column?:701,bytea:25) D(1,0,2,-2,1,2025-01-02,abc,12.35,2.5,\\x4142) C(SELECT 1) Z(I)"},
		{`SELECT 'abc'::int`, `E(ERROR 22P02 invalid input for type int4: "abc") Z(I)`},
		{`SELECT 'soon'::timestamptz`, `E(ERROR 22P02 invalid input for type timestamptz: "soon") Z(I)`},
		{`SELECT CASE WHEN true THEN 5 END::text AS a, count(*) FILTER (WHERE 1=1)::int AS b, EXISTS(SELECT 1)::int AS c`, "T(a:25,b:20,c:20) D(5,1,1) C(SELECT 1) Z(I)"},
		{`SELECT 'Abc' LIKE 'a%' AS a, 'Abc' ILIKE 'a%' AS b, 'a_c' LIKE 'a\_c' AS c, 'abc' LIKE 'a\_c' AS d, 'abc' NOT LIKE '%b_' AS e`, "T(a:20,b:20,c:20,d:20,e:20) D(0,1,1,0,0) C(SELECT 1) Z(I)"},
		// Values beside a column are read as its kind.
		{`CREATE TYPE "Role" AS ENUM ('a')`, "N(WARNING 0A000 serv has no types of one's own: a column of one holds any text; nothing was done) C(CREATE TYPE) Z(I)"},
		{`CREATE TABLE v (id SERIAL PRIMARY KEY, at TIMESTAMPTZ, day DATE DEFAULT CURRENT_DATE, ok BOOLEAN DEFAULT 'f', n NUMERIC(6,2), j JSONB, name VARCHAR(5), r "Role" DEFAULT 'a'::"Role")`, "C(CREATE TABLE) Z(I)"},
		{`INSERT INTO v (at, day, ok, n, j, name) VALUES ('2025-01-02T10:00+07', '2025-01-02', 't', 5, '1.0', 'ab'), ('2025-01-03 00:00:00Z', '2025-01-03', 'no', 2.345, '"x"', 'cd')`, "C(INSERT 0 2) Z(I)"},
		{`SELECT id, at, ok, n / 2 AS half, j FROM v WHERE at >= '2025-01-02' AND '2025-01-02 10:00:00+07' >= at AND ok = 't'`, "T(id:23,at:1184,ok:16,half:701,j:3802) D(1,2025-01-02 03:00:00+00,t,2.5,1.0) C(SELECT 1) Z(I)"},
		{`SELECT id FROM v WHERE at BETWEEN '2025-01-02T03:00Z' AND '2025-01-02T05:00Z' OR day IN ('2025-01-03T00:00')`, "T(id:23) D(1) D(2) C(SELECT 2) Z(I)"},
		{`SELECT n FROM v WHERE id = 2`, "T(n:1700) D(2.35) C(SELECT 1) Z(I)"},
		{`SELECT at + interval '1 month -1 day' AS a, date_trunc('month', at) AS b, extract(dow FROM at) AS c, '2025-01-31'::timestamp + '1 month'::interval AS d FROM v WHERE id = 1`, "T(a:25,b:25,c:20,d:25) D(2025-02-01 03:00:00+00,2025-01-01 00:00:00+00,4,2025-02-28 00:00:00) C(SELECT 1) Z(I)"},
		{`SELECT count(*) AS n FROM v WHERE at < now() - interval '7 days' AND at < CURRENT_TIMESTAMP`, "T(n:20) D(2) C(SELECT 1) Z(I)"},
		{`SELECT at - '2025-01-01' FROM v`, "E(ERROR 0A000 serv counts with a time only as time + interval '..' and date_trunc, extract or a cast; at is a time) Z(I)"},
		{`INSERT INTO v (name) VALUES ('toolong')`, "E(ERROR 22001 value too long for type character varying(5)) Z(I)"},
		{`INSERT INTO v (at) VALUES ('never')`, `E(ERROR 22P02 invalid input for type timestamptz: "never") Z(I)`},
		{`DELETE FROM v WHERE id = 2`, "C(DELETE 1) Z(I)"},
		{`INSERT INTO v (name) VALUES (E'\x41\u00e9') RETURNING id, name, ok, r`, "T(id:23,name:25,ok:16,r:25) D(3,Aé,f,a) C(INSERT 0 1) Z(I)"},
		{`SELECT s.x FROM (SELECT count(*) AS x FROM v) s WHERE s.x > '1'`, "T(x:25) C(SELECT 0) Z(I)"},
		{`SELECT now() > '2001-01-01'::date, date_trunc('year', '2025-05-05'::date), DISTINCT_, 1 one, 'a'::text t FROM (SELECT 3 AS DISTINCT_)`, "T(?column?:20,date_trunc:25,DISTINCT_:20,one:20,t:25) D(1,2025-01-01 00:00:00+00,3,1,a) C(SELECT 1) Z(I)"},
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
