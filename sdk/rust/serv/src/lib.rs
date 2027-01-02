//! What an app written in Rust uses to talk to serv.
//!
//! An app is a library of the crate type `cdylib` that names the function
//! which answers its requests:
//!
//! ```ignore
//! use serv::{Request, Response};
//!
//! serv::app!(handle);
//!
//! fn handle(r: Request) -> Response {
//!     Response::text(200, format!("hello from {}\n", r.path))
//! }
//! ```
//!
//! Build it with:
//!
//! ```text
//! cargo build --release --target wasm32-wasip1
//! ```
//!
//! An app whose new code wants the data in another shape names a migration step
//! too: see [`migrate!`](crate::migrate!).
//!
//! Every node must get the same result from a request, and serv gives an app
//! nothing that could differ: the time it reads is that of the request, its
//! clock counts the steps of the call and moves to the end of a sleep, and its
//! random numbers come from the request, so they are the same on every node
//! and not for secrets. A NaN it stores, or looks at bit by bit, is
//! 0x7ff8000000000000, or 0x7fc00000 as an f32.
//!
//! A request may take 500 million steps, a step being 64 plain instructions;
//! host calls, SQL and random bytes cost steps too. Memory is 128 MiB, of
//! which the target gives the stack 1 MiB: a deeper recursion fails the
//! request. A request that runs longer or panics fails, the same way on every
//! node, and changes nothing. The text of a panic is in no answer and not on the
//! chain; `serv logs` shows it on a node with an address for its services.

#![deny(unsafe_code)]

#[cfg(not(all(target_os = "wasi", target_env = "p1")))]
compile_error!("an app for serv is built with --target wasm32-wasip1");

#[allow(unsafe_code)] // the host calls, each with its reason
mod host;
mod http;
mod sql;

pub use http::{Request, Response};
pub use sql::{Arg, SqlError, exec, query};

/// Makes `$handle`, a function from [`Request`] to [`Response`], the app: it
/// exports `serv_call`, which a node calls for each request, with
/// [`serve_http`]. Use it once, in the crate that is built as the app.
#[macro_export]
macro_rules! app {
    ($handle:expr) => {
        // SAFETY: the name is serv's own, and nothing else in an app has it.
        #[unsafe(no_mangle)]
        pub extern "C" fn serv_call() {
            $crate::serve_http($handle)
        }
    };
}

/// Makes `$step`, a function from nothing to a `Result<(), E>` whose error can
/// be shown, the migration step of the app: what changes the stored data for new
/// code. It exports `serv_migrate`, which runs the step with
/// [`migrate()`](fn@crate::migrate). Use it at most once, beside [`app!`].
///
/// ```ignore
/// serv::migrate!(step);
///
/// fn step() -> Result<(), serv::SqlError> {
///     serv::exec("CREATE TABLE IF NOT EXISTS notes (body TEXT)", &[]).map(|_| ())
/// }
/// ```
#[macro_export]
macro_rules! migrate {
    ($step:expr) => {
        // SAFETY: the name is serv's own, and nothing else in an app has it.
        #[unsafe(no_mangle)]
        pub extern "C" fn serv_migrate() {
            $crate::migrate($step)
        }
    };
}

/// Runs `step`, the migration step of the app. Every node does it once at each
/// deploy of the code, before the code answers its first request, and also when
/// the same code is deployed again: so the step looks first at what is done
/// already. It may use all that a request may, and take 5,000 million steps.
/// There is no request: [`sender`] is all zero, and [`now`] is the time of the
/// block.
///
/// When the step gives an error, panics or takes too long, nothing it wrote is
/// kept and the code before stays the app. Who deploys is told the error.
pub fn migrate<E: std::fmt::Display>(step: impl FnOnce() -> Result<(), E>) {
    if let Err(reason) = step() {
        host::respond(reason.to_string().as_bytes());
        panic!("the migration step gave an error");
    }
}

/// Reads the request, runs `handle` and sends its answer.
pub fn serve(handle: impl FnOnce(&[u8]) -> Vec<u8>) {
    let request = fetch(host::request).unwrap_or_default();
    host::respond(&handle(&request));
}

/// [`serve`] for an app that answers HTTP requests. A GET or HEAD is a
/// question: whatever the app stores while answering it is dropped. Every
/// other method is written to the chain first.
pub fn serve_http(handle: impl FnOnce(Request) -> Response) {
    serve(|raw| {
        let headers = fetch(host::headers).unwrap_or_default();
        handle(Request::read(raw, &headers)).write()
    })
}

/// The block time of the request in seconds. For a query it is the node's
/// clock.
pub fn now() -> u64 {
    host::now() as u64
}

/// The account that sent the request; all zero for a query.
pub fn sender() -> [u8; 20] {
    let mut account = [0; 20];
    host::sender(&mut account);
    account
}

/// The value stored under `key`.
pub fn get(key: impl AsRef<[u8]>) -> Option<Vec<u8>> {
    fetch(|buf| host::kv_get(key.as_ref(), buf))
}

/// Stores `value` under `key`. It takes effect when the call ends without a
/// failure.
pub fn set(key: impl AsRef<[u8]>, value: impl AsRef<[u8]>) {
    host::kv_set(key.as_ref(), value.as_ref())
}

/// Removes `key`.
pub fn del(key: impl AsRef<[u8]>) {
    host::kv_del(key.as_ref())
}

/// The keys that start with `prefix` and come after the key `after`, in the
/// order of their bytes; an empty `after` starts at the first. To go on in
/// another request, give the last key of this one as `after`. The keys are read
/// in parts as the iterator goes on, so a loop that ends early does not pay for
/// the rest. Each part costs steps for every key and every write of this call
/// before it: list first, then write, where you can.
pub fn keys(prefix: impl AsRef<[u8]>, after: impl AsRef<[u8]>) -> Keys {
    Keys {
        prefix: prefix.as_ref().to_vec(),
        last: after.as_ref().to_vec(),
        part: Vec::new().into_iter(),
    }
}

/// The iterator of [`keys`]. A key is bytes, since it need not be UTF-8.
#[derive(Clone, Debug)]
pub struct Keys {
    prefix: Vec<u8>,
    last: Vec<u8>, // the last key that was read
    part: std::vec::IntoIter<Vec<u8>>,
}

impl Iterator for Keys {
    type Item = Vec<u8>;

    fn next(&mut self) -> Option<Vec<u8>> {
        if self.part.len() == 0 {
            // Each key is its length in 2 bytes, the lower first, and its bytes.
            let mut buf = [0; 4096];
            let n = host::kv_list(&self.prefix, &self.last, &mut buf);
            let mut rest = &buf[..n as usize];
            let mut part = Vec::new();
            while let [low, high, tail @ ..] = rest {
                let (key, others) = tail.split_at(u16::from_le_bytes([*low, *high]).into());
                part.push(key.to_vec());
                rest = others;
            }
            self.last.clone_from(part.last()?);
            self.part = part.into_iter();
        }
        self.part.next()
    }
}

/// The cached value of `key`, until it runs out.
pub fn cache_get(key: impl AsRef<[u8]>) -> Option<Vec<u8>> {
    fetch(|buf| host::cache_get(key.as_ref(), buf))
}

/// Keeps `value` under `key` for `ttl` seconds after [`now`], at least 1. The
/// cache is apart from what [`set`] stores. A key is 1 to 256 bytes, none of
/// them 0, and a value at most 48 KiB; with others the call fails.
pub fn cache_set(key: impl AsRef<[u8]>, value: impl AsRef<[u8]>, ttl: u64) {
    host::cache_set(key.as_ref(), value.as_ref(), ttl)
}

/// Puts `message` at the end of a queue. The name of a queue is 1 to 256 bytes,
/// none of them 0, and a message at most 48 KiB; with others the call fails.
pub fn queue_push(name: impl AsRef<[u8]>, message: impl AsRef<[u8]>) {
    host::queue_push(name.as_ref(), message.as_ref())
}

/// Takes the first message of a queue, when there is one. In a question the
/// message stays in the queue, as all else does.
pub fn queue_pop(name: impl AsRef<[u8]>) -> Option<Vec<u8>> {
    fetch(|buf| host::queue_pop(name.as_ref(), buf))
}

/// The blob whose SHA-256 is `sum`: one that [`blob_put`] kept, or one that
/// came from outside, such as a part of a file of the app's site.
pub fn blob_get(sum: &[u8; 32]) -> Option<Vec<u8>> {
    fetch(|buf| host::blob_get(sum, buf))
}

/// Keeps `data` as a blob and returns its SHA-256, the address [`blob_get`]
/// finds it by. The same data is kept once. A blob is at most 48 KiB, with more
/// the call fails: keep a larger file as several.
pub fn blob_put(data: impl AsRef<[u8]>) -> [u8; 32] {
    let mut sum = [0; 32];
    host::blob_put(data.as_ref(), &mut sum);
    sum
}

/// Calls `read` with a buffer, and again with a larger one when the value did
/// not fit. `read` returns the full length of the value, or a number below 0
/// when there is none.
fn fetch(read: impl Fn(&mut [u8]) -> i64) -> Option<Vec<u8>> {
    let mut buf = vec![0; 1024];
    let mut size = usize::try_from(read(&mut buf)).ok()?;
    if size > buf.len() {
        buf = vec![0; size];
        size = usize::try_from(read(&mut buf)).ok()?;
    }
    buf.truncate(size);
    Some(buf)
}
