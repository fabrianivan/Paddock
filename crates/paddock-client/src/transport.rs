//! The local socket.
//!
//! On Unix this is a Unix domain socket at a filesystem path, readable only
//! by its owner. On Windows the same `path` is a named pipe such as
//! `\\.\pipe\paddock-core-server-alice`. Callers never need to know which.

use interprocess::local_socket::{
    prelude::*, GenericFilePath, ListenerOptions, Name, Stream,
};
use std::io::{self, Read, Write};
use std::sync::Arc;

pub use interprocess::local_socket::Listener;

/// One connection. Clones share the same socket, so one thread can read
/// while another writes. The socket closes when the last clone is dropped.
#[derive(Clone)]
pub struct Conn(Arc<Stream>);

impl Read for Conn {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        (&*self.0).read(buf)
    }
}

impl Write for Conn {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        (&*self.0).write(buf)
    }

    fn flush(&mut self) -> io::Result<()> {
        (&*self.0).flush()
    }
}

impl From<Stream> for Conn {
    fn from(stream: Stream) -> Self {
        Conn(Arc::new(stream))
    }
}

fn name(path: &str) -> io::Result<Name<'_>> {
    path.to_fs_name::<GenericFilePath>()
}

/// Connects to whatever listens at `path`.
pub fn connect(path: &str) -> io::Result<Conn> {
    Ok(Conn::from(Stream::connect(name(path)?)?))
}

/// True if something is accepting connections at `path`.
pub fn is_live(path: &str) -> bool {
    connect(path).is_ok()
}

/// Starts listening at `path`.
///
/// Fails with `AddrInUse` if another daemon already answers there. A socket
/// file left behind by a daemon that died is replaced.
pub fn listen(path: &str) -> io::Result<Listener> {
    if is_live(path) {
        return Err(io::Error::new(
            io::ErrorKind::AddrInUse,
            format!("a daemon is already listening on {path}"),
        ));
    }
    prepare(path)?;
    let listener = ListenerOptions::new().name(name(path)?).create_sync()?;
    restrict(path)?;
    Ok(listener)
}

#[cfg(unix)]
fn prepare(path: &str) -> io::Result<()> {
    use std::os::unix::fs::{DirBuilderExt, PermissionsExt};
    let path = std::path::Path::new(path);
    if let Some(parent) = path.parent().filter(|p| !p.as_os_str().is_empty()) {
        if !parent.exists() {
            std::fs::DirBuilder::new().recursive(true).mode(0o700).create(parent)?;
            std::fs::set_permissions(parent, std::fs::Permissions::from_mode(0o700))?;
        }
    }
    match std::fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(e),
    }
}

#[cfg(unix)]
fn restrict(path: &str) -> io::Result<()> {
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(path, std::fs::Permissions::from_mode(0o600))
}

#[cfg(not(unix))]
fn prepare(_path: &str) -> io::Result<()> {
    Ok(())
}

#[cfg(not(unix))]
fn restrict(_path: &str) -> io::Result<()> {
    // A named pipe gets the default security descriptor: full control for
    // the creating user and LocalSystem, read for Everyone. See
    // docs/architecture.md for the open item on tightening this.
    Ok(())
}

/// Removes the socket file when the daemon stops. No-op on Windows, where
/// pipes vanish with their last handle.
pub fn cleanup(path: &str) {
    #[cfg(unix)]
    {
        let _ = std::fs::remove_file(path);
    }
    #[cfg(not(unix))]
    {
        let _ = path;
    }
}

/// Blocks until the next client connects.
pub fn accept(listener: &Listener) -> io::Result<Conn> {
    listener.accept().map(Conn::from)
}
