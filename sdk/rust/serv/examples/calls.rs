//! Calls tries every call of the crate once. scripts/rust.sh deploys it and
//! compares each line it answers with what the call has to give.
//!
//! ```text
//! POST /write   uses each service and says what it gave
//! GET  /read    says what is there in a later request
//! GET  /echo    says how the request was read
//! GET  /split   tries to send a header that holds a line end
//! GET  /step    says what the migration step left
//! ```
//!
//! The migration step gives an error when a value is stored under "fail".

use serv::{Arg, Request, Response};

serv::app!(handle);
serv::migrate!(step);

fn step() -> Result<(), String> {
    let runs = serv::get("step").unwrap_or_default().len() / 41 + 1;
    serv::set("step", format!("{}\n", hex(&serv::sender())).repeat(runs));
    match serv::get("fail") {
        Some(reason) => Err(show(Some(reason))),
        None => Ok(()),
    }
}

fn handle(r: Request) -> Response {
    match (r.method.as_str(), r.path.as_str()) {
        ("POST", "/write") => Response::text(200, write(&r.body)),
        ("GET", "/read") => Response::text(200, read()),
        ("GET", "/echo") => {
            Response::text(201, format!("{} {:?}\n", r.query, r.headers.get("accept")))
                .header("X-One", " 1 ")
                .header("x-two", "2")
        }
        ("GET", "/split") => Response::text(200, "").header("x-one", "1\nset-cookie: a=b"),
        ("GET", "/step") => Response::text(200, show(serv::get("step"))),
        _ => Response::text(404, "not found\n"),
    }
}

fn write(body: &[u8]) -> String {
    let long = vec![b'x'; 3000]; // more than the first buffer of the crate holds
    let mut out = format!("body {}\n", show(Some(body.to_vec())));

    out += &format!("get none {}\n", show(serv::get("value")));
    serv::set("value", "one");
    serv::set("long", &long);
    serv::set("gone", "x");
    serv::del("gone");
    serv::set([0xffu8, 0xfe], "bytes"); // a key need not be UTF-8
    out += &format!("get {}\n", show(serv::get("value")));
    out += &format!("get long {}\n", serv::get("long") == Some(long.clone()));
    out += &format!("get gone {}\n", show(serv::get("gone")));
    out += &format!("get bytes {}\n", show(serv::get([0xffu8, 0xfe])));

    // 300 keys of 28 bytes: more than one part of a list holds.
    for i in 0..300 {
        serv::set(format!("list/a-name-of-some-size/{i:03}"), "");
    }
    let all: Vec<_> = serv::keys("list/", "").collect();
    let in_order = (0..300).map(|i| format!("list/a-name-of-some-size/{i:03}").into_bytes());
    out += &format!("keys {} {}\n", all.len(), all.iter().cloned().eq(in_order));
    for key in serv::keys("list/", "list/a-name-of-some-size/297") {
        out += &format!("key {}\n", show(Some(key)));
    }
    out += &format!("keys none {}\n", serv::keys("nothing/", "").count());

    out += &format!("cache none {}\n", show(serv::cache_get("value")));
    serv::cache_set("value", "cached", 3600);
    out += &format!("cache {}\n", show(serv::cache_get("value")));

    serv::queue_push("jobs", "first");
    serv::queue_push("jobs", &long);
    serv::queue_push("jobs", "third");
    out += &format!("queue {}\n", show(serv::queue_pop("jobs")));
    out += &format!("queue long {}\n", serv::queue_pop("jobs") == Some(long));
    out += &format!("queue none {}\n", show(serv::queue_pop("nothing")));

    let sum = serv::blob_put("file content");
    out += &format!("blob {} {}\n", hex(&sum), show(serv::blob_get(&sum)));
    out += &format!("blob none {}\n", show(serv::blob_get(&[0; 32])));

    out += &sql(serv::exec("CREATE TABLE t (i, f, s, n, b)", &[]).map(|_| b"created".to_vec()));
    let text = "say \"hi\" \\ \n\u{1} é";
    let args: [Arg; 5] = [
        7i64.into(),
        1.5f64.into(),
        text.into(),
        None::<i64>.into(),
        true.into(),
    ];
    out += &sql(serv::exec("INSERT INTO t VALUES (?, ?, ?, ?, ?)", &args));
    out += &sql(serv::query("SELECT * FROM t WHERE i = ?", &[7i64.into()]));
    out += &sql(serv::query("SELECT ?", &[f64::NAN.into()]));
    out += &sql(serv::query("SELECT * FROM nowhere", &[]));

    out += &format!("sender {}\n", hex(&serv::sender()));
    out += &format!("now {}\n", serv::now());
    out
}

fn read() -> String {
    let mut out = format!("get {}\n", show(serv::get("value")));
    out += &format!("cache {}\n", show(serv::cache_get("value")));
    out += &format!("queue {}\n", show(serv::queue_pop("jobs")));
    out += &sql(serv::query("SELECT s FROM t", &[]));
    out += &format!("sender {}\n", hex(&serv::sender()));
    out
}

fn show(value: Option<Vec<u8>>) -> String {
    value.map_or("-".to_owned(), |v| String::from_utf8_lossy(&v).into_owned())
}

fn sql(answer: Result<Vec<u8>, serv::SqlError>) -> String {
    match answer {
        Ok(json) => format!("sql {}\n", String::from_utf8_lossy(&json)),
        Err(err) => format!("sql failed: {err}\n"),
    }
}

fn hex(bytes: &[u8]) -> String {
    bytes.iter().map(|b| format!("{b:02x}")).collect()
}
