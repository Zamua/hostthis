// The internal router's /migrate/ paths: POST /migrate/run and /migrate/restore
// with {class, id}, where id is the cell's object id (ns.idFromString), as an
// operator tool lists them. Runs the cell's `migrate` or `restore` op. It
// addresses an existing cell by id and names none, so it cannot create one.
const CLASSES = { identity: "IDENTITY", paste: "PASTES", room: "ROOMS" };

export async function migrateRoute(request, env, url) {
  const op = { "/migrate/run": "migrate", "/migrate/restore": "restore", "/migrate/export": "legacy" }[url.pathname];
  if (!op || request.method !== "POST") {
    return new Response("not found\n", { status: 404 });
  }
  const body = await request.json().catch(() => null);
  const binding = Object.hasOwn(CLASSES, body?.class) ? env[CLASSES[body.class]] : undefined;
  if (!binding || typeof body.id !== "string" || body.id === "") {
    return Response.json({ error: "invalid-body" }, { status: 400 });
  }
  let id;
  try {
    id = binding.idFromString(body.id);
  } catch {
    return Response.json({ error: "invalid-id" }, { status: 400 });
  }
  return binding.get(id).fetch(new Request(`https://cell/${body.class}/${op}`, { method: "POST" }));
}
