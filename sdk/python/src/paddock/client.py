from __future__ import annotations

import asyncio
import http.client
import io
import json
import os
import socket
import sys
from collections.abc import AsyncIterator, Iterator, Mapping, Sequence
from pathlib import Path
from typing import Any
from urllib.parse import quote, urlencode, urlsplit

from .models import Event, Image, Instance


class EngineError(RuntimeError):
    """The paddock Engine rejected a request."""


class _UnixHTTPConnection(http.client.HTTPConnection):
    def __init__(self, socket_path: str) -> None:
        super().__init__("paddock")
        self._socket_path = socket_path

    def connect(self) -> None:
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.connect(self._socket_path)


if sys.platform == "win32":
    import pywintypes
    import win32file
    import win32pipe


class _PipeReader(io.RawIOBase):
    def __init__(self, handle: Any) -> None:
        self._handle = handle

    def readable(self) -> bool:
        return True

    def readinto(self, buffer: bytearray) -> int:
        try:
            _, data = win32file.ReadFile(self._handle, len(buffer))
        except pywintypes.error as error:
            if error.winerror in {109, 232}:  # broken pipe / no data
                return 0
            raise OSError(error.winerror, error.strerror) from error
        buffer[: len(data)] = data
        return len(data)


class _NamedPipeSocket:
    def __init__(self, path: str) -> None:
        win32pipe.WaitNamedPipe(path, 5000)
        self._handle = win32file.CreateFile(
            path,
            win32file.GENERIC_READ | win32file.GENERIC_WRITE,
            0,
            None,
            win32file.OPEN_EXISTING,
            0,
            None,
        )

    def sendall(self, data: bytes) -> None:
        win32file.WriteFile(self._handle, data)

    def makefile(self, mode: str, buffering: int | None = None) -> io.BufferedReader:
        del mode, buffering
        return io.BufferedReader(_PipeReader(self._handle))

    def close(self) -> None:
        if self._handle is not None:
            win32file.CloseHandle(self._handle)
            self._handle = None


class _NamedPipeHTTPConnection(http.client.HTTPConnection):
    def __init__(self, endpoint: str) -> None:
        super().__init__("paddock")
        suffix = endpoint.removeprefix("npipe://").removeprefix("//./pipe/").lstrip("/\\")
        self._pipe_path = rf"\\.\pipe\{suffix}"

    def connect(self) -> None:
        if sys.platform != "win32":
            raise OSError("named pipes are only available on Windows")
        self.sock = _NamedPipeSocket(self._pipe_path)  # type: ignore[assignment]


def default_host() -> str:
    configured = os.environ.get("PADDOCK_HOST")
    if configured:
        return configured
    if sys.platform == "win32":
        return "npipe:////./pipe/paddock_engine"
    runtime = os.environ.get("XDG_RUNTIME_DIR") or f"/tmp/paddock-{os.getuid()}"
    return f"unix://{runtime}/paddock.sock"


class Client:
    """Synchronous paddock Engine client.

    TCP, Unix-domain socket, and Windows named-pipe endpoints are supported.
    """

    def __init__(self, host: str | None = None) -> None:
        self.host = host or default_host()

    def run(
        self,
        image: Image,
        *,
        name: str,
        cwd: str | os.PathLike[str] | None = None,
        environment: Mapping[str, str] | None = None,
        mcp_servers: Sequence[Mapping[str, Any]] | None = None,
    ) -> Instance:
        return self._create("", image, name, cwd, None, environment, mcp_servers)

    def resume(
        self,
        image: Image,
        *,
        name: str,
        session: str,
        cwd: str | os.PathLike[str] | None = None,
        environment: Mapping[str, str] | None = None,
        mcp_servers: Sequence[Mapping[str, Any]] | None = None,
    ) -> Instance:
        return self._create("resume", image, name, cwd, session, environment, mcp_servers)

    def load(
        self,
        image: Image,
        *,
        name: str,
        session: str,
        cwd: str | os.PathLike[str] | None = None,
        environment: Mapping[str, str] | None = None,
        mcp_servers: Sequence[Mapping[str, Any]] | None = None,
    ) -> Iterator[Event]:
        body = self._create_body(image, name, cwd, session, environment, mcp_servers)
        return self._stream("POST", "/instances/load", body)

    def ps(self) -> list[Instance]:
        response = self._request("GET", "/instances")
        try:
            self._check(response)
            return [Instance.from_dict(item) for item in json.load(response)]
        finally:
            response.close()

    def exec(self, name: str, frame: Mapping[str, Any]) -> Iterator[Event]:
        return self._stream("POST", f"/instances/{quote(name, safe='')}/exec", dict(frame))

    def logs(self, name: str, *, tail: int | None = None, follow: bool = False) -> Iterator[Event]:
        query: dict[str, str] = {"follow": str(follow).lower()}
        if tail is not None:
            query["tail"] = str(tail)
        path = f"/instances/{quote(name, safe='')}/logs?{urlencode(query)}"
        return self._stream("GET", path)

    def stop(self, name: str) -> None:
        response = self._request("POST", f"/instances/{quote(name, safe='')}/stop")
        try:
            self._check(response)
        finally:
            response.close()

    def _create(
        self,
        mode: str,
        image: Image,
        name: str,
        cwd: str | os.PathLike[str] | None,
        session: str | None,
        environment: Mapping[str, str] | None,
        mcp_servers: Sequence[Mapping[str, Any]] | None = None,
    ) -> Instance:
        body = self._create_body(image, name, cwd, session, environment, mcp_servers)
        path = "/instances" + (f"/{mode}" if mode else "")
        response = self._request("POST", path, body)
        try:
            self._check(response)
            return Instance.from_dict(json.load(response))
        finally:
            response.close()

    @staticmethod
    def _create_body(
        image: Image,
        name: str,
        cwd: str | os.PathLike[str] | None,
        session: str | None,
        environment: Mapping[str, str] | None,
        mcp_servers: Sequence[Mapping[str, Any]] | None = None,
    ) -> dict[str, Any]:
        body: dict[str, Any] = {
            "name": name,
            "image": image,
            "cwd": str(Path(cwd or os.getcwd()).resolve()),
        }
        if session:
            body["sessionId"] = session
        if environment:
            body["environment"] = dict(environment)
        if mcp_servers:
            body["mcpServers"] = [dict(server) for server in mcp_servers]
        return body

    def _stream(self, method: str, path: str, body: Any | None = None) -> Iterator[Event]:
        response = self._request(method, path, body)
        try:
            self._check(response)
            while line := response.readline():
                if line.strip():
                    yield Event.from_dict(json.loads(line))
        finally:
            response.close()

    def _request(self, method: str, path: str, body: Any | None = None) -> http.client.HTTPResponse:
        data = None if body is None else json.dumps(body, separators=(",", ":")).encode()
        headers = {"Accept": "application/json, application/x-ndjson"}
        if data is not None:
            headers["Content-Type"] = "application/json"
        connection = self._connection()
        connection.request(method, "/v1" + path, body=data, headers=headers)
        return connection.getresponse()

    def _connection(self) -> http.client.HTTPConnection:
        if self.host.startswith("unix://"):
            return _UnixHTTPConnection(self.host.removeprefix("unix://"))
        if self.host.startswith("npipe://"):
            return _NamedPipeHTTPConnection(self.host)
        endpoint = self.host.removeprefix("tcp://")
        parsed = urlsplit("//" + endpoint)
        return http.client.HTTPConnection(parsed.hostname, parsed.port)

    @staticmethod
    def _check(response: http.client.HTTPResponse) -> None:
        if response.status < 400:
            return
        data = response.read()
        try:
            message = json.loads(data).get("message")
        except (json.JSONDecodeError, AttributeError):
            message = data.decode(errors="replace")
        raise EngineError(f"paddock Engine returned {response.status}: {message or response.reason}")


class AsyncClient:
    """Async facade over :class:`Client`, including async event iterators."""

    def __init__(self, host: str | None = None) -> None:
        self._client = Client(host)

    async def run(self, *args: Any, **kwargs: Any) -> Instance:
        return await asyncio.to_thread(self._client.run, *args, **kwargs)

    async def resume(self, *args: Any, **kwargs: Any) -> Instance:
        return await asyncio.to_thread(self._client.resume, *args, **kwargs)

    async def ps(self) -> list[Instance]:
        return await asyncio.to_thread(self._client.ps)

    async def stop(self, name: str) -> None:
        await asyncio.to_thread(self._client.stop, name)

    async def exec(self, name: str, frame: Mapping[str, Any]) -> AsyncIterator[Event]:
        iterator = self._client.exec(name, frame)
        while True:
            item = await asyncio.to_thread(next, iterator, None)
            if item is None:
                return
            yield item

    async def load(self, *args: Any, **kwargs: Any) -> AsyncIterator[Event]:
        iterator = self._client.load(*args, **kwargs)
        while True:
            item = await asyncio.to_thread(next, iterator, None)
            if item is None:
                return
            yield item

    async def logs(self, name: str, *, tail: int | None = None, follow: bool = False) -> AsyncIterator[Event]:
        iterator = self._client.logs(name, tail=tail, follow=follow)
        while True:
            item = await asyncio.to_thread(next, iterator, None)
            if item is None:
                return
            yield item
