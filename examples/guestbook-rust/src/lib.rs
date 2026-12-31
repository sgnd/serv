//! Guestbook is a small app for serv: visitors sign it, anyone can read it. It
//! does what examples/guestbook does, in Rust. Its whole state lives in the
//! key-value service, so it lives on the chain. The page that shows it is the
//! static site in the folder site.
//!
//! ```text
//! POST /sign    the body is the message; answers with its number
//! GET  /list    every message, one per line
//! GET  /count   the number of messages
//! ```

use serv::{Request, Response};

serv::app!(handle);

fn handle(r: Request) -> Response {
    match (r.method.as_str(), r.path.as_str()) {
        ("POST", "/sign") => sign(&r.body),
        ("GET", "/list") => {
            let mut out = Vec::new();
            for line in (1..=count()).filter_map(|i| serv::get(format!("msg/{i}"))) {
                out.extend(line);
                out.push(b'\n');
            }
            Response::text(200, out)
        }
        ("GET", "/count") => Response::text(200, count().to_string()),
        // Remembers a visitor by a cookie.
        ("GET", "/visit") => match r.headers.get("cookie").map(String::as_str) {
            Some("seen=1") => Response::text(200, "welcome back\n"),
            _ => Response::text(200, "welcome\n").header("set-cookie", "seen=1; Path=/"),
        },
        ("POST", "/crash") => {
            serv::set("count", "999"); // must never be kept: the call fails
            panic!("crash requested")
        }
        _ => Response::text(404, "not found"),
    }
}

fn sign(message: &[u8]) -> Response {
    if message.is_empty() || message.len() > 280 {
        return Response::text(400, "a message is 1 to 280 bytes");
    }
    let n = count() + 1;
    let sender: String = serv::sender().iter().map(|b| format!("{b:02x}")).collect();
    let mut line = format!("{} {sender} ", serv::now()).into_bytes();
    line.extend(message);
    serv::set(format!("msg/{n}"), line);
    serv::set("count", n.to_string());
    Response::text(200, n.to_string())
}

fn count() -> u64 {
    let stored = serv::get("count").unwrap_or_default();
    // No count yet reads as 0.
    String::from_utf8_lossy(&stored).parse().unwrap_or(0)
}
