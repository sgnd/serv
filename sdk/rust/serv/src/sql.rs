//! The SQL database of the app.

use crate::host;
use std::fmt;

/// An argument for a parameter ("?") of a statement. `into()` makes one from a
/// bool, a number, a text, or an `Option` of these.
///
/// A float with a whole value arrives as a whole number. For bytes, encode
/// them yourself and say so in the statement.
#[derive(Clone, Copy, Debug)]
pub enum Arg<'a> {
    Null,
    Bool(bool),
    Int(i64),
    Float(f64),
    Text(&'a str),
}

impl From<bool> for Arg<'_> {
    fn from(v: bool) -> Self {
        Arg::Bool(v)
    }
}

impl From<i32> for Arg<'_> {
    fn from(v: i32) -> Self {
        Arg::Int(v.into())
    }
}

impl From<u32> for Arg<'_> {
    fn from(v: u32) -> Self {
        Arg::Int(v.into())
    }
}

impl From<i64> for Arg<'_> {
    fn from(v: i64) -> Self {
        Arg::Int(v)
    }
}

impl From<f64> for Arg<'_> {
    fn from(v: f64) -> Self {
        Arg::Float(v)
    }
}

impl<'a> From<&'a str> for Arg<'a> {
    fn from(v: &'a str) -> Self {
        Arg::Text(v)
    }
}

impl<'a, T: Into<Arg<'a>>> From<Option<T>> for Arg<'a> {
    fn from(v: Option<T>) -> Self {
        v.map_or(Arg::Null, Into::into)
    }
}

/// Why a statement failed.
#[derive(Clone, Debug)]
pub struct SqlError(String);

impl fmt::Display for SqlError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.0)
    }
}

impl std::error::Error for SqlError {}

/// Runs SQL that writes to the app's database: one statement with `args` for
/// its parameters ("?"), or several without. It answers JSON:
/// `{"changes":n,"last_insert_rowid":id}`, with "columns" and "rows" when the
/// statement has a RETURNING. What it writes takes effect when the call ends
/// without a failure.
pub fn exec(statement: &str, args: &[Arg]) -> Result<Vec<u8>, SqlError> {
    run(true, statement, args)
}

/// Runs one SQL statement that reads, and answers JSON:
/// `{"columns":[...],"rows":[[...],...]}`.
pub fn query(statement: &str, args: &[Arg]) -> Result<Vec<u8>, SqlError> {
    run(false, statement, args)
}

fn run(write: bool, statement: &str, args: &[Arg]) -> Result<Vec<u8>, SqlError> {
    let args = json(args)?;
    let n = host::sql(write, statement.as_bytes(), args.as_bytes());
    let failed = n < 0;
    let size = if failed { -1 - n } else { n };
    let mut out = vec![0; size as usize];
    host::sql_result(&mut out);
    if failed {
        return Err(SqlError(String::from_utf8_lossy(&out).into_owned()));
    }
    Ok(out)
}

/// The arguments as a JSON array, or nothing when there are none.
fn json(args: &[Arg]) -> Result<String, SqlError> {
    let mut out = String::new();
    for (i, arg) in args.iter().enumerate() {
        out.push(if i == 0 { '[' } else { ',' });
        match *arg {
            Arg::Null => out += "null",
            Arg::Bool(v) => out += &v.to_string(),
            Arg::Int(v) => out += &v.to_string(),
            Arg::Float(v) if v.is_finite() => out += &v.to_string(),
            Arg::Float(_) => {
                return Err(SqlError(format!(
                    "argument {} is not a finite number",
                    i + 1
                )));
            }
            Arg::Text(v) => quote(&mut out, v),
        }
    }
    if !args.is_empty() {
        out.push(']');
    }
    Ok(out)
}

fn quote(out: &mut String, text: &str) {
    out.push('"');
    for c in text.chars() {
        match c {
            '"' | '\\' => out.extend(['\\', c]),
            '\0'..='\x1f' => *out += &format!("\\u{:04x}", u32::from(c)),
            _ => out.push(c),
        }
    }
    out.push('"');
}
