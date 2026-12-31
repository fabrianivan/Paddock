"""The egress proxy: the only way out of a job container, and only to allowed hosts.

Job containers sit on an internal Docker network with no route to the internet. Their
HTTPS_PROXY points here. This proxy:
- only tunnels HTTPS (CONNECT to port 443), never plain HTTP;
- only to hosts on the allowlist (exact names, or `*.example.com` suffixes);
- resolves the host itself and refuses private, loopback, link-local and other internal
  addresses (company networks, cloud metadata at 169.254.169.254), then connects to the exact
  address it checked, so DNS tricks can't redirect the tunnel.

Run it with `alchemica egress-proxy` on both the job network and the outside network.
"""

from __future__ import annotations

import asyncio
import ipaddress
import logging
import socket
from collections.abc import Awaitable, Callable

log = logging.getLogger("alchemica.egress")

Resolver = Callable[[str, int], Awaitable[list[str]]]


async def _resolve(host: str, port: int) -> list[str]:
    infos = await asyncio.get_running_loop().getaddrinfo(host, port, type=socket.SOCK_STREAM)
    return list(dict.fromkeys(info[4][0] for info in infos))


def is_public(ip: str) -> bool:
    addr = ipaddress.ip_address(ip)
    return not (addr.is_private or addr.is_loopback or addr.is_link_local or addr.is_multicast
                or addr.is_reserved or addr.is_unspecified or getattr(addr, "is_site_local", False))


class EgressProxy:
    def __init__(self, allow: list[str], resolver: Resolver | None = None, allow_private: bool = False, ports: tuple[int, ...] = (443,)):
        self.exact = {h.lower().strip() for h in allow if not h.startswith("*.")}
        self.suffixes = tuple(h.lower().strip()[1:] for h in allow if h.startswith("*."))
        self.resolver = resolver or _resolve
        self.allow_private = allow_private  # tests only
        self.ports = ports
        self.denied: list[str] = []

    def allows(self, host: str) -> bool:
        host = host.lower().rstrip(".")
        return host in self.exact or host.endswith(self.suffixes)

    async def handle(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        upstream_writer: asyncio.StreamWriter | None = None
        try:
            request_line = (await asyncio.wait_for(reader.readline(), 30)).decode("latin-1").strip()
            while (await asyncio.wait_for(reader.readline(), 30)) not in (b"\r\n", b"\n", b""):
                pass  # skip headers
            parts = request_line.split()
            if len(parts) != 3 or parts[0].upper() != "CONNECT":
                return await self._refuse(writer, 405, "only HTTPS (CONNECT) is allowed", request_line)
            host, _, port_text = parts[1].rpartition(":")
            host = host.strip("[]")
            if not port_text.isdigit() or int(port_text) not in self.ports:
                return await self._refuse(writer, 403, f"port {port_text} not allowed", parts[1])
            if not self.allows(host):
                return await self._refuse(writer, 403, f"{host} is not on the allowlist", parts[1])
            try:
                addresses = await self.resolver(host, int(port_text))
            except OSError:
                return await self._refuse(writer, 502, f"can't resolve {host}", parts[1])
            usable = [a for a in addresses if self.allow_private or is_public(a)]
            if not usable:
                return await self._refuse(writer, 403, f"{host} resolves to an internal address", parts[1])
            upstream_reader, upstream_writer = await asyncio.wait_for(asyncio.open_connection(usable[0], int(port_text)), 15)
            writer.write(b"HTTP/1.1 200 Connection Established\r\n\r\n")
            await writer.drain()
            await asyncio.gather(_pipe(reader, upstream_writer), _pipe(upstream_reader, writer))
        except (asyncio.TimeoutError, ConnectionError, OSError):
            pass
        finally:
            for w in (writer, upstream_writer):
                if w is not None:
                    w.close()

    async def _refuse(self, writer: asyncio.StreamWriter, status: int, why: str, target: str) -> None:
        self.denied.append(target)
        log.warning("egress denied %s: %s", target, why)
        body = f"alchemica egress proxy: {why}\n".encode()
        writer.write(f"HTTP/1.1 {status} Blocked\r\nContent-Length: {len(body)}\r\nConnection: close\r\n\r\n".encode() + body)
        await writer.drain()

    async def serve(self, host: str = "0.0.0.0", port: int = 3128) -> asyncio.base_events.Server:
        return await asyncio.start_server(self.handle, host, port)


async def _pipe(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while data := await reader.read(65536):
            writer.write(data)
            await writer.drain()
    except (ConnectionError, OSError):
        pass
    finally:
        try:
            writer.write_eof()
        except (OSError, RuntimeError):
            pass
