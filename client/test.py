"""Saves, watches and stays online over a connection that keeps dropping. client_test.go runs it."""

import asyncio
import base64
import hashlib
import hmac
import json
import random
import sys
import time
import types
from datetime import UTC, datetime, timedelta

import tinrat
from websockets.asyncio.server import serve

url, secret = sys.argv[1:]
token_life = 2

# The client waits up to 30 seconds before it tries again. That is too long here.
tinrat.random = types.SimpleNamespace(random=lambda: random.random() / 20)


def b64(raw):
    return base64.urlsafe_b64encode(raw).rstrip(b"=")


def token(read=("/",), write=("/",), life=None, user="test"):
    expires = (datetime.now(UTC) + timedelta(seconds=life or token_life)).isoformat()
    body = b64(json.dumps(dict(user=user, read=read, write=write, expires=expires)).encode())
    return (body + b"." + b64(hmac.digest(secret.encode(), body, hashlib.sha256))).decode()


async def async_token():
    return token()


NAMES = ["a", "a-b", "a b", "ab", "10", "9", "\uffee", "😀", "x", "y", "z"]
PARIS = ["city", "==", "Paris"]
QUERIES = [
    ("/users", {}),
    ("/users", dict(limit=3)),
    ("/users", dict(limit=1, desc=True)),
    ("/users", dict(where=[PARIS])),
    ("/users", dict(where=[PARIS], sort="age", limit=2)),
    ("/users", dict(where=[PARIS], sort="age", desc=True, limit=4)),
    ("/users", dict(where=[["age", ">", 20]], limit=5)),
    ("/users/a", {}),
    ("/users/a/address/zip", {}),
]


async def follow(db, path, query, seen, i):
    async for result in db.watch(path, **query):
        seen[i] = result


async def until(check):
    for _ in range(200):
        if await check():
            return
        await asyncio.sleep(0.05)
    raise AssertionError("it never settled")


async def fails(request, error):
    try:
        await request
    except error:
        return
    raise AssertionError(f"expected {error}")


async def refused(request, code):
    try:
        await request
    except tinrat.Error as error:
        assert error.code == code, error
    else:
        raise AssertionError(f"expected {code}")


async def main():
    global token_life
    async with (
        tinrat.Tinrat(url, async_token) as saver,
        tinrat.Tinrat(url, token) as other,
        tinrat.Tinrat(url, lambda: token(["/users/a"], [])) as guest,
        tinrat.Tinrat(url, lambda: "nonsense") as stranger,
        tinrat.Tinrat(url, lambda: token(life=1.5)) as steady,
    ):
        async with tinrat.Tinrat(url, token) as online:
            await online.set("/private/leo/online", True, while_connected=True)
            seen = {}
            watches = [
                asyncio.create_task(follow((saver, other)[i % 2], path, query, seen, i))
                for i, (path, query) in enumerate(QUERIES)
            ]

            model = {}

            async def save(count):
                saves = []
                for _ in range(count):
                    name = random.choice(NAMES)
                    path = "/users/" + name
                    if random.random() < 0.2:
                        model.pop(name, None)
                        saves.append(saver.delete(path))
                    elif random.random() < 0.4 and name in model:
                        age = random.choice([1, 20, 30, "old", "\uffee", "😀", False])
                        model[name] = model[name] | dict(age=age)
                        saves.append(saver.update(path, dict(age=age)))
                    else:
                        model[name] = dict(
                            city=random.choice(["Paris", "Rome"]),
                            age=random.randrange(40),
                            address=dict(zip=random.choice([1, 2])),
                        )
                        saves.append(saver.set(path, model[name]))
                await asyncio.gather(*saves)

            # Every batch counts one up and leaves a note. When a reply got lost, the note tells whether it was saved.
            settling = False
            lost = []

            async def count_up(db, who):
                counted = 0
                while not settling:
                    note = f"/messages/count/{who}-{counted}"
                    while True:
                        n = await db.get("/private/count/n")
                        up = dict(n=(n or 0) + 1)
                        saves = [dict(do="update", path="/private/count", value=up), dict(do="set", path=note, value=up)]
                        try:
                            await db.batch(saves, {"/private/count/n": n, note: None})
                            break
                        except tinrat.Error as error:
                            if error.code == "unexpected":
                                assert error.path == "/private/count/n"
                                continue
                            assert error.code == "maybe-saved", error
                            lost.append(await db.get(note))
                            if lost[-1]:
                                break
                    counted += 1
                return counted

            counters = [asyncio.create_task(count_up(db, i)) for i, db in enumerate((saver, other, saver, other))]

            for _ in range(60):
                await save(20)
                await asyncio.sleep(0.05)
            settling = True
            print("settling", flush=True)
            token_life = 1000

            counted = sum(await asyncio.gather(*counters))
            assert await other.get("/private/count/n") == counted
            assert len(await other.get("/messages/count")) == counted
            assert lost
            await other.delete("/private/count")

            # Reconnecting restarts every watch, which hides mistakes in the updates. Go on without it for a while.
            for _ in range(200):
                await save(1)
                assert await saver.get("/users") == model
                for i, (path, query) in enumerate(QUERIES):
                    want = await saver.get(path, **query)

                    async def settled():
                        if watches[i].done():
                            watches[i].result()
                        same = i in seen and seen[i] == want
                        return same and (not isinstance(want, dict) or list(seen[i]) == list(want))

                    await until(settled)
            for watch in watches:
                watch.cancel()

            calls = []

            async def count():
                async for result in steady.watch("/private/steady"):
                    calls.append(result)

            counting = asyncio.create_task(count())

            async def is_online():
                return await other.get("/private/leo/online") is True

            await until(is_online)

        async def is_gone():
            return await other.get("/private/leo") is None

        await until(is_gone)

        # The token runs out before the last delete, so the client reconnects, well before its session ends.
        token_life = 0.5
        token_time = 0

        async def slow_token():
            await asyncio.sleep(token_time)
            return token()

        async with tinrat.Tinrat(url, slow_token) as brief:
            card = dict(n=1)
            early = asyncio.create_task(brief.set("/private/c", card))
            await asyncio.sleep(0)
            card["n"] = 2
            await early
            assert await brief.get("/private/c") == dict(n=1)

            await brief.set("/private/a/online", True, while_connected=True)
            await brief.update("/private/a", dict(online="away"))
            await brief.set("/private/b/online", True, while_connected=True)
            await brief.delete("/private/b")
            await fails(brief.set("/private/a/online", object()), TypeError)
            await refused(brief.set("/private/a/online", "x" * 3_000_000), "message-too-big")
            await fails(anext(brief.watch("/users", where=[["age", "<", float("inf")]])), ValueError)
            await brief.set("/private/d", dict(text="ж" * 500_000))
            await brief.delete("/private/d")
            await asyncio.sleep(0.6)
            await brief.delete("/private/b")
            assert await brief.get("/private") == dict(a=dict(online="away"), c=dict(n=1))

            # Now the token takes so long that the session ends. What it still holds has to come back, and nothing else.
            await brief.set("/private/d/cursor/x", 1, while_connected=True)
            await brief.set("/private/d/cursor", dict(x=2), while_connected=False)
            await other.delete("/private/d")
            await brief.set("/private/a", dict(city="Rome"))  # keeps the held field
            big = "x" * 1_500_000
            await brief.set("/private/e/online", True, while_connected=True)
            await refused(brief.set("/private/e/online", big, while_connected=True), "card-too-big")
            await brief.set("/private/f/online", True, while_connected=True)
            await asyncio.gather(
                refused(brief.set("/private/f/online", big, while_connected=True), "card-too-big"),
                brief.delete("/private/f/online"),
            )
            token_time = 1.5
            await asyncio.sleep(0.6)
            await brief.delete("/private/b")
            assert await brief.get("/private") == dict(
                a=dict(city="Rome", online=True), c=dict(n=1), e=dict(online=True)
            )

            cards = await anext(brief.watch("/private"))
            assert list(cards) == ["a", "c", "e"]
        token_life = 1000

        # The token was renewed a few times by now, and the watch never had to start again.
        assert calls == [None]
        counting.cancel()

        # A save that is cancelled before it is sent never happens.
        token_time = 0.5
        async with tinrat.Tinrat(url, slow_token) as late:
            save = asyncio.create_task(late.set("/private/never/online", True, while_connected=True))
            await asyncio.sleep(0.1)
            save.cancel()
            await late.set("/private/after", dict(n=1))
            assert await late.get("/private/never") is None

        watch = other.watch("/private")
        (await anext(watch)).clear()
        await other.set("/private/e", dict(n=1))
        assert "c" in await anext(watch)

        # What the app does with its cards or its query is no business of the client.
        newest = []
        where = [["age", "<", 0]]

        async def mess():
            async for cards in other.watch("/users", where=where, limit=2):
                newest[:] = cards
                for card in cards.values():
                    card["age"] = "changed"

        messing = asyncio.create_task(mess())
        await asyncio.sleep(0)
        where.clear()
        for name, age in [("m2", -5), ("m1", -4), ("m3", -3), ("m0", -6)]:
            await saver.set("/users/" + name, dict(age=age))

        async def newest_is(*names):
            async def check():
                return newest == list(names)

            await until(check)

        await newest_is("m0", "m2")
        await saver.delete("/users/m0")
        await saver.delete("/users/m2")
        await newest_is("m1", "m3")
        messing.cancel()
        assert "m1" in await other.get("/users", where=None)

        # Many watches ending at once must not hold up the new connection.
        failing = []

        def unreliable_token():
            failing.append(len(failing) == 1)
            if failing[-1]:
                raise OSError("no token right now")
            return token(life=1.5)

        async with tinrat.Tinrat(url, unreliable_token) as many:
            await many.set("/private/many/online", True, while_connected=True)
            watches = [asyncio.create_task(anext(many.watch("/users", limit=n + 1))) for n in range(20)]
            for watch in watches:
                await watch
            idle = [asyncio.create_task(follow(many, "/users", dict(limit=n + 1), {}, n)) for n in range(20)]
            await asyncio.sleep(2)
            started = time.monotonic()
            await many.get("/users/a")
            assert time.monotonic() - started < 3
            for task in idle:
                task.cancel()

        # The second token is for another user, so the client connects again and asks for a third.
        tokens = 0
        switched = asyncio.Event()

        async def changing_token():
            nonlocal tokens
            tokens += 1
            if tokens == 3:
                switched.set()
                await asyncio.sleep(0.1)
            return token(life=1.5, user="one" if tokens == 1 else "two")

        async with tinrat.Tinrat(url, changing_token) as changing:
            await changing.set("/private/one/online", True, while_connected=True)
            await switched.wait()
            await refused(changing.set("/private/late", dict(n=1)), "user-changed")
            await changing.set("/private/two", dict(n=2))
            assert await changing.get("/private/late") is None

            async def one_is_gone():
                return await changing.get("/private/one") is None

            await until(one_is_gone)

        await guest.get("/users/a")
        await refused(guest.get("/users/ab"), "not-allowed")
        await refused(guest.set("/users/a", {}), "not-allowed")
        await refused(anext(guest.watch("/users")), "not-allowed")
        await refused(stranger.get("/users/a"), "bad-token")
    await refused(saver.get("/users"), "closed")
    watch_updates()
    await lost_replies()
    await dead_lines()


def watch_updates():
    """Incremental watch updates preserve tie, limit, desc, and restart semantics."""
    # Ascending limit with ties on sort field.
    w = tinrat._Watch(json.dumps(dict(id=1, do="watch", path="/users", sort="age", limit=2)))
    assert w.update(dict(result=dict(b=dict(age=10), a=dict(age=10))))
    assert list(w.result) == ["a", "b"]
    # Equal to last stays full without restart.
    assert w.update(dict(cards=dict(c=dict(age=10))))
    assert list(w.result) == ["a", "b"]
    # Last item moving worse triggers restart.
    assert not w.update(dict(cards=dict(b=dict(age=11))))
    # Deleting below limit triggers restart.
    assert not w.update(dict(gone=["b"]))

    # Descending limit with nested sort field and ties.
    w = tinrat._Watch(json.dumps(dict(id=2, do="watch", path="/users", sort="meta/score", desc=True, limit=2)))
    assert w.update(dict(result=dict(b=dict(meta=dict(score=10)), c=dict(meta=dict(score=10)))))
    assert list(w.result) == ["c", "b"]
    # New item sorting before current last replaces without restart.
    assert w.update(dict(cards=dict(d=dict(meta=dict(score=10)))))
    assert list(w.result) == ["d", "c"]
    # First item dropping below last triggers restart.
    assert not w.update(dict(cards=dict(d=dict(meta=dict(score=9)))))

    # Unbounded watch (limit=0) and under-limit watch accept emptying without restart.
    w = tinrat._Watch(json.dumps(dict(id=3, do="watch", path="/users", limit=0)))
    assert w.update(dict(result=dict(a=dict(age=1))))
    assert w.update(dict(gone=["a"]))
    assert w.result == {}
    w = tinrat._Watch(json.dumps(dict(id=4, do="watch", path="/users", limit=3)))
    assert w.update(dict(result=dict(a=dict(age=1))))
    assert w.update(dict(gone=["a"]))
    assert w.result == {}
    assert w.update(dict(cards=dict(b=dict(age=2))))
    assert w.result == dict(b=dict(age=2))

    # UTF-8 length and validity boundary checks for _encode (wrapper '{"value": ""}' is 13 bytes).
    limit = 2**21
    emoji_fit = (limit - 13) // 4
    assert len(tinrat._encode(value="x" * (limit - 13))) == limit
    assert len(tinrat._encode(value="😀" * emoji_fit).encode()) <= limit
    for bad in ("x" * (limit - 12), "ж" * 1_050_000, "😀" * (emoji_fit + 1), "😀" * (limit // 4)):
        try:
            tinrat._encode(value=bad)
        except tinrat.Error:
            pass
        else:
            raise AssertionError("expected an error for oversized message")
    try:
        tinrat._encode(value="\ud800")
    except UnicodeEncodeError:
        pass
    else:
        raise AssertionError("expected UnicodeEncodeError for lone surrogate")


async def lost_replies():
    """What the client does with batches that got no reply."""
    sockets = asyncio.Queue()

    async def script(socket):
        await socket.recv()
        await socket.send(json.dumps(dict(id=0, ok=True, user="test", expiresIn=60000)))
        sockets.put_nowait(socket)
        await socket.wait_closed()

    async def heard(socket):
        while True:
            message = json.loads(await asyncio.wait_for(socket.recv(), 5))
            if message["do"] != "unwatch":
                return message

    def path(message):
        return message["path"] if "path" in message else message["saves"][0]["path"]

    async with serve(script, "127.0.0.1", 0) as server:
        port = server.sockets[0].getsockname()[1]
        async with tinrat.Tinrat(f"ws://127.0.0.1:{port}", token) as db:

            def batch(path, *expect, do="set"):
                return asyncio.create_task(db.batch([dict(do=do, path=path, value=1)], *expect))

            first = await sockets.get()
            for held in ("/a/1/x", "/a/2/x", "/a/3/x"):
                save = asyncio.create_task(db.set(held, 1, while_connected=True))
                await first.send(json.dumps(dict(id=(await heard(first))["id"], ok=True, rev=1)))
                await save
            released = batch("/a/1/x")
            await first.send(json.dumps(dict(id=(await heard(first))["id"], ok=True, rev=1, released=["/a/1/x"])))
            await released

            before = batch("/b/before")
            lost = [
                asyncio.create_task(db.set("/c/1/other", 0)),  # only the next one is in its way
                asyncio.create_task(db.set("/c/1", dict(state="checking", other=1))),
                asyncio.create_task(db.set("/c/1/state", "ready")),
                asyncio.create_task(
                    db.batch([dict(do="delete", path="/a/2"), dict(do="set", path="/c/1/state", value=1)], {"/a/2/x": None})
                ),
                batch("/a/3", {"/a/3/y": None}),
            ]
            after = batch("/a/3/y", {})
            resent = batch("/b/resent")
            denied = batch("/b/refused", {"/b/refused": None})
            for _ in range(9):
                message = await heard(first)
            await first.send(json.dumps(dict(id=message["id"], error="token expired")))
            second = await sockets.get()
            for task in lost:
                await refused(task, "maybe-saved")
            texts = [path(await heard(second)) for _ in range(5)]
            assert texts == ["/a/3/x", "/b/before", "/a/3/y", "/b/resent", "/b/refused"], texts

            second.transport.abort()
            await asyncio.sleep(0)
            later = batch("/b/later", {"/b/later": None})
            third = await sockets.get()
            await refused(denied, "maybe-saved")
            texts = [path(await heard(third)) for _ in range(4)]
            assert texts == ["/a/3/x", "/b/before", "/a/3/y", "/b/resent"], texts

            # The caller gave up on the batch, but it may be there, so the older save would undo a part of it.
            older = asyncio.create_task(db.set("/d/1/state", "queued"))
            expect = {"/d/1/state": None}
            batches = [batch("/d/1", expect), batch("/d/2", expect)]
            for _ in range(3):
                await heard(third)
            batches[0].cancel()
            expect.clear()
            third.transport.abort()
            fourth = await sockets.get()
            await refused(older, "maybe-saved")
            await refused(batches[1], "maybe-saved")
            texts = [path(await heard(fourth)) for _ in range(4)]
            assert texts == ["/a/3/x", "/b/before", "/a/3/y", "/b/resent"], texts

            closing = asyncio.create_task(db.set("/e/1", 1))
            await heard(fourth)
            for task in (before, after, resent, later):
                task.cancel()
        await refused(closing, "maybe-saved")


async def dead_lines():
    """Connections that go silent have to be noticed, whatever the client is waiting for."""
    tinrat.CHECK_EVERY = 0.3
    connections = []

    async def silent(socket):
        connections.append(socket)
        if len(connections) > 1:  # the first one doesn't even answer the hello
            await socket.recv()
            await socket.send(json.dumps(dict(id=0, ok=True, user="test", expiresIn=60000)))
        await socket.wait_closed()

    async with serve(silent, "127.0.0.1", 0) as server:
        port = server.sockets[0].getsockname()[1]
        async with tinrat.Tinrat(f"ws://127.0.0.1:{port}", token) as db:
            waiting = asyncio.create_task(db.get("/users"))
            await asyncio.sleep(2)
            waiting.cancel()
        assert len(connections) >= 3, len(connections)
        for socket in connections:
            socket.transport.abort()


asyncio.run(main())
