"""The platform's module for a Python function on warp: Request, Response and
Headers, in the shape of Cloudflare's Python Workers.

    from tau import Response

    async def on_fetch(request):
        return Response(f"{request.method} {await request.text()}")
"""

import sys as _sys

__all__ = ["Headers", "Request", "Response"]


class Headers:
    """Header names are case-insensitive and kept lower-cased; a name may
    repeat, and get() joins its values as fetch's Headers does."""

    def __init__(self, init=None):
        self._items = []
        if init is None:
            return
        if isinstance(init, (Headers, dict)):
            init = init.items()
        for name, value in init:
            self.append(name, value)

    def append(self, name, value):
        self._items.append((str(name).lower(), str(value)))

    def set(self, name, value):
        self.delete(name)
        self.append(name, value)

    def delete(self, name):
        name = str(name).lower()
        self._items = [(n, v) for n, v in self._items if n != name]

    def get(self, name, default=None):
        values = self.get_all(name)
        return ", ".join(values) if values else default

    def get_all(self, name):
        name = str(name).lower()
        return [v for n, v in self._items if n == name]

    def has(self, name):
        return bool(self.get_all(name))

    def items(self):
        return list(self._items)

    def keys(self):
        return [n for n, _ in self._items]

    def values(self):
        return [v for _, v in self._items]

    def __contains__(self, name):
        return self.has(name)

    def __getitem__(self, name):
        value = self.get(name)
        if value is None:
            raise KeyError(name)
        return value

    def __setitem__(self, name, value):
        self.set(name, value)

    def __delitem__(self, name):
        self.delete(name)

    def __iter__(self):
        return iter(self._items)

    def __len__(self):
        return len(self._items)

    def __repr__(self):
        return f"Headers({self._items!r})"


class Request:
    """The request being served. Its body is read with await, as in Workers."""

    def __init__(self, method, url, headers, body):
        self.method = method
        self.url = url
        self.headers = Headers(headers)
        self._body = body

    async def bytes(self):
        return self._body

    async def text(self):
        return self._body.decode("utf-8", "replace").removeprefix("﻿")

    async def json(self):
        import json

        return json.loads(await self.text())


class Response:
    """What a handler answers. A str body is UTF-8, and a body of any other type
    than bytes is refused."""

    def __init__(self, body=None, status=200, headers=None):
        self.status = int(status)
        self.headers = Headers(headers)
        if body is None:
            self.body = b""
        elif isinstance(body, str):
            self.body = body.encode("utf-8")
            if "content-type" not in self.headers:
                self.headers.set("content-type", "text/plain;charset=UTF-8")
        elif isinstance(body, (bytes, bytearray, memoryview)):
            self.body = bytes(body)
        else:
            raise TypeError(f"a Response body is str or bytes, not {type(body).__name__}")

    @classmethod
    def json(cls, data, status=200, headers=None):
        import json

        r = cls(json.dumps(data), status, headers)
        r.headers.set("content-type", "application/json")
        return r

    @classmethod
    def redirect(cls, url, status=302):
        return cls(None, status, {"location": url})


def _run(awaitable):
    """Drives a coroutine to its end. Nothing here runs an event loop, so an
    await that needs one is refused rather than left hanging."""
    steps = awaitable.__await__()
    try:
        while True:
            waiting = steps.send(None)
            if waiting is not None:
                steps.close()
                raise RuntimeError("the handler awaited something that needs an event loop, which this tier does not run")
    except StopIteration as done:
        return done.value


def _bind(handler):
    """The dispatcher Go calls for one request: the method, the URL, the header
    names and values in turn, and the body. It answers the status, the header
    names and values in turn, and the body."""
    if not callable(handler):
        raise TypeError(f"the handler is a {type(handler).__name__}, not a function")

    def serve(method, url, flat, body):
        try:
            return dispatch(method, url, flat, body)
        finally:
            _sys.stdout.flush()
            _sys.stderr.flush()

    def dispatch(method, url, flat, body):
        request = Request(method, url, zip(flat[0::2], flat[1::2]), body)
        answer = handler(request)
        if hasattr(answer, "__await__"):
            answer = _run(answer)
        if not isinstance(answer, Response):
            raise TypeError(f"the handler answered a {type(answer).__name__}, not a Response")
        out = []
        for name, value in answer.headers:
            out += [name, value]
        return answer.status, out, answer.body

    _sys.stdout.flush()
    _sys.stderr.flush()
    return serve
