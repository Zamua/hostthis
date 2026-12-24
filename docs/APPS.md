# HOSTTHIS-APPS(7)

What a page or site hosted on hostthis can use at its own URL. Uploading and
managing it is in the [README](../README.md).

## PERSISTENCE

Key-value rooms at `https://<slug>.hostthis.dev/api/`, under your page's own
URL. No login. A room id grants full access. Rooms belong to
the paste or site whose URL they hang off and are deleted with it.

Who can read and write what:

- Anyone with a room's id can read, overwrite and delete everything in it.
- The page's owner can list its room ids (`ssh hostthis.dev rooms <slug>`), so
  can read and change every room, and can delete rooms.
- Anyone who can reach the page can create rooms and fill them up to the limits
  below.
- Nothing is encrypted from whoever runs the server. Keep secrets out of rooms.

A shared counter. Save it as `counter.html`, run
`cat counter.html | ssh -T hostthis.dev`, and open the link on two devices (the
second with the `#...` the first one added):

```html
<!doctype html>
<meta name="viewport" content="width=device-width">
<button id="count">connecting</button>
<script>
(async () => {
  // The API sits under this page's own URL.
  const api = location.pathname.replace(/\/?$/, "/api/rooms");
  // The room id rides in the fragment, so sharing the link shares the room.
  let id = location.hash.slice(1);
  if (!id) {
    const res = await fetch(api, { method: "POST" });
    id = (await res.json()).id;
    location.hash = id;
  }
  const room = api + "/" + id;
  let n = 0;
  const show = (value) => { n = value || 0; count.textContent = "clicks: " + n; };
  const ws = new WebSocket(location.origin.replace("http", "ws") + room + "/ws");
  ws.onmessage = (event) => {
    const msg = JSON.parse(event.data);
    if (msg.type === "snapshot") show(msg.state.n);
    if (msg.type === "put" && msg.key === "n") show(msg.value);
  };
  setInterval(() => ws.send('{"type":"ping"}'), 20000);
  count.onclick = () => fetch(room + "/n", { method: "PUT", body: String(n + 1) });
})();
</script>
```

```
POST   /api/rooms             new room: {"id": "<uuid>"}
GET    /api/rooms/<id>        all keys as one JSON object
GET    /api/rooms/<id>/<key>  one value, raw bytes
PUT    /api/rooms/<id>/<key>  write; body is the value
DELETE /api/rooms/<id>/<key>  remove
```

In whole-room reads a value that parses as JSON nests as JSON; any other value
is a string. 256 KiB and 256 keys per room, 64 MiB per app.
Errors are `{"error": "..."}` with the HTTP status.

## INVITES

Share a four-letter code. It works only in this app, in either case.

```
POST   /api/rooms/invites  {"roomId":"<id>"}  → code, expiresAt, access
POST   /api/rooms/join     {"code":"MINT"}    → ticket, expiresAt
DELETE /api/rooms/invites  {"roomId":"<id>"}  close the code
```

Codes last 15 min. Closing or expiry stops new joins. By default, players
get a relay-only ticket. Reuse it to reconnect for 2 h.

```js
new WebSocket("wss://" + location.host + "/api/rooms/player/ws",
  ["hostthis-player", ticket])
```

For full access, the host adds `"access":"room"` when issuing. Anyone who
enters the code gets `roomId` instead, with read, write and delete access. Codes are guessable.

## WEBSOCKETS

```
GET /api/rooms/<id>/ws       {"type":"snapshot","seq","state"}, then
                             {"type":"put","seq","key","value"} and
                             {"type":"delete","seq","key"}
your frames                  relayed verbatim to the other clients; not
                             echoed, not stored, so treat them as untrusted
{"type":"ping"}              every 20 s; answered with pong
close 4001                   dropped for a newcomer after 2 min without
                             ping; reconnect
```

64 sockets per room; frames up to 32 KiB.

## WEBRTC

Peers connect browser to browser: data channels, audio, video, screen share.
Signal over the room socket: send offers, answers and ICE candidates as your own
frames, addressed with a per-tab id since every peer receives every frame. Pages
you upload may call getUserMedia and getDisplayMedia; the browser still asks the
visitor.

```
GET /api/rooms/<id>/ice      {"iceServers": [...], "ttl": 3600}
                             pass iceServers to new RTCPeerConnection; STUN
                             always, a TURN credential when the operator set
                             one up and its monthly budget allows; ttl only
                             with TURN: fetch again before it runs out
```

## PUSH

```
GET        /api/push/key                       VAPID public key
PUT|DELETE /api/rooms/<id>/push/subscriptions  add or remove a PushSubscription
GET|PUT    /api/rooms/<id>/push/schedule       {"tz", "items": [{"id", "at": "HH:MM",
                                               "days": [0-6, 0 = Sunday], "title",
                                               "body" | "bodyKey", "url", "tag"}]}
POST       /api/rooms/<id>/push/test           send now
```

`"when"` (RFC 3339) fires once instead of at/days. `bodyKey` reads a room key
at send time. 16 devices and 16 items per room, 8 sends per device per day,
one test a minute. `push` and `push/*` are reserved keys.
