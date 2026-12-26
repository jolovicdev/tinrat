# Tinrat

A small database that tells you when things change.

You store cards in folders and read them back with a path. You can filter a folder, and you can watch any path or filter: you get the result now and again after every change. It is one Go program with one data directory, built on [Pebble](https://github.com/cockroachdb/pebble). Apps talk to it over a WebSocket, from JavaScript or Python.

## Run it

```bash
go install github.com/jolovicdev/tinrat@latest
```

Describe your folders in `schema.json`. Each folder lists its indexes, and each index lists fields:

```json
{
  "/users": [["city", "age"], ["city", "online"]],
  "/messages/*": [["sent"]],
  "/private": []
}
```

```bash
TINRAT_SECRET=change-me tinrat -schema schema.json -dir data -addr :7070
```

Or run the Docker image, which needs no Go. It keeps the database in `/data` and reads `/schema.json`:

```bash
docker run -p 7070:7070 -e TINRAT_SECRET=change-me -v ./schema.json:/schema.json:ro -v tinrat:/data ghcr.io/jolovicdev/tinrat
```

Flags go at the end. For backups, add `-v tinrat-backups:/backups` before the image's name and `-backups /backups` after it. For the admin address, add `-p 127.0.0.1:7071:7071` and `-admin :7071`. The image runs as user 65532, who must be able to write to any folder of yours that you use in place of a volume.

`-v` logs every request. `-backups DIR` copies the database into a new folder there every hour and keeps the newest 24, or as many as `-keep` says. To go back to one, copy it somewhere else and start Tinrat with `-dir` on that. `-admin localhost:7071` serves `/health` and `/metrics` (in Prometheus format) on an address of their own, and takes `/revoke`, which [ends tokens early](#tokens). The first two ask the part that writes, so they fail when saves are stuck. None of them needs a token, so keep that address private.

Tinrat doesn't do TLS, so put a proxy such as Caddy or nginx in front of it.

## Paths

In `/users/leo/address/city`, `/users` is the folder, `leo` is the card and `address/city` is a field. The schema decides where the folder ends. `*` matches any one name, so `/messages/*` covers every room.

- Names can't be empty or contain `/` or a zero byte.
- A folder can't sit inside another folder's cards.
- An empty card doesn't exist. Neither does an empty object inside a card.
- Lists are stored whole and can't be filtered on. Give a list that keeps growing its own folder.
- Numbers are 64-bit floats, as in JavaScript. Store large IDs as text.

## JavaScript

Copy [client/tinrat.js](client/tinrat.js). It runs in browsers and Node 22, and has no dependencies.

```js
import { Tinrat } from './tinrat.js'

// Called again whenever the token is about to expire. If it fails, the client tries again later. A token the server refuses ends it.
const getToken = () => fetch('/token').then(r => r.ok ? r.text() : Promise.reject(r.status))

const db = new Tinrat('wss://db.example.com', getToken)

await db.set('/users/leo', { city: 'Paris', age: 25, phone: '555-0100' })
await db.update('/users/leo', { age: 26 })       // other fields stay
await db.delete('/users/leo/phone')
await db.get('/users/leo/city')                  // 'Paris'

const stop = db.watch('/users', { where: [['city', '==', 'Paris']], sort: 'age', limit: 10 }, (cards, error) => {
  for (const [name, card] of cards ?? []) console.log(name, card)
})

// For a folder, changes has only what is new since the last call, also after the connection was lost.
db.watch('/users', {}, (cards, error, changes) => {
  for (const [name, card] of changes ?? []) console.log(name, card ?? 'is gone')
})

db.set('/users/leo/online', true, { whileConnected: true })
```

## Python

```bash
pip install "tinrat @ git+https://github.com/jolovicdev/tinrat#subdirectory=client"
```

```python
async with Tinrat("wss://db.example.com", get_token) as db:
    await db.set("/users/leo", {"city": "Paris", "age": 25})
    await db.set("/users/leo/online", True, while_connected=True)

    async for cards in db.watch("/users", where=[["city", "==", "Paris"]], sort="age", limit=10):
        print(cards)
```

Both clients reconnect and renew their token by themselves, send saves again if they got no reply, and restart their watches. If someone else changed the same field in between, the save that is sent again wins. If the new token is for another user, whatever had no reply yet fails instead, and held fields aren't put back. Watches go on as the new user. Reads don't wait for saves, so `await` a save before you read it back.

## Batches

A batch makes all of its saves or none, and no single read or watch message shows half of one:

```js
await db.batch([
  { do: 'update', path: '/users/leo', value: { city: 'Rome' } },
  { do: 'set', path: '/messages/rome/42', value: { from: 'leo', sent: 1042 } },
  { do: 'delete', path: '/messages/paris/7' },
])
```

After the saves you can list values that must still be the same, with `null` for nothing. If one isn't, nothing is saved. Here several workers try to get the same job, and one of them does:

```js
try {
  await db.batch([{ do: 'set', path: '/jobs/7/owner', value: me }], { '/jobs/7/owner': null })
} catch (error) {
  if (error.code !== 'unexpected') throw error   // error.path is the one that was different
}
```

```python
try:
    await db.batch([dict(do="set", path="/jobs/7/owner", value=me)], {"/jobs/7/owner": None})
except tinrat.Error as error:
    if error.code != "unexpected":
        raise
```

To change a value that others change too, read it, send a batch that expects what you read, and start over if that fails.

- List every value your decision depends on, on any card. You need read access to them.
- A whole card only matches with everything in it, also fields like `online`. So it's better to list the fields you need.
- A value that changed and then changed back is still the same. If that matters, add a field that counts up.
- A folder or filter can't be listed. To keep emails unique, for example, save `{ user: 'leo' }` as `/emails/leo@example.com` along with the user, and expect `null` there.
- A batch can't delete a folder or use `whileConnected`, and no path in it can be inside another one.

If the connection drops before the reply, the clients send a batch again like any other save, unless it expects something. Then it fails with the code `maybe-saved`, because its own changes could be in the way by now, and so does an earlier save of the same fields that got no reply either. It won't be saved later on, so you can look which it was. Others may have written the same values, so if you need to know, let the batch also set a card with a random name, and look for that.

## Errors

Errors have a `code` if your app may want to react to them. The code won't change, but the text may.

| Code | |
| --- | --- |
| `unexpected` | A batch found another value at the error's `path`. |
| `maybe-saved` | No reply came, and the client can't send the save again. If you closed the client, or its user changed, it can still be saved a moment later. |
| `result-too-big` | Read less at a time, with a `limit` or a range. |
| `card-too-big` | |
| `index-not-ready` | The index is still being built, so try again later. |
| `not-allowed` | The token doesn't cover the path. |
| `bad-token`, `token-expired` | The clients renew tokens by themselves, but end if the server refuses one as bad. |
| `too-many` | The client has too many watches or held fields. |
| `message-too-big` | It is over 2 MB, so the client didn't send it. |
| `user-changed` | The new token was for another user, so the client didn't send this. |
| `closed` | You closed the client. |

Any other error is a mistake in the request and has no code.

## Filters

A filter has any number of `==`, then a range (`>`, `>=`, `<`, `<=`) or a `sort` on one more field. `desc` turns the order around and `limit` keeps the first results.

An index must list exactly those fields in that order. Otherwise you get an error that names the missing index. A card is only in an index if it has all of its fields, with no lists or text over 1,024 bytes in them. A range only finds values of the same type, so `age > 20` skips an age stored as text.

You can add an index to a database that has data. It is built while saves go on, and filters that need it are refused until it is ready. An index you take out of the schema is deleted.

## Who is online

A field set with `whileConnected` belongs to the client's session. It goes away 10 seconds after the session's last connection does, so a short loss of Wi-Fi changes nothing. If several sessions set the same field, it stays until the last one is gone.

- Setting the whole card leaves these fields alone.
- An `update` changes the value, and the session still owns the field.
- Deleting the field, or setting it without `whileConnected`, ends every session's hold on it, whoever does it.
- A held object goes away with everything in it, so keep what should last outside it.

After a longer absence or a server restart, the client puts back what it held, with the value of its last `set` with `whileConnected`. It can't know about changes others made meanwhile: a field that somebody else deleted comes back too.

## Tokens

Your app's server decides what each user may read and write, and signs it with `TINRAT_SECRET`:

```js
import { createHmac } from 'node:crypto'

function token(user) {
  const body = Buffer.from(JSON.stringify({
    user,
    read: ['/users', '/messages/room1'],
    write: ['/users/' + user, '/messages/room1'],
    expires: new Date(Date.now() + 15 * 60 * 1000),
  })).toString('base64url')
  return body + '.' + createHmac('sha256', process.env.TINRAT_SECRET).update(body).digest('base64url')
}
```

Access to a path covers everything below it. Writing `/users/leo/address/city` turns a plain value at `/users/leo/address` into an object. A filter needs access to the whole folder, so fields that only some people may read belong in a folder of their own.

A token works until it expires, so keep that short. To end a user's tokens at once, for example because their rights changed, tell the `-admin` address, with the time when the last of them would expire:

```bash
curl localhost:7071/revoke -d user=leo -d until=2030-01-31T12:15:00Z
```

If your tokens last 15 minutes, that is 15 minutes from now. The user's clients then ask your app for a new token, as if theirs had expired. A token that expires later than `until` works, so change what your app hands out first. For each user the latest `until` counts, and you can't take it back. It is on disk before you get an answer, so it also holds after a restart.

## Protocol

Every message is JSON. Those between 16 KB and 4 MB are compressed if the client supports `permessage-deflate`, as browsers, Node and Python do. The client picks an `id` and each reply carries it. The first message must be `hello`.

```
{"id":1,"do":"hello","token":"…","session":"f3a9…"}          {"id":1,"ok":true,"rev":1041,"user":"leo","expiresIn":900000}
{"id":2,"do":"set","path":"/users/leo","value":{…}}          {"id":2,"ok":true,"rev":1042,"card":true}
{"id":3,"do":"update","path":"/users/leo","value":{…}}       {"id":3,"ok":true,"rev":1043}
{"id":4,"do":"delete","path":"/users/leo/age"}               {"id":4,"ok":true,"rev":1044}
{"id":5,"do":"get","path":"/users/leo/city"}                 {"id":5,"rev":1044,"value":"Paris"}
{"id":6,"do":"watch","path":"/users",
 "where":[["city","==","Paris"]],"sort":"age"}               {"id":6,"rev":1044,"result":{"leo":{…}}}
                                                             {"id":6,"rev":1045,"cards":{"kim":{…}},"gone":["leo"]}
{"id":6,"do":"unwatch"}                                      {"id":6,"ok":true}
{"id":7,"do":"batch","saves":[
 {"do":"set","path":"/users/leo/city","value":"Rome"}],
 "expect":{"/users/leo/city":"Paris"}}                       {"id":7,"ok":true,"rev":1046,"released":["/users/leo/city"]}
```

- `session` ties a client's connections together. Make it long and random. It only counts together with the token's `user`, so users can't touch each other's sessions.
- `rev` goes up by one with every batch of saves. A watch message with your save's `rev` or a later one includes your save.
- A path to a folder answers with `result`, then `cards` and `gone`. A path to one card or field answers with `value`, which is `null` if there is nothing.
- `{"id":6,"again":true}` means the watch has ended and the client should start it again with the same `id`. It happens after a folder is deleted, or when a client falls more than 10,000 cards or 16 MB behind.
- With a `limit` up to 1,000, only the top results are sent initially and after changes. With a higher one, the first result is cut off but later changes are not. The client keeps the list short, and starts the watch again when a card drops out of a full list.
- `expiresIn` is how many milliseconds the token has left. Send `hello` with a new token before that and watches go on. Once it has expired they end with the error `token expired`, and so does every request until the next `hello`. Without one the connection closes 10 seconds later.
- `{"id":2,"error":"…","code":"card-too-big"}` says what went wrong. Not every error has a code.
- The reply to a `set` has `"card":true` if it replaced a whole card. Fields that belong to a session stayed then.
- The reply to a `batch` lists as `released` the paths where it ended every session's hold: those of each `delete`, and of each `set` of a field. If something isn't as expected, the error has the `code` `unexpected` and the `path`.
- `"whileConnected":true` goes with a `set`. Adding `"restore":true` puts a field back after the server lost the session, and does nothing if the session never ended. It never replaces another value: one that no session owns stays as it is, and one that another session owns gets this session as a second owner. The clients use that when they reconnect.
- If a session connects again, saves still on their way over its old connection are refused.

## How it works

One goroutine makes every change. It takes all the saves that are waiting, up to 1,000, writes them as one batch, waits for the disk, tells the watchers and then answers. Reads don't wait for it.

A filter is a range of index keys. When a card changes, its old and new index keys lead straight to the watches it matters to. Clients with the same watch share it, so the writer hands over a change once and it is turned into JSON once, however many are watching.

If the disk fails, the server stops instead of serving data that may not be saved. After a crash, the database holds every save that was confirmed. On `SIGTERM` or Ctrl-C it finishes the saves in line and a running backup, then exits.

## Limits

| | |
| --- | --- |
| Card | 1 MB, counting 64 bytes extra for every field |
| One message to the server | 2 MB, and 64 KB before the reply to the first `hello`. A longer one closes the connection. |
| One read | 16 MB |
| One batch | 100 saves and expected values together |
| Watches for one client | 1,000 |
| Fields held by one session | 1,000 |
| Objects and lists inside a card | 100 levels deep |
| Session name | 128 bytes |
| Line speed | 50 KB a second. Big results don't arrive over slower ones. |
| Path | 1,024 bytes |
| Servers | One. Use `-backups` and copy the folders to another machine. |

## Tests

```bash
go test ./...
```

The client tests need Node 22 and Python with `websockets`. They run against a real server while the network drops and the server gets killed. Each one is skipped if what it needs is missing.

## License

[MIT](LICENSE)
