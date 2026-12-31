//! Requests and answers of an app that speaks HTTP.

use std::collections::BTreeMap;

/// An HTTP request for the app. In a text, bytes that are not UTF-8 are
/// U+FFFD; the body is as it came.
#[derive(Clone, Debug)]
pub struct Request {
    pub method: String,
    /// Without the query.
    pub path: String,
    /// After the "?", not decoded.
    pub query: String,
    pub body: Vec<u8>,
    /// The headers the node passes on, by name in lower case: host, accept,
    /// authorization, content-type, cookie, if-none-match, origin,
    /// x-csrf-token, x-requested-with.
    pub headers: BTreeMap<String, String>,
}

impl Request {
    /// Reads "<method> <target>\n<body>", and lines "<name>: <value>".
    pub(crate) fn read(raw: &[u8], headers: &[u8]) -> Request {
        let end = raw.iter().position(|&b| b == b'\n').unwrap_or(raw.len());
        let line = String::from_utf8_lossy(&raw[..end]);
        let (method, target) = line.split_once(' ').unwrap_or((&*line, ""));
        let (path, query) = target.split_once('?').unwrap_or((target, ""));
        Request {
            method: method.to_owned(),
            path: path.to_owned(),
            query: query.to_owned(),
            body: raw.get(end + 1..).unwrap_or_default().to_vec(),
            headers: String::from_utf8_lossy(headers)
                .lines()
                .filter_map(|line| line.split_once(": "))
                .map(|(name, value)| (name.to_owned(), value.to_owned()))
                .collect(),
        }
    }
}

/// The app's answer to an HTTP request.
#[derive(Clone, Debug)]
pub struct Response {
    /// 200 to 599; anything else is sent as 500.
    pub status: u16,
    pub content_type: String,
    pub body: Vec<u8>,
    /// More headers of the answer: a name, and a value on one line.
    pub headers: Vec<(String, String)>,
}

impl Response {
    pub fn new(status: u16, content_type: &str, body: impl Into<Vec<u8>>) -> Response {
        Response {
            status,
            content_type: content_type.to_owned(),
            body: body.into(),
            headers: Vec::new(),
        }
    }

    /// A plain text answer.
    pub fn text(status: u16, body: impl Into<Vec<u8>>) -> Response {
        Response::new(status, "text/plain; charset=utf-8", body)
    }

    /// Adds a header, such as `("location", "/")` or `("set-cookie", "a=b")`.
    pub fn header(mut self, name: &str, value: &str) -> Response {
        self.headers.push((name.to_owned(), value.to_owned()));
        self
    }

    /// Writes "<status>\n", a line "<name>: <value>\n" for each header, an
    /// empty line and the body.
    pub(crate) fn write(self) -> Vec<u8> {
        let status = match self.status {
            200..=599 => self.status,
            _ => 500,
        };
        let mut head = format!("{status}\n");
        let content_type = ("content-type".to_owned(), self.content_type);
        for (name, value) in std::iter::once(&content_type).chain(&self.headers) {
            // A line end in a header would be a second header, or the end of them.
            if name.is_empty()
                || name
                    .chars()
                    .chain(value.chars())
                    .any(|c| c.is_ascii_control())
            {
                return b"500\ncontent-type: text/plain; charset=utf-8\n\n\
                    the app set a header with a control character\n"
                    .to_vec();
            }
            head += &format!("{}: {}\n", name.to_lowercase(), value.trim());
        }
        head.push('\n');
        let mut out = head.into_bytes();
        out.extend(self.body);
        out
    }
}
