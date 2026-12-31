//! The calls into the host, and all the unsafe code of this crate.
//!
//! Each function takes slices and gives the host their address and length. The
//! host checks both against the memory of the app, reads or writes no byte
//! outside them, and keeps no address after the call. An app has one thread,
//! so nothing else touches the slices meanwhile.

mod raw {
    // The names and types are those of internal/wasm/wasm.go. A usize is an
    // i32 of WebAssembly here.
    #[link(wasm_import_module = "serv")]
    unsafe extern "C" {
        pub fn request(ptr: *mut u8, size: usize) -> i64;
        pub fn headers(ptr: *mut u8, size: usize) -> i64;
        pub fn respond(ptr: *const u8, size: usize);
        // It takes no address, so no use of it can go wrong.
        pub safe fn now() -> i64;
        pub fn sender(ptr: *mut u8);
        pub fn kv_get(kptr: *const u8, klen: usize, ptr: *mut u8, size: usize) -> i64;
        pub fn kv_set(kptr: *const u8, klen: usize, vptr: *const u8, vlen: usize);
        pub fn kv_del(kptr: *const u8, klen: usize);
        pub fn kv_list(
            pptr: *const u8,
            plen: usize,
            aptr: *const u8,
            alen: usize,
            ptr: *mut u8,
            size: usize,
        ) -> i64;
        pub fn cache_get(kptr: *const u8, klen: usize, ptr: *mut u8, size: usize) -> i64;
        pub fn cache_set(kptr: *const u8, klen: usize, vptr: *const u8, vlen: usize, ttl: u64);
        pub fn queue_push(nptr: *const u8, nlen: usize, vptr: *const u8, vlen: usize);
        pub fn queue_pop(nptr: *const u8, nlen: usize, ptr: *mut u8, size: usize) -> i64;
        pub fn blob_get(sptr: *const u8, ptr: *mut u8, size: usize) -> i64;
        pub fn blob_put(ptr: *const u8, size: usize, sptr: *mut u8);
        pub fn sql(write: u32, sptr: *const u8, slen: usize, aptr: *const u8, alen: usize) -> i64;
        pub fn sql_result(ptr: *mut u8, size: usize) -> i64;
    }
}

pub fn request(buf: &mut [u8]) -> i64 {
    // SAFETY: the host writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::request(buf.as_mut_ptr(), buf.len()) }
}

pub fn headers(buf: &mut [u8]) -> i64 {
    // SAFETY: the host writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::headers(buf.as_mut_ptr(), buf.len()) }
}

pub fn respond(answer: &[u8]) {
    // SAFETY: the host reads the bytes of answer and copies them.
    unsafe { raw::respond(answer.as_ptr(), answer.len()) }
}

pub fn now() -> i64 {
    raw::now()
}

pub fn sender(account: &mut [u8; 20]) {
    // SAFETY: the host writes an account, which is 20 bytes, the size of the array.
    unsafe { raw::sender(account.as_mut_ptr()) }
}

pub fn kv_get(key: &[u8], buf: &mut [u8]) -> i64 {
    // SAFETY: the host reads key, and writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::kv_get(key.as_ptr(), key.len(), buf.as_mut_ptr(), buf.len()) }
}

pub fn kv_set(key: &[u8], value: &[u8]) {
    // SAFETY: the host reads key and value and copies them.
    unsafe { raw::kv_set(key.as_ptr(), key.len(), value.as_ptr(), value.len()) }
}

pub fn kv_del(key: &[u8]) {
    // SAFETY: the host reads key.
    unsafe { raw::kv_del(key.as_ptr(), key.len()) }
}

pub fn kv_list(prefix: &[u8], after: &[u8], buf: &mut [u8]) -> i64 {
    let (p, a) = (prefix.as_ptr(), after.as_ptr());
    // SAFETY: the host reads prefix and after, and writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::kv_list(p, prefix.len(), a, after.len(), buf.as_mut_ptr(), buf.len()) }
}

pub fn cache_get(key: &[u8], buf: &mut [u8]) -> i64 {
    // SAFETY: the host reads key, and writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::cache_get(key.as_ptr(), key.len(), buf.as_mut_ptr(), buf.len()) }
}

pub fn cache_set(key: &[u8], value: &[u8], ttl: u64) {
    // SAFETY: the host reads key and value and copies them.
    unsafe { raw::cache_set(key.as_ptr(), key.len(), value.as_ptr(), value.len(), ttl) }
}

pub fn queue_push(name: &[u8], message: &[u8]) {
    // SAFETY: the host reads name and message and copies them.
    unsafe { raw::queue_push(name.as_ptr(), name.len(), message.as_ptr(), message.len()) }
}

pub fn queue_pop(name: &[u8], buf: &mut [u8]) -> i64 {
    // SAFETY: the host reads name, and writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::queue_pop(name.as_ptr(), name.len(), buf.as_mut_ptr(), buf.len()) }
}

pub fn blob_get(sum: &[u8; 32], buf: &mut [u8]) -> i64 {
    // SAFETY: the host reads a SHA-256, which is 32 bytes, the size of the
    // array, and writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::blob_get(sum.as_ptr(), buf.as_mut_ptr(), buf.len()) }
}

pub fn blob_put(data: &[u8], sum: &mut [u8; 32]) {
    // SAFETY: the host reads data and copies it, and writes a SHA-256, which
    // is 32 bytes, the size of the array.
    unsafe { raw::blob_put(data.as_ptr(), data.len(), sum.as_mut_ptr()) }
}

pub fn sql(write: bool, statement: &[u8], args: &[u8]) -> i64 {
    let (s, a) = (statement.as_ptr(), args.as_ptr());
    // SAFETY: the host reads statement and args.
    unsafe { raw::sql(write.into(), s, statement.len(), a, args.len()) }
}

pub fn sql_result(buf: &mut [u8]) -> i64 {
    // SAFETY: the host writes at most buf.len() bytes, all of them in buf.
    unsafe { raw::sql_result(buf.as_mut_ptr(), buf.len()) }
}
