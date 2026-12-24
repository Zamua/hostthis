// A Paste mutation serializes all reservations and admissions for one app.
// No Room call inside the mutation: Room creation and deletion call back here.
import { b64url, randomToken, sha256 } from "../solid/jose.js";

const MINUTE = 60_000;
const LIFE = 15 * MINUTE;
const WORDS = `
ACED ACES ACID ACRE AIRY ALTO APEX ARCH AURA AXIS
BALL BAND BARK BARN BASE BASS BEAM BEAN BEAR BEAT BELL BELT BEND BEST BIRD BLUE BOAT BOLD BOLT BOND BONE BOOK BOOM BOOT BOWL BURN BUSY
CAKE CALM CAMP CARD CART CAVE CHAT CHIP CITY CLAP CLAY CLIP CLUB COAL COAT CODE COIN COLD COMB COOL CORN COVE CRAB CREW CROW CUBE
DAWN DASH DECK DEER DESK DIVE DOCK DOOR DOVE DRAW DRUM DUCK DUNE DUSK
EAST ECHO EDGE EPIC EVEN EXIT FACE FAIR FALL FARM FAST FEED FERN FIRE FISH FLAG FLAT FLEX FLIP FLOW FOAM FOLD FOOD FORT FOUR FREE FROG FULL
GAME GATE GEAR GIFT GLOW GOAL GOLD GOLF GOOD GRAY GRID GROW GUST
HALF HALL HAND HARP HAWK HEAD HEAT HERO HILL HOME HOOP HOPE HORN HOUR HUNT
JADE JAZZ JUMP KEEP KICK KIND KING KITE KIWI KNOT
LAKE LAMP LAND LANE LEAF LEFT LIFT LIME LINE LINK LION LIVE LONG LOOP LUCK LUNA LYNX
MAIL MAIN MAKE MAPS MARK MARS MASK MAZE MEAL MILK MILL MIND MINT MOON MOSS MOVE MULE
NEON NEST NEWS NEXT NICE NOON NOTE NOVA OPEN ORCA OVAL
PACK PAGE PALM PARK PATH PEAK PEAR PINK PINE PLAN PLAY PLUM POND POOL PORT PUCK PURE
RACE RAIN READ REEF RICE RIDE RING RISE ROAD ROCK ROLL ROOF ROOM ROSE RUBY RUNS RUSH
SAFE SAGE SAIL SALT SAND SEAL SEED SHIP SHOP SHOW SILK SING SKIP SLOW SNOW SOFT SONG SOUL SPIN SPOT STAR STEM STEP SUNS SURF SWAN SWIM
TAIL TEAM TENT TILE TINY TOAD TOOL TOUR TOWN TREE TRIP TUNE TWIN
UNIT VINE WALK WALL WARM WAVE WEST WIND WING WISH WOLF WOOD WORD WREN YARD YOGA ZERO ZONE ZOOM
`.trim().split(/\s+/);
const LETTERS = "ABCDEFGHJKMNPQRSTUVWXYZ";

function pick(pool) {
  const draw = new Uint32Array(1);
  do crypto.getRandomValues(draw); while (draw[0] >= 2 ** 32 - (2 ** 32 % pool.length));
  return pool[draw[0] % pool.length];
}

function drawCode(word) {
  return word ? pick(WORDS) : Array.from({ length: 4 }, () => pick(LETTERS)).join("");
}

const missing = () => new Response(null, { status: 404 });
const limits = { manage: [30, 240], join: [60, 120], player: [60, 600] };

export async function admission(storage, body, now, draw = drawCode) {
  const { action, subnet, roomId, access } = body;
  const group = action === "create" || action === "close" ? "manage" : action;
  if (!Object.hasOwn(limits, group)) return missing();
  const minute = Math.floor(now / MINUTE);
  const rateKey = "inviteRate:" + group;
  const row = await storage.get("row");
  if (!row || await storage.get("quarantine")) return missing();
  const generation = row.generation ?? row.createdAt;
  let rate = await storage.get(rateKey);
  if (rate?.minute !== minute) rate = { minute, total: 0, clients: {} };
  const client = rate.clients[subnet] ??= { count: 0, misses: 0 };
  const [perClient, total] = limits[group];
  if (client.count >= perClient || rate.total >= total || client.misses >= 10) {
    return new Response(null, { status: 429 });
  }
  client.count++;
  rate.total++;
  await storage.put(rateKey, rate);

  if (group === "manage") {
    if (!await storage.get("roomIndex:" + roomId)) return missing();
    const key = "inviteRoom:" + roomId;
    const current = await storage.get(key);
    const active = current?.generation === generation && current?.until > now;
    if (action === "close") {
      if (active) await storage.delete(key);
      return Response.json({});
    }
    if (active && current.access !== access) return new Response(null, { status: 409 });
    const issued = (record) => Response.json({
      code: record.code, expiresAt: new Date(record.until).toISOString(), access,
    });
    if (active) return issued(current);
    for (let attempt = 0; attempt < 16; attempt++) {
      const code = draw(access === "player" && attempt === 0);
      const slot = "inviteCode:" + code;
      const held = await storage.get(slot);
      if (held?.until + LIFE > now) continue;
      const record = { code, access, generation, until: now + LIFE };
      await storage.put({ [key]: record, [slot]: { roomId, until: record.until } });
      return issued(record);
    }
    return new Response(null, { status: 503 });
  }

  if (action === "player") {
    const bucket = await storage.get("players:" + body.ticket.slice(0, 2));
    const entry = bucket?.players[b64url(await sha256(body.ticket))];
    return entry?.until > now && entry.generation === generation
      ? Response.json({ roomId: entry.roomId }) : missing();
  }

  const held = await storage.get("inviteCode:" + body.code);
  const invite = held?.until > now && await storage.get("inviteRoom:" + held.roomId);
  if (!invite || invite.generation !== generation || invite.code !== body.code || invite.until !== held.until) {
    client.misses++;
    await storage.put(rateKey, rate);
    return missing();
  }
  if (invite.access === "room") return Response.json({ roomId: held.roomId, access: "room" });

  // A slot is reused only after the last possible expiry in its minute.
  const slot = (minute % 121).toString(16).padStart(2, "0");
  const key = "players:" + slot;
  let bucket = await storage.get(key);
  if (bucket?.minute !== minute) bucket = { minute, players: {} };
  const ticket = slot + randomToken();
  const until = now + 120 * MINUTE;
  bucket.players[b64url(await sha256(ticket))] = { roomId: held.roomId, generation, until };
  await storage.put(key, bucket);
  return Response.json({ roomId: held.roomId, ticket, expiresAt: new Date(until).toISOString() });
}
