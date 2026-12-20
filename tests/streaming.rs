//! Black-box wire tests for failure paths that cannot be induced on the
//! production daemon without racing a database or process failure.
#![cfg(unix)]

use serde_json::{Value, json};
use std::{
    io::{BufRead, BufReader, Write},
    os::unix::net::{UnixListener, UnixStream},
    process::{Command, Stdio},
    thread,
    time::{Duration, Instant},
};

fn fixture() -> (tempfile::TempDir, UnixListener, Command) {
    let root = tempfile::tempdir_in("/tmp").unwrap();
    let socket = root.path().join("test.sock");
    let listener = UnixListener::bind(&socket).unwrap();
    listener.set_nonblocking(true).unwrap();
    let mut cli = Command::new(env!("CARGO_BIN_EXE_pearl"));
    cli.env("PEARL_SOCKET", socket)
        .env("PEARL_CONFIG_DIR", root.path().join("config"))
        .current_dir(root.path())
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    (root, listener, cli)
}

fn request(listener: &UnixListener, expected: &str) -> UnixStream {
    let deadline = Instant::now() + Duration::from_secs(5);
    let stream = loop {
        match listener.accept() {
            Ok((stream, _)) => break stream,
            Err(err) if err.kind() == std::io::ErrorKind::WouldBlock => {
                assert!(
                    Instant::now() < deadline,
                    "timed out waiting for {expected}"
                );
                thread::sleep(Duration::from_millis(5));
            }
            Err(err) => panic!("{err}"),
        }
    };
    stream.set_nonblocking(false).unwrap();
    stream
        .set_read_timeout(Some(Duration::from_secs(5)))
        .unwrap();
    let mut lines = BufReader::new(&stream).lines();
    let start = lines.next().unwrap().unwrap();
    assert!(
        start.starts_with("GET ") && start.contains(expected),
        "{start}"
    );
    for line in lines {
        if line.unwrap().is_empty() {
            break;
        }
    }
    stream
}

#[test]
fn second_page_failure_discards_spooled_output() {
    let (_dir, listener, mut cli) = fixture();
    let child = cli.args(["jobs", "--json", "--all"]).spawn().unwrap();
    let page: Vec<_> = (0..500)
        .map(|i| json!({"id": i.to_string(), "prompt": "x".repeat(1024)}))
        .collect();
    let mut first = request(&listener, "offset=0");
    write!(first, "HTTP/1.1 200 OK\r\n\r\n{}", Value::Array(page)).unwrap();
    drop(first);
    let mut next = request(&listener, "offset=500");
    next.write_all(
        b"HTTP/1.1 500 Internal Server Error\r\n\r\n{\"error\":\"second page unavailable\"}",
    )
    .unwrap();
    drop(next);
    let result = child.wait_with_output().unwrap();
    assert!(!result.status.success());
    assert!(result.stdout.is_empty());
    assert_eq!(
        serde_json::from_slice::<Value>(&result.stderr).unwrap(),
        json!({"error":"second page unavailable"})
    );
}

#[test]
fn interrupt_detaches_from_a_quiet_stream_without_cancelling_the_job() {
    let (_dir, listener, mut cli) = fixture();
    let child = cli.args(["attach", "demo job"]).spawn().unwrap();
    let mut events = request(&listener, "/v1/jobs/demo%20job/events?after=0");
    events
        .write_all(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
        .unwrap();
    let pid = rustix::process::Pid::from_raw(child.id() as i32).unwrap();
    rustix::process::kill_process(pid, rustix::process::Signal::INT).unwrap();
    let mut status = request(&listener, "/v1/jobs/demo%20job HTTP/");
    status
        .write_all(b"HTTP/1.1 200 OK\r\n\r\n{\"status\":\"running\"}")
        .unwrap();
    drop(status);
    let result = child.wait_with_output().unwrap();
    assert!(result.status.success(), "{:?}", result.stderr);
    assert!(
        String::from_utf8(result.stdout)
            .unwrap()
            .contains("Detached")
    );
}
