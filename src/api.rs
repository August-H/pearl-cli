//! HTTP over Pearl's private socket. The daemon can send either fixed-length
//! JSON or chunked snapshots, multipart transcripts and long-running SSE.
use anyhow::{Context, Result, bail, ensure};
use base64::{Engine, engine::general_purpose::STANDARD};
use serde::{
    Deserialize, Deserializer,
    de::{self, SeqAccess, Visitor},
};
use serde_json::{Value, json, value::RawValue};
#[cfg(unix)]
use std::os::unix::net::UnixStream;
use std::{
    collections::HashMap,
    fmt,
    io::{self, BufRead, BufReader, BufWriter, Read, Seek, Write},
    path::{Path, PathBuf},
    time::Duration,
};
#[cfg(windows)]
use uds_windows::UnixStream;

pub fn encode(s: &str) -> String {
    let mut out = String::new();
    for byte in s.bytes() {
        match byte {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'.' | b'_' | b'~' => {
                out.push(byte as char)
            }
            _ => out.push_str(&format!("%{byte:02X}")),
        }
    }
    out
}

type Body = BufReader<Box<dyn Read>>;
struct Response {
    content_type: String,
    body: Body,
    status: u16,
}

fn line(reader: &mut impl BufRead, max: usize) -> Result<String> {
    let mut s = String::new();
    reader.take(max as u64).read_line(&mut s)?;
    ensure!(
        s.ends_with('\n'),
        "truncated or oversized daemon response line"
    );
    Ok(s)
}

fn response(stream: impl Read + 'static) -> Result<Response> {
    let mut reader = BufReader::new(stream);
    let mut raw = String::new();
    loop {
        let s = line(&mut reader, 65536 - raw.len())?;
        raw.push_str(&s);
        if s == "\r\n" {
            break;
        }
    }
    let mut headers = [httparse::EMPTY_HEADER; 48];
    let mut head = httparse::Response::new(&mut headers);
    ensure!(
        head.parse(raw.as_bytes())?.is_complete(),
        "invalid HTTP response"
    );
    let status = head.code.context("missing HTTP status")?;
    let header = |key: &str| {
        head.headers
            .iter()
            .find(|h| h.name.eq_ignore_ascii_case(key))
            .and_then(|h| std::str::from_utf8(h.value).ok())
    };
    let content_type = header("Content-Type").unwrap_or("").to_owned();
    let body: Box<dyn Read> =
        if header("Transfer-Encoding").is_some_and(|s| s.eq_ignore_ascii_case("chunked")) {
            Box::new(chunked_transfer::Decoder::new(reader))
        } else if let Some(n) = header("Content-Length") {
            Box::new(reader.take(n.parse()?))
        } else {
            Box::new(reader)
        };
    let body = BufReader::new(body);
    if !(200..300).contains(&status) {
        let err: Value = serde_json::from_reader(body.take(1 << 20)).unwrap_or_default();
        if let Some(msg) = err["error"].as_str() {
            bail!("{}", crate::clean(msg));
        }
        bail!("Pearl daemon returned HTTP {status}");
    }
    Ok(Response {
        content_type,
        body,
        status,
    })
}

fn request(
    method: &str,
    path: &str,
    input: Option<Value>,
    timeout: Option<Duration>,
) -> Result<Response> {
    let socket = connect()?;
    send(socket, method, path, input, timeout)
}

fn connect() -> Result<UnixStream> {
    UnixStream::connect(crate::socket_path()?).context("Pearl daemon is unavailable")
}

fn send(
    mut socket: UnixStream,
    method: &str,
    path: &str,
    input: Option<Value>,
    timeout: Option<Duration>,
) -> Result<Response> {
    socket.set_read_timeout(timeout)?;
    socket.set_write_timeout(Some(Duration::from_secs(10)))?;
    let data = input.map(|x| x.to_string()).unwrap_or_default();
    write!(
        socket,
        "{method} {path} HTTP/1.1\r\nHost: pearl\r\nConnection: close\r\nContent-Type: application/json\r\nContent-Length: {}\r\n\r\n{data}",
        data.len()
    )?;
    response(socket)
}

const TIMEOUT: Option<Duration> = Some(Duration::from_secs(10));

fn json_request(method: &str, path: &str, input: Option<Value>) -> Result<Value> {
    let r = request(method, path, input, TIMEOUT)?;
    if r.status == 204 {
        return Ok(Value::Null);
    }
    Ok(serde_json::from_reader(r.body)?)
}

pub fn get(path: &str) -> Result<Value> {
    json_request("GET", path, None)
}
pub fn post(path: &str, body: Value) -> Result<Value> {
    json_request("POST", path, Some(body))
}
pub fn patch(path: &str, body: Value) -> Result<Value> {
    json_request("PATCH", path, Some(body))
}
pub fn delete(path: &str) -> Result<()> {
    json_request("DELETE", path, None).map(drop)
}

pub fn running() -> bool {
    request("GET", "/v1/status", None, Some(Duration::from_millis(500)))
        .and_then(|r| Ok(serde_json::from_reader::<_, Value>(r.body)?))
        .is_ok_and(|v| v["running"] == true)
}

// A single attach stream owns the process until exit. Close its socket on
// SIGINT instead of cancelling the daemon job, including on a quiet stream.
pub fn events(id: &str, after: u64, mut consume: impl FnMut(Value) -> Result<()>) -> Result<bool> {
    use std::sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    };
    let path = format!("/v1/jobs/{}/events?after={after}", encode(id));
    let socket = connect()?;
    let interrupt = socket.try_clone()?;
    let detached = Arc::new(AtomicBool::new(false));
    let flag = detached.clone();
    ctrlc::set_handler(move || {
        flag.store(true, Ordering::Release);
        let _ = interrupt.shutdown(std::net::Shutdown::Both);
    })?;
    let stream = || -> Result<()> {
        let mut r = send(socket, "GET", &path, None, None)?;
        while !r.body.fill_buf()?.is_empty() {
            if let Some(s) = line(&mut r.body, 4 << 20)?.strip_prefix("data:") {
                consume(serde_json::from_str(s.trim())?)?;
            }
        }
        Ok(())
    };
    let outcome = stream();
    if detached.load(Ordering::Acquire) {
        return Ok(true);
    }
    outcome.map(|_| false)
}

// Visit one JSON value at a time, retaining neither previous pages nor the
// parsed trees for fields the caller does not need.
struct Rows<F>(F);
impl<'de, F: FnMut(&str) -> Result<()>> Visitor<'de> for Rows<F> {
    type Value = usize;
    fn expecting(&self, fmt: &mut fmt::Formatter) -> fmt::Result {
        fmt.write_str("an array")
    }
    fn visit_seq<A: SeqAccess<'de>>(mut self, mut seq: A) -> Result<usize, A::Error> {
        let mut n = 0;
        while let Some(raw) = seq.next_element::<Box<RawValue>>()? {
            (self.0)(raw.get()).map_err(de::Error::custom)?;
            n += 1;
        }
        Ok(n)
    }
    fn visit_unit<E>(self) -> Result<usize, E> {
        Ok(0)
    } // Go nil slices
}

#[derive(Deserialize)]
struct JobRef<'a> {
    id: String,
    #[serde(default, borrow)]
    workspace_root: std::borrow::Cow<'a, str>,
}

pub fn each_job(
    archive: bool,
    all: bool,
    summary: bool,
    mut visit: impl FnMut(&str) -> Result<()>,
) -> Result<()> {
    let workspace = std::env::current_dir()?.canonicalize()?;
    let mut matches = HashMap::new();
    let mut offset = 0;
    let mut first_id = None;
    loop {
        let mut path = if archive {
            "/v1/archive?".to_string()
        } else {
            format!("/v1/jobs?limit=500&offset={offset}&")
        };
        if summary {
            path.push_str("view=summary");
        }
        let r = request("GET", &path, None, TIMEOUT)?;
        let mut decoder = serde_json::Deserializer::from_reader(r.body);
        let mut first_row = true;
        let n = decoder.deserialize_any(Rows(|row: &str| {
            if first_row || !all {
                let job: JobRef = serde_json::from_str(row)?;
                if first_row {
                    ensure!(
                        first_id.as_ref() != Some(&job.id),
                        "daemon does not support pagination, restart Pearl"
                    );
                    first_id.get_or_insert(job.id);
                    first_row = false;
                }
                if !all && !belongs(&workspace, &job.workspace_root, &mut matches) {
                    return Ok(());
                }
            }
            visit(row)
        }))?;
        decoder.end()?;
        if archive || n < 500 {
            break;
        }
        offset += n;
    }
    Ok(())
}

fn belongs(workspace: &Path, root: &str, cache: &mut HashMap<PathBuf, bool>) -> bool {
    let path = Path::new(root);
    if let Some(&yes) = cache.get(path) {
        return yes;
    }
    let resolved = path.canonicalize().unwrap_or_else(|_| path.to_owned());
    let yes = resolved.starts_with(workspace)
        || Path::new(&resolved.to_string_lossy().to_lowercase())
            .starts_with(workspace.to_string_lossy().to_lowercase());
    cache.insert(path.to_owned(), yes);
    yes
}

pub fn waiting_ids(all: bool) -> Result<Vec<String>> {
    #[derive(Deserialize)]
    struct State {
        id: String,
        status: String,
    }
    let mut ids = Vec::new();
    each_job(false, all, true, |row| {
        let job: State = serde_json::from_str(row)?;
        if job.status == "waiting_input" {
            ids.push(job.id);
        }
        Ok(())
    })?;
    Ok(ids)
}

// JSON queries promise no partial stdout on error, even when page 20 fails.
// Spill oversized output into an anonymous temporary file until validated.
fn staged(write: impl FnOnce(&mut dyn Write) -> Result<()>) -> Result<()> {
    let mut spool = tempfile::spooled_tempfile(128 << 10);
    {
        let mut buffer = BufWriter::with_capacity(32768, &mut spool);
        write(&mut buffer)?;
        buffer.flush()?;
    }
    spool.rewind()?;
    let mut stdout = BufWriter::new(io::stdout().lock());
    io::copy(&mut spool, &mut stdout)?;
    stdout.flush()?;
    Ok(())
}

pub fn print_jobs(archive: bool, all: bool) -> Result<()> {
    staged(|out| {
        out.write_all(b"[")?;
        let mut first = true;
        each_job(archive, all, false, |row| {
            if !first {
                out.write_all(b",")?;
            }
            first = false;
            out.write_all(row.as_bytes())?;
            Ok(())
        })?;
        out.write_all(b"]\n")?;
        Ok(())
    })
}

fn part(reader: &mut Body, boundary: &str, end: bool) -> Result<()> {
    let mut marker = line(reader, 1024)?;
    // The JSON encoder adds a newline before the multipart delimiter.
    for _ in 0..2 {
        if !marker.trim().is_empty() {
            break;
        }
        marker = line(reader, 1024)?;
    }
    let suffix = if end { "--" } else { "" };
    ensure!(
        marker.trim_end() == format!("--{boundary}{suffix}"),
        "invalid transcript boundary"
    );
    if !end {
        for _ in 0..16 {
            if line(reader, 4096)?.trim().is_empty() {
                return Ok(());
            }
        }
        bail!("too many transcript headers");
    }
    Ok(())
}

fn report(mut r: Response, mut message: impl FnMut(&str) -> Result<()>) -> Result<Value> {
    let mut meta: Value;
    if let Some(boundary) = r.content_type.strip_prefix("multipart/mixed; boundary=") {
        part(&mut r.body, boundary, false)?;
        meta = Value::deserialize(&mut serde_json::Deserializer::from_reader(&mut r.body))?;
        part(&mut r.body, boundary, false)?;
        serde_json::Deserializer::from_reader(&mut r.body).deserialize_any(Rows(&mut message))?;
        part(&mut r.body, boundary, true)?;
    } else {
        meta = serde_json::from_reader(r.body)?;
        if let Some(b64) = meta["transcript"].take().as_str() {
            let bytes = STANDARD.decode(b64)?;
            let mut d = serde_json::Deserializer::from_slice(&bytes);
            d.deserialize_any(Rows(message))?;
            d.end()?;
        }
    }
    let fields = meta.as_object_mut().context("invalid job details")?;
    fields.remove("transcript");
    fields.entry("status_events").or_insert(Value::Null);
    fields.entry("tool_executions").or_insert(Value::Null);
    Ok(meta)
}

fn fetch_report(id: &str) -> Result<Response> {
    request(
        "GET",
        &format!("/v1/jobs/{}/details?view=stream", encode(id)),
        None,
        TIMEOUT,
    )
}

pub fn each_message(id: &str, visit: impl FnMut(&str) -> Result<()>) -> Result<Value> {
    report(fetch_report(id)?, visit)
}

pub fn details(id: &str) -> Result<Value> {
    let mut messages = Vec::<Value>::new();
    let mut meta = each_message(id, |row| {
        messages.push(serde_json::from_str(row)?);
        Ok(())
    })?;
    meta["transcript"] = Value::Array(messages);
    Ok(meta)
}

pub fn print_details(id: &str) -> Result<()> {
    staged(|out| {
        out.write_all(b"{\"transcript\":[")?;
        let mut first = true;
        let meta = each_message(id, |row| {
            if !first {
                out.write_all(b",")?;
            }
            first = false;
            out.write_all(row.as_bytes())?;
            Ok(())
        })?;
        out.write_all(b"]")?;
        for (key, value) in meta.as_object().unwrap() {
            write!(out, ",{}:", json!(key))?;
            serde_json::to_writer(&mut *out, value)?;
        }
        out.write_all(b"}\n")?;
        Ok(())
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn path_segments_are_encoded_as_bytes() {
        assert_eq!(encode("A #+?%/é"), "A%20%23%2B%3F%25%2F%C3%A9");
    }

    #[test]
    fn http_handles_chunking_and_errors() {
        let r = response(
            &b"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\n[1\r\n1\r\n]\r\n0\r\n\r\n"
                [..],
        )
        .unwrap();
        assert_eq!(
            serde_json::from_reader::<_, Value>(r.body).unwrap(),
            json!([1])
        );
        let err = response(&b"HTTP/1.1 400 Bad Request\r\n\r\n{\"error\":\"bad name\"}"[..])
            .err()
            .unwrap();
        assert_eq!(err.to_string(), "bad name");
    }

    #[test]
    fn transcript_accepts_old_daemons_and_rejects_truncation() {
        let r =
            response(&b"HTTP/1.1 200 OK\r\n\r\n{\"job\":{},\"transcript\":\"WzFd\"}"[..]).unwrap();
        let mut messages = Vec::new();
        let meta = report(r, |s| {
            messages.push(s.to_owned());
            Ok(())
        })
        .unwrap();
        assert_eq!(messages, ["1"]);
        assert_eq!(
            meta,
            json!({"job":{}, "status_events":null, "tool_executions":null})
        );
        let r = response(&b"HTTP/1.1 200 OK\r\nContent-Type: multipart/mixed; boundary=test\r\n\r\n--test\r\n\r\n{}\n\r\n--test\r\n\r\n[1]\r\n"[..]).unwrap();
        assert!(report(r, |_| Ok(())).is_err());
    }
}
