# Game invites

Friends can join from an installed game without opening a link. Each app
has its own codes. These examples use a game on its own subdomain.

## Copy these helpers into the game

```js
async function inviteAPI(path, body, method = "POST") {
  const r = await fetch("/api/rooms/" + path, {
    method, headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body)
  });
  if (!r.ok) throw Error((await r.json()).error);
  if (r.status !== 204) return r.json();
}
const invite = (roomId, access = "player") =>
  inviteAPI("invites", { roomId, access });
const closeInvite = roomId => inviteAPI("invites", { roomId }, "DELETE");
const join = code => inviteAPI("join", { code });
const connectPlayer = ticket => new WebSocket(
  location.origin.replace("http", "ws") + "/api/rooms/player/ws",
  ["hostthis-player", ticket]
);
```

## Invite players to the relay

```js
// Host. Keep id private and show only code.
const { id } = await (await fetch("/api/rooms", { method: "POST" })).json();
const { code, expiresAt } = await invite(id);
const host = new WebSocket(location.origin.replace("http", "ws") +
  "/api/rooms/" + id + "/ws");
```

```js
// Friend. Reuse ticket in connectPlayer after a disconnect.
const { ticket, expiresAt } = await join(enteredCode);
const ws = connectPlayer(ticket);
ws.onmessage = ({ data }) => console.log(data);
ws.onopen = () => ws.send(JSON.stringify({ move: "left" }));
```

The player receives the same initial snapshot, saved changes and peer
messages as the host. A ticket permits reconnects for two hours and grants
no HTTP access. Use the [normal relay heartbeat](APPS.md#websockets).
Anyone can guess a short code. Keep secrets out of shared state and validate
moves at the host.

## Share full access for WebRTC or host handoff

Only use this mode when everyone with the code can be trusted with the
entire room. Guessing a code is possible. A successful join gives the same
access as a room link, including reading, writing and deleting saved data,
requesting ICE credentials and issuing invites. Closing the code cannot revoke
a room ID already shared.

```js
// Host. If switching modes, first await closeInvite(id).
const { code } = await invite(id, "room");

// Friend, in a separate client.
const { roomId } = await join(enteredCode);
const { iceServers } = await (await fetch("/api/rooms/" + roomId + "/ice")).json();
// To take over, await closeInvite(roomId) then await invite(roomId, "room").
```

## Manage admission

Invites return `{code, expiresAt, access}`. Several friends can use one code,
in either case. Repeated requests keep the original 15-minute deadline.
Expiry times are UTC ISO strings. Use `await closeInvite(id)` to stop new joins.
Closing or expiry leaves existing tickets, sockets and room IDs valid.
Only the host selects access. Changing mode requires closing first (409).
A wrong or expired four-letter code returns 404, malformed input returns 400
and a rate limit returns 429. Wait a minute before retrying a rate limit.

See the [API contract](spec/rooms.md#optional-game-invites).
