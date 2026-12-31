"""The egress proxy, driven with in-memory streams (no sockets needed)."""

from __future__ import annotations

import asyncio

import pytest

from alchemica import egress
from alchemica.egress import EgressProxy, is_public


class Writer:
    def __init__(self) -> None:
        self.data = bytearray()
        self.closed = False

    def write(self, b: bytes) -> None:
        self.data += b

    async def drain(self) -> None:
        return None

    def close(self) -> None:
        self.closed = True

    def write_eof(self) -> None:
        return None


def reader(data: bytes, eof: bool = True) -> asyncio.StreamReader:
    r = asyncio.StreamReader()
    r.feed_data(data)
    if eof:
        r.feed_eof()
    return r


def resolver(table: dict[str, list[str]]):
    async def resolve(host: str, port: int) -> list[str]:
        if host not in table:
            raise OSError("NXDOMAIN")
        return table[host]
    return resolve


async def ask(proxy: EgressProxy, request: bytes) -> bytes:
    w = Writer()
    await proxy.handle(reader(request), w)  # type: ignore[arg-type]
    return bytes(w.data)


ALLOW = ["pypi.org", "registry.npmjs.org", "*.githubusercontent.com"]


@pytest.mark.parametrize(
    "request_line, dns, status, why",
    [
        (b"CONNECT evil.test:443 HTTP/1.1", {}, b"403", b"not on the allowlist"),
        (b"CONNECT pypi.org:22 HTTP/1.1", {}, b"403", b"port 22"),
        (b"CONNECT pypi.org:443 HTTP/1.1", {"pypi.org": ["10.1.2.3"]}, b"403", b"internal address"),
        (b"CONNECT registry.npmjs.org:443 HTTP/1.1", {"registry.npmjs.org": ["169.254.169.254"]}, b"403", b"internal address"),
        (b"GET http://pypi.org/simple/ HTTP/1.1", {}, b"405", b"only HTTPS"),
        (b"CONNECT pypi.org:443 HTTP/1.1", {}, b"502", b"can't resolve"),
    ],
)
async def test_refusals(request_line: bytes, dns: dict, status: bytes, why: bytes) -> None:
    proxy = EgressProxy(ALLOW, resolver=resolver(dns))
    out = await ask(proxy, request_line + b"\r\nHost: x\r\n\r\n")
    assert out.startswith(b"HTTP/1.1 " + status) and why in out
    assert proxy.denied


async def test_allowed_tunnel_connects_to_the_checked_address(monkeypatch: pytest.MonkeyPatch) -> None:
    upstream_out = Writer()
    dialed: list[tuple[str, int]] = []

    async def fake_open(host: str, port: int):
        dialed.append((host, port))
        return reader(b"pong"), upstream_out

    monkeypatch.setattr(egress.asyncio, "open_connection", fake_open)
    proxy = EgressProxy(ALLOW, resolver=resolver({"objects.githubusercontent.com": ["10.0.0.9", "185.199.108.133"]}))
    client_out = Writer()
    await proxy.handle(reader(b"CONNECT objects.githubusercontent.com:443 HTTP/1.1\r\nHost: x\r\n\r\nping"), client_out)  # type: ignore[arg-type]
    assert dialed == [("185.199.108.133", 443)]  # the public address it checked, never the private one
    assert bytes(client_out.data) == b"HTTP/1.1 200 Connection Established\r\n\r\npong"
    assert bytes(upstream_out.data) == b"ping"


def test_address_classes() -> None:
    for ip in ("10.0.0.1", "172.16.5.4", "192.168.1.1", "127.0.0.1", "169.254.169.254", "::1", "fc00::1", "fe80::1", "0.0.0.0"):
        assert not is_public(ip), ip
    for ip in ("8.8.8.8", "151.101.0.223", "2606:4700::1111"):
        assert is_public(ip), ip
    p = EgressProxy(["pypi.org", "*.example.com"])
    assert p.allows("PyPI.org.") and p.allows("a.b.example.com") and not p.allows("example.com.evil.test") and not p.allows("notpypi.org")
