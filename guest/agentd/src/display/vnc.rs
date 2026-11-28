//! The screen's VNC server, for people watching a desktop or taking it over.
//!
//! x11vnc starts on the first `Tunnel { target: "vnc" }`, not at boot, so it
//! costs nothing in golden snapshots or for sandboxes nobody watches. It
//! listens on guest loopback only and is reached through the vsock tunnel,
//! never through the guest network. It runs as the desktop's account, and
//! is restarted if it has died.

use std::time::{Duration, Instant};

use tokio::io::{AsyncRead, AsyncWrite};
use tokio::net::TcpStream;
use tokio::sync::Mutex;

use crate::codec::write_frame;
use crate::error::AgentError;
use crate::proto::frame::Kind;
use crate::proto::{Ack, ErrorCode, Tunnel};
use crate::server::State;

/// The only tunnel target.
pub const TARGET: &str = "vnc";
const ADDR: (&str, u16) = ("127.0.0.1", 5900);
const START_TIMEOUT: Duration = Duration::from_secs(10);
const POLL: Duration = Duration::from_millis(50);

/// The x11vnc process, started on demand.
#[derive(Debug, Default)]
pub struct Vnc {
    child: Mutex<Option<tokio::process::Child>>,
}

impl Vnc {
    /// Connects to the VNC server, starting it first if needed.
    async fn connect(&self) -> Result<TcpStream, AgentError> {
        let mut child = self.child.lock().await;
        let alive = child
            .as_mut()
            .is_some_and(|c| matches!(c.try_wait(), Ok(None)));
        if alive && let Ok(s) = TcpStream::connect(ADDR).await {
            return Ok(s);
        }
        if let Some(mut old) = child.take() {
            let _ = old.start_kill();
            let _ = old.wait().await;
        }
        let mut proc = spawn()?;
        let deadline = Instant::now() + START_TIMEOUT;
        loop {
            if let Ok(s) = TcpStream::connect(ADDR).await {
                *child = Some(proc);
                return Ok(s);
            }
            if let Ok(Some(status)) = proc.try_wait() {
                return Err(AgentError::new(
                    ErrorCode::Unavailable,
                    format!("x11vnc exited ({status}); see /var/log/agent-comp/x11vnc.log"),
                ));
            }
            if Instant::now() >= deadline {
                let _ = proc.start_kill();
                return Err(AgentError::new(
                    ErrorCode::Unavailable,
                    format!("x11vnc did not start within {START_TIMEOUT:?}"),
                ));
            }
            tokio::time::sleep(POLL).await;
        }
    }
}

#[cfg(target_os = "linux")]
fn spawn() -> Result<tokio::process::Child, AgentError> {
    use super::session;
    let mut cmd = tokio::process::Command::from(session::desktop_command("x11vnc"));
    cmd.args([
        "-display",
        super::DISPLAY,
        "-rfbport",
        "5900",
        "-localhost",
        "-noipv6",
        // Many viewers at once, and keep running between them.
        "-shared",
        "-forever",
        // Only reachable through the host's tunnel, which is authenticated.
        "-nopw",
        "-noxdamage",
        "-quiet",
    ])
    .stdout(session::log("x11vnc"))
    .stderr(session::log("x11vnc"))
    .kill_on_drop(true);
    cmd.spawn()
        .map_err(|e| AgentError::io("starting x11vnc (is it installed in the image?)", &e))
}

#[cfg(not(target_os = "linux"))]
fn spawn() -> Result<tokio::process::Child, AgentError> {
    Err(AgentError::new(
        ErrorCode::Unavailable,
        "the VNC server is only supported on Linux",
    ))
}

/// Checks a tunnel request before anything is started.
fn check(req: &Tunnel, state: &State) -> Result<(), AgentError> {
    if req.target != TARGET {
        let shown: String = req.target.chars().take(64).collect();
        return Err(AgentError::invalid(format!(
            "unknown tunnel target {shown:?}; the only target is {TARGET:?}"
        )));
    }
    match state.display_status() {
        None => Err(AgentError::new(
            ErrorCode::Unavailable,
            "this guest has no display",
        )),
        Some(d) if !d.ready => Err(AgentError::new(
            ErrorCode::Unavailable,
            "the display is not ready",
        )),
        Some(_) => Ok(()),
    }
}

/// Serves a `Tunnel`: answers `Ack` once connected, then copies bytes both
/// ways until either side closes.
pub async fn tunnel<S>(mut stream: S, req: Tunnel, state: &State) -> Result<(), (S, AgentError)>
where
    S: AsyncRead + AsyncWrite + Unpin,
{
    if let Err(e) = check(&req, state) {
        return Err((stream, e));
    }
    let mut tcp = match state.vnc.connect().await {
        Ok(tcp) => tcp,
        Err(e) => return Err((stream, e)),
    };
    let _ = tcp.set_nodelay(true);
    if write_frame(&mut stream, Kind::Ack(Ack {})).await.is_err() {
        return Ok(());
    }
    let _ = tokio::io::copy_bidirectional(&mut stream, &mut tcp).await;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::display::DisplayConfig;

    fn desktop(ready: bool) -> (State, tempfile::TempDir) {
        let dir = tempfile::tempdir().expect("tempdir");
        let path = dir.path().join("display");
        std::fs::write(&path, if ready { "ready\n" } else { "starting\n" }).expect("write");
        let mut st = State::new(1 << 20).with_display(Some(DisplayConfig {
            width: 1280,
            height: 800,
        }));
        st.display_state = path;
        (st, dir)
    }

    #[test]
    fn only_vnc_is_a_target() {
        let (st, _dir) = desktop(true);
        for bad in ["", "ssh", "127.0.0.1:22", "VNC", "vnc "] {
            let err = check(&Tunnel { target: bad.into() }, &st).expect_err(bad);
            assert_eq!(err.code, ErrorCode::InvalidArgument, "{bad:?}");
        }
        assert!(
            check(
                &Tunnel {
                    target: TARGET.into()
                },
                &st
            )
            .is_ok()
        );
    }

    #[test]
    fn needs_a_ready_display() {
        let headless = State::new(1 << 20);
        let req = Tunnel {
            target: TARGET.into(),
        };
        assert_eq!(
            check(&req, &headless).expect_err("headless").code,
            ErrorCode::Unavailable
        );
        let (starting, _dir) = desktop(false);
        assert_eq!(
            check(&req, &starting).expect_err("starting").code,
            ErrorCode::Unavailable
        );
    }

    #[tokio::test]
    async fn rejected_tunnel_reports_an_error() {
        let st = std::sync::Arc::new(State::new(1 << 20));
        let replies = crate::server::testutil::roundtrip(
            st,
            Kind::Tunnel(Tunnel {
                target: "ssh".into(),
            }),
        )
        .await;
        assert!(
            matches!(replies.as_slice(), [Kind::Error(e)] if e.code == i32::from(ErrorCode::InvalidArgument)),
            "{replies:?}"
        );
    }
}
