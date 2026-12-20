// Keep the existing one-file installer and attestation format. The worker
// lives in a read-only data segment and is paged in only on first use.
use std::env;

fn main() {
    for var in ["PEARL_VERSION", "PEARL_COMMIT", "PEARL_DATE", "CC"] {
        println!("cargo:rerun-if-env-changed={var}");
    }
    let mut ldflags = "-s -w".to_owned();
    for (key, default) in [("version", "dev"), ("commit", "none"), ("date", "unknown")] {
        let name = format!("PEARL_{}", key.to_uppercase());
        let value = env::var(&name).unwrap_or(default.to_owned());
        assert!(
            value
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b".+-_".contains(&b)),
            "invalid {name}"
        );
        println!("cargo:rustc-env={name}={value}");
        ldflags.push_str(&format!(
            " -X github.com/August-H/pearl-cli/cli.{key}={value}"
        ));
    }
    #[cfg(feature = "bundled-engine")]
    bundle(ldflags);
}

#[cfg(feature = "bundled-engine")]
fn bundle(ldflags: String) {
    use sha2::{Digest, Sha256};
    use std::{path::PathBuf, process::Command};
    for path in [
        "go.mod",
        "go.sum",
        "agent",
        "agent_functions",
        "cli",
        "cmd/pearl-engine",
        "internal",
    ] {
        println!("cargo:rerun-if-changed={path}");
    }
    let os = env::var("CARGO_CFG_TARGET_OS").unwrap();
    let arch = env::var("CARGO_CFG_TARGET_ARCH").unwrap();
    let output = PathBuf::from(env::var_os("OUT_DIR").unwrap()).join("pearl-engine.bin");
    let status = Command::new("go")
        .env("GOOS", if os == "macos" { "darwin" } else { &os })
        .env(
            "GOARCH",
            match arch.as_str() {
                "x86_64" => "amd64",
                "aarch64" => "arm64",
                other => other,
            },
        )
        .env("CGO_ENABLED", "1")
        .args(["build", "-trimpath", "-ldflags", &ldflags, "-o"])
        .arg(&output)
        .arg("./cmd/pearl-engine")
        .status()
        .expect("Go and a C compiler are required for the Pearl engine");
    assert!(status.success(), "failed to build Pearl engine");
    println!(
        "cargo:rustc-env=PEARL_ENGINE_HASH={:x}",
        Sha256::digest(std::fs::read(output).unwrap())
    );
}
