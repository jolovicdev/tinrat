import asyncio
import inspect
import json
import logging
import random
import secrets
from copy import deepcopy
from dataclasses import dataclass
from functools import reduce
from operator import getitem

from websockets.asyncio.client import connect
from websockets.exceptions import WebSocketException


CHECK_EVERY = 40


class Error(Exception):
    """The server refused a request, or the client is closed. The code tells which, because the text may change.
    It is None for a mistake in the request."""

    def __init__(self, text, code=None, path=None):
        super().__init__(text)
        self.code = code
        self.path = path  # where a batch found something unexpected


class Tinrat:
    """A connection that comes back by itself. Use it with `async with`.

    token is a function, plain or async, that returns a fresh token.
    """

    def __init__(self, url, token):
        self._url = url
        self._token = token
        self._session = secrets.token_hex(16)
        self._user = None  # whom the server last knew us as
        self._out = None  # texts to send, while the server is listening
        self._closed = None  # the reason, once there is one
        self._tries = 0
        self._alive = False  # whether anything came in since the last _expect
        self._last_id = 0
        self._asked = {}  # id -> _Asked without a reply, oldest first
        self._watches = {}  # id -> _Watch
        self._owned = {}  # path -> text that sets the field again if the server lost it

    async def __aenter__(self):
        self._task = asyncio.create_task(self._run())
        return self

    async def __aexit__(self, *_):
        self._close(Error("closed", "closed"))
        self._task.cancel()
        await asyncio.gather(self._task, return_exceptions=True)

    async def get(self, path, **query):
        query = json.loads(json.dumps(query))  # the caller may change theirs before the reply is in
        reply = await self._ask(dict(do="get", path=path, **query))
        return reply["value"] if "value" in reply else _sorted(reply["result"], query)

    async def set(self, path, value, while_connected=False):
        """Replaces what is at the path. Returns the revision the save is in, like every save."""
        message = dict(do="set", path=path, value=value, whileConnected=while_connected)
        restore = _encode(id=self._next_id(), restore=True, **message) if while_connected else None
        return (await self._ask(message, restore))["rev"]

    async def update(self, path, value):
        return (await self._ask(dict(do="update", path=path, value=value)))["rev"]

    async def delete(self, path):
        return (await self._ask(dict(do="delete", path=path)))["rev"]

    async def batch(self, saves, expect=None):
        """Makes all the saves or none, each of them like dict(do="set", path=path, value=value).
        expect maps paths to the values they must still have, or None for nothing. If one doesn't,
        nothing is saved, the error's code is "unexpected" and its path says which."""
        saves = [dict(save) for save in saves]  # the caller may change theirs before the reply is in
        return (await self._ask(dict(do="batch", saves=saves, expect=dict(expect or {}))))["rev"]

    async def watch(self, path, **query):
        """Yields the full result now and after changes: a dict of cards for a folder,
        the value itself for a card or field. A slow reader skips to the newest result."""
        if self._closed:
            raise Error(str(self._closed), self._closed.code)
        id = self._next_id()
        watch = _Watch(_encode(id=id, do="watch", path=path, **query))
        self._expect()
        self._watches[id] = watch
        self._send(watch.text)
        try:
            while True:
                await watch.changed.wait()
                watch.changed.clear()
                if watch.error:
                    raise watch.error
                yield deepcopy(watch.result)  # the next result builds on ours
        finally:
            if self._watches.pop(id, None):
                self._send(_encode(id=id, do="unwatch"))

    def _next_id(self):
        self._last_id += 1
        return self._last_id

    async def _ask(self, message, restore=None):
        if self._closed:
            raise Error(str(self._closed), self._closed.code)
        id = self._next_id()
        text = _encode(id=id, **message)
        if message["do"] == "get":
            self._expect()
        reply = asyncio.get_running_loop().create_future()
        self._asked[id] = _Asked(message, text, restore, reply, sent=bool(self._out))
        self._send(text)
        return await reply

    def _saved(self, asked, reply):
        """Keeps _owned the same as what the server holds for this session."""
        for path in reply.get("released", ()):
            self._release(path)
        if asked.message["do"] not in ("set", "delete") or "card" in reply:
            return
        path = asked.message["path"]
        self._release(path)
        if asked.restore:
            self._owned[path] = asked.restore

    def _release(self, path):
        for owned in [p for p in self._owned if _inside(p, path)]:
            del self._owned[owned]

    def _send(self, text):
        if self._out:
            self._out.put_nowait(text)

    def _close(self, reason):
        if self._closed:
            return
        self._closed = reason
        self._fail_asked(reason)
        for watch in self._watches.values():
            watch.fail(reason)
        self._watches.clear()

    def _fail_asked(self, reason):
        for asked in self._asked.values():
            if not asked.reply.done():
                asked.reply.set_exception(_maybe_saved() if asked.sent and asked.message["do"] != "get" else reason)
        self._asked.clear()

    async def _run(self):
        while not self._closed:
            try:
                await self._talk()
            except (OSError, WebSocketException):
                pass
            except Exception:
                logging.getLogger("tinrat").exception("connection failed")
            self._out = None
            # Random, so that clients don't all come back at once after a server restart.
            await asyncio.sleep(random.random() * min(60, 2**self._tries) / 2)
            self._tries += 1

    async def _hello(self):
        token = self._token()
        if inspect.isawaitable(token):
            token = await token
        return _encode(id=0, do="hello", token=token, session=self._session)

    async def _renew(self, expires_in):
        """A new token on the same connection keeps the watches going. If this fails, the token expires
        and the client connects again."""
        await asyncio.sleep(max(1, expires_in / 1000 * 0.8))
        try:
            self._send(await self._hello())
        except Exception:
            logging.getLogger("tinrat").exception("no token")

    async def _check(self, socket):
        """Notices a connection that died without a word, by asking for something small now and then."""
        self._quiet = 0  # checks since the last message
        # A big result on a slow line only counts once all of it is here.
        while self._quiet < (8 if self._alive and self._loading() else 1):
            self._quiet += 1
            self._probe()
            await asyncio.sleep(CHECK_EVERY)
        socket.transport.abort()

    def _probe(self):
        self._send(_encode(id=self._next_id(), do="unwatch"))

    def _expect(self):
        """Goes before a request with a possibly big answer. The probe shows whether the connection still
        works, because only then it is worth waiting long for the rest."""
        if not self._loading():
            self._alive = False
            self._probe()

    def _loading(self):
        return any(a.message["do"] == "get" and not a.reply.done() for a in self._asked.values()) or any(
            watch.waiting for watch in self._watches.values()
        )

    async def _talk(self):
        hello = await self._hello()
        # A full queue would make it stop reading, and then it never sees that the server hung up.
        # Its pings give up on a slow line, so _check does that job.
        async with connect(self._url, max_size=None, max_queue=None, close_timeout=1, ping_interval=None) as socket:
            await socket.send(hello)
            reply = json.loads(await asyncio.wait_for(socket.recv(), CHECK_EVERY))
            if reply.get("error") == "token expired":
                return
            if "error" in reply:
                return self._close(_failure(reply))
            # What one user asked for must not be done in the name of another.
            if self._user not in (None, reply["user"]):
                self._fail_asked(Error("the user changed", "user-changed"))
                self._owned.clear()
            self._user = reply["user"]
            self._tries = 0
            self._out = asyncio.Queue()
            self._alive = False
            self._probe()
            self._give_up()
            # Forget what the caller gave up on.
            self._asked = {id: asked for id, asked in self._asked.items() if not asked.reply.done()}
            # Unanswered saves go last, because they are newer.
            for text in self._owned.values():
                self._send(text)
            for asked in self._asked.values():
                asked.sent = True
                self._send(asked.text)
            for watch in self._watches.values():
                self._restart(watch)
            writer = asyncio.create_task(_write(socket, self._out))
            renewal = asyncio.create_task(self._renew(reply["expiresIn"]))
            check = asyncio.create_task(self._check(socket))
            try:
                async for text in socket:
                    self._quiet = 0
                    self._alive = True
                    message = json.loads(text)
                    if message.get("error") == "token expired":
                        if refused := self._asked.get(message["id"]):
                            refused.sent = False
                        return
                    if message["id"] != 0:
                        self._receive(message)
                    elif "error" in message:
                        return  # a renewed token can be for another user, and that takes a new connection
                    else:
                        renewal = asyncio.create_task(self._renew(message["expiresIn"]))
            finally:
                writer.cancel()
                renewal.cancel()
                check.cancel()

    def _give_up(self):
        """A batch that expects something may have been saved without a reply. Sent again, it would fail on its
        own changes or do them twice. An older save of the same fields can't be sent again either, or it would
        undo a part. The server ignores the old connection by now, so the app can read what happened."""
        lost = []
        for id, asked in reversed(list(self._asked.items())):
            message = asked.message
            if message["do"] == "get":
                continue
            saves = message.get("saves", [message])
            paths = [str(save.get("path")) for save in saves]
            is_lost = asked.sent and (message.get("expect") or asked.reply.done())  # done means cancelled here
            if not is_lost and not any(
                _inside(path, other) or _inside(other, path) for path in paths for other in lost
            ):
                continue
            lost += paths
            for save, path in zip(saves, paths):
                if save.get("do") == "delete":
                    self._release(path)
            del self._asked[id]
            if not asked.reply.done():
                asked.reply.set_exception(_maybe_saved())

    def _restart(self, watch):
        watch.waiting = True
        self._send(watch.text)

    def _receive(self, message):
        id = message["id"]
        if watch := self._watches.get(id):
            if "error" in message:
                del self._watches[id]
                watch.fail(_failure(message))
            elif "again" in message or not watch.update(message):
                self._restart(watch)
        elif id in self._asked:
            asked = self._asked.pop(id)
            if "error" not in message:
                self._saved(asked, message)
            if asked.reply.done():
                return  # the caller gave up just now
            if "error" in message:
                asked.reply.set_exception(_failure(message))
            else:
                asked.reply.set_result(message)


async def _write(socket, out):
    try:
        while True:
            await socket.send(await out.get())
    except WebSocketException:
        pass  # the reader sees it too


@dataclass
class _Asked:
    message: dict
    text: str
    restore: str | None
    reply: asyncio.Future
    sent: bool


class _Watch:
    def __init__(self, text):
        self.text = text
        self.query = json.loads(text)
        self.changed = asyncio.Event()
        self.waiting = True  # for the first result
        self.result = None
        self.error = None

    def fail(self, error):
        self.error = error
        self.changed.set()

    def update(self, message):
        """Returns False if the watch has to start again to get the right result."""
        if "value" in message:
            self.result = message["value"]
            self.waiting = False
        elif "result" in message:
            self.result = _sorted(message["result"], self.query)
            self.waiting = False
        elif self.waiting:
            return True
        else:
            gone = message.get("gone", ())
            cards = {name: card for name, card in self.result.items() if name not in gone}
            cards |= message.get("cards", {})
            key = _key(self.query)
            desc = bool(self.query.get("desc"))
            items = sorted(cards.items(), key=key, reverse=desc)
            limit = self.query.get("limit")
            if limit and len(self.result) == limit:
                # Past the end of a full list there may be cards the server never sent.
                last = next(reversed(self.result.items()))
                if len(items) < limit or (key(items[limit - 1]) < key(last) if desc else key(items[limit - 1]) > key(last)):
                    return False
            self.result = dict(items[:limit or None])
        self.changed.set()
        return True


def _failure(message):
    return Error(message["error"], message.get("code"), message.get("path"))


def _maybe_saved():
    return Error("no reply came, so this may have been saved", "maybe-saved")


def _inside(path, outer):
    return (path + "/").startswith(outer + "/")


def _encode(**message):
    text = json.dumps(message, allow_nan=False, ensure_ascii=False)
    # The server hangs up on a longer message, and then it would be sent again forever.
    if len(text) > 2**21 or (not text.isascii() and len(text.encode()) > 2**21):
        raise Error("message is over 2 MB", "message-too-big")
    return text


def _sorted(cards, query):
    return dict(sorted(cards.items(), key=_key(query), reverse=bool(query.get("desc"))))


def _key(query):
    """Sorts (name, card) pairs the way the server sorts its keys."""
    where = query.get("where") or ()
    field = query.get("sort") or next((field for field, op, _ in where if op != "=="), None)
    if not field:
        # Without an index the server reads whole paths, where a slash follows the name.
        end = "" if where else "/"
        return lambda item: item[0] + end

    parts = field.split("/")

    def key(item):
        name, card = item
        value = reduce(getitem, parts, card)
        return 0 if isinstance(value, bool) else 2 if isinstance(value, str) else 1, value, name

    return key
