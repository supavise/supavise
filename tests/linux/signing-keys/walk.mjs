// The JWT signing keys walk (tests/linux/signing-keys-smoke.sh runs it against a node): one project goes from
// legacy mode through migration, rotation, revocation, imports (ES256, RS256, HS256) and deletion, and every
// step asks the real services (PostgREST, Storage, Realtime, an Edge Function with verify_jwt on, GoTrue)
// through the proxy whether they accept the token. See docs/design.md, "JWT signing keys".
//
//   node walk.mjs main       the walk on a project that starts in legacy mode
//   node walk.mjs throttle   a project that starts with the node's default key, and the 429 throttle
//
// Environment: API_URL, PROJECT_URL (http://<ref>.api.<domain>, a name that resolves to the proxy), PAT, REF,
// PUB and SEC (the project's publishable and secret keys). No dependencies. The first failure ends the walk.
// Tokens and keys are never printed.
import crypto from "node:crypto";

const MODE = process.argv[2] ?? "main";
const { API_URL, PROJECT_URL, PAT, REF, PUB, SEC } = process.env;
for (const [k, v] of Object.entries({ API_URL, PROJECT_URL, PAT, REF, PUB, SEC })) if (!v) throw new Error(`${k} is required`);

const redact = (s) => String(s).replace(/eyJ[\w-]+\.[\w-]+\.[\w-]*/g, "<jwt>").replace(/(sb[pc_a-z]*_)[0-9A-Za-z_]{8,}/g, "$1<cut>");
const log = (...a) => console.error(new Date().toISOString().slice(11, 19), ...a.map(redact));
const fail = (m) => { throw new Error(redact(m)); };
const ok = (c, m) => { if (!c) fail(m); };
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function req(method, url, { headers = {}, body, redirect = "follow", timeout = 60_000 } = {}) {
  const res = await fetch(url, { method, headers, body, redirect, signal: AbortSignal.timeout(timeout) });
  const text = await res.text();
  let json;
  try { json = JSON.parse(text); } catch { /* not JSON */ }
  return { status: res.status, headers: res.headers, text, json };
}
const show = (r) => `${r.status} ${r.text.slice(0, 300)}`;
async function until(what, secs, fn) {
  const end = Date.now() + secs * 1000;
  let last;
  for (;;) {
    try { last = await fn(); if (last) return last; } catch (e) { last = e.message; }
    if (Date.now() > end) fail(`timed out waiting for ${what}: ${typeof last === "string" ? last : ""}`);
    await sleep(1000);
  }
}

// ---- tokens ----------------------------------------------------------------------------------------

const b64u = (b) => Buffer.from(b).toString("base64url");
const decode = (t, i) => JSON.parse(Buffer.from(t.split(".")[i], "base64url"));
const header = (t) => decode(t, 0);
const claims = (t) => decode(t, 1);

// A key the walk holds: { alg, kid, priv (KeyObject) | secret (Buffer), jwk (private JWK to import) }.
function genKey(alg) {
  const kid = crypto.randomUUID();
  if (alg === "ES256") {
    const { privateKey } = crypto.generateKeyPairSync("ec", { namedCurve: "P-256" });
    return { alg, kid, priv: privateKey, jwk: { ...privateKey.export({ format: "jwk" }), kid, alg, use: "sig", key_ops: ["sign", "verify"], ext: true } };
  }
  if (alg === "RS256") {
    const { privateKey } = crypto.generateKeyPairSync("rsa", { modulusLength: 2048, publicExponent: 65537 });
    return { alg, kid, priv: privateKey, jwk: { ...privateKey.export({ format: "jwk" }), kid, alg, use: "sig", key_ops: ["sign", "verify"], ext: true } };
  }
  const secret = crypto.randomBytes(32);
  return { alg, kid, secret, jwk: { kty: "oct", k: b64u(secret), kid, alg, use: "sig", key_ops: ["sign", "verify"], ext: true } };
}
function sign(key, payload, kid = key.kid) {
  const head = b64u(JSON.stringify({ alg: key.alg, typ: "JWT", kid }));
  const data = `${head}.${b64u(JSON.stringify(payload))}`;
  let sig;
  if (key.alg === "HS256") sig = crypto.createHmac("sha256", key.secret).update(data).digest();
  else if (key.alg === "ES256") sig = crypto.sign("sha256", Buffer.from(data), { key: key.priv, dsaEncoding: "ieee-p1363" });
  else sig = crypto.sign("sha256", Buffer.from(data), key.priv);
  return `${data}.${b64u(sig)}`;
}
// resign: the claims of a signed-in user's token (same user and session), fresh times, signed by key.
function resign(token, key) {
  const c = claims(token);
  const now = Math.floor(Date.now() / 1000);
  return sign(key, { ...c, iat: now, exp: now + 3600 });
}

// ---- the project --------------------------------------------------------------------------------------

const auth = { authorization: `Bearer ${PAT}`, "content-type": "application/json" };
const keysUrl = (p = "") => `${API_URL}/v1/projects/${REF}/config/auth/signing-keys${p}`;
const kget = (p) => req("GET", keysUrl(p), { headers: auth });
const kpost = (p, b) => req("POST", keysUrl(p), { headers: auth, body: b === undefined ? undefined : JSON.stringify(b) });
const kpatch = (id, status) => req("PATCH", keysUrl(`/${id}`), { headers: auth, body: JSON.stringify({ status }) });
const kdelete = (id) => req("DELETE", keysUrl(`/${id}`), { headers: auth });
const jwks = () => req("GET", `${PROJECT_URL}/auth/v1/.well-known/jwks.json`);
const list = async () => { const r = await kget(""); ok(r.status === 200 && Array.isArray(r.json?.keys), `list: ${show(r)}`); return r.json.keys; };
const byStatus = (keys, s) => keys.filter((k) => k.status === s);
const sql = async (query) => { const r = await req("POST", `${API_URL}/v1/projects/${REF}/database/query`, { headers: auth, body: JSON.stringify({ query }) }); ok(r.status === 201 || r.status === 200, `sql: ${show(r)}`); return r; };

// Every state change goes through here: it answers when the services behind the proxy have the new keys.
async function change(what, fn) {
  const r = await fn();
  ok(r.status >= 200 && r.status < 300, `${what}: ${show(r)}`);
  log(`  ${what}: ${r.status}`);
  return r.json;
}

// ---- asking the services -------------------------------------------------------------------------------

// One WebSocket join with a token: "ok", or the reason of the refusal.
function joinRealtime(token) {
  return new Promise((resolve) => {
    const url = `${PROJECT_URL.replace(/^http/, "ws")}/realtime/v1/websocket?apikey=${PUB}&vsn=1.0.0`;
    const ws = new WebSocket(url);
    const done = (v) => { clearTimeout(t); try { ws.close(); } catch { /* closed */ } resolve(v); };
    const t = setTimeout(() => done("timeout"), 20_000);
    ws.onerror = () => done("socket error");
    ws.onopen = () => ws.send(JSON.stringify({ topic: "realtime:smoke", event: "phx_join", ref: "1", join_ref: "1",
      payload: { config: { broadcast: { self: false, ack: false }, presence: { key: "" }, postgres_changes: [], private: false }, access_token: token } }));
    ws.onmessage = (m) => {
      let msg; try { msg = JSON.parse(m.data); } catch { return; }
      if (msg.event === "phx_reply" && msg.ref === "1") done(msg.payload?.status === "ok" ? "ok" : `refused: ${JSON.stringify(msg.payload?.response ?? msg.payload).slice(0, 120)}`);
    };
    ws.onclose = () => done("closed");
  });
}

const SERVICES = {
  rest: async (t) => (await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB, authorization: `Bearer ${t}` } })).status,
  storage: async (t) => (await req("GET", `${PROJECT_URL}/storage/v1/bucket`, { headers: { apikey: PUB, authorization: `Bearer ${t}` } })).status,
  realtime: async (t) => (await joinRealtime(t)) === "ok" ? 200 : 401,
  fn: async (t) => (await req("GET", `${PROJECT_URL}/functions/v1/echo`, { headers: { authorization: `Bearer ${t}` } })).status,
  auth: async (t) => (await req("GET", `${PROJECT_URL}/auth/v1/user`, { headers: { apikey: PUB, authorization: `Bearer ${t}` } })).status,
};
const ALL = ["rest", "storage", "realtime", "fn", "auth"];
const NO_AUTH = ["rest", "storage", "realtime", "fn"]; // a legacy anon key is no user for GoTrue
let SVC = ALL;

async function verdicts(token, services = SVC) {
  const out = {};
  await Promise.all(services.map(async (s) => { try { out[s] = await SERVICES[s](token); } catch (e) { out[s] = `error ${e.message}`; } }));
  return out;
}
async function accepts(what, token, services = SVC) {
  const v = await verdicts(token, services);
  const bad = Object.entries(v).filter(([, s]) => s !== 200);
  ok(bad.length === 0, `${what} should be accepted, got ${JSON.stringify(v)}`);
}
async function refuses(what, token, services = SVC) {
  const v = await verdicts(token, services);
  const bad = Object.entries(v).filter(([, s]) => s === 200);
  ok(bad.length === 0, `${what} should be refused, got ${JSON.stringify(v)}`);
  return v;
}

// The request loop: RATE requests a second, round robin over what a project's clients send, with the time each
// started. Stopping it waits for the requests in flight.
function startLoop(targets, rate = 50) {
  const results = [];
  const pending = new Set();
  let n = 0;
  const timer = setInterval(() => {
    const [name, fn] = targets[n++ % targets.length];
    const t0 = Date.now();
    const p = fn().then((s) => results.push({ name, t0, status: s }), (e) => results.push({ name, t0, status: `error ${e.message}` }));
    pending.add(p); p.finally(() => pending.delete(p));
  }, 1000 / rate);
  return async () => { clearInterval(timer); await Promise.all(pending); return results; };
}

// ---- the walk -----------------------------------------------------------------------------------------

const steps = [];
const step = (name, fn) => steps.push([name, fn]);
const ctx = {};

async function setupUserAndFunction() {
  const email = `sk-${crypto.randomBytes(4).toString("hex")}@example.com`;
  const password = `Pw-${crypto.randomBytes(9).toString("hex")}`;
  const mk = await req("POST", `${PROJECT_URL}/auth/v1/admin/users`, { headers: { apikey: SEC, "content-type": "application/json" }, body: JSON.stringify({ email, password, email_confirm: true }) });
  ok(mk.status === 200 || mk.status === 201, `creating the user: ${show(mk)}`);
  ctx.email = email; ctx.password = password;
  // Reads the claims of the request and the proxy's minted token (the Authorization header PostgREST received).
  await sql(`create or replace function public.whoami() returns json language sql stable as $$
    select json_build_object('role', current_setting('request.jwt.claims', true)::json->>'role',
      'iss', current_setting('request.jwt.claims', true)::json->>'iss',
      'ref', current_setting('request.jwt.claims', true)::json->>'ref',
      'authorization', current_setting('request.headers', true)::json->>'authorization') $$;
    grant execute on function public.whoami() to anon, authenticated, service_role;
    notify pgrst, 'reload schema';`);
  if (SVC.includes("fn")) {
    const form = new FormData();
    form.set("metadata", new Blob([JSON.stringify({ entrypoint_path: "index.ts", name: "echo", verify_jwt: true })], { type: "application/json" }));
    form.set("file", new Blob(["Deno.serve(() => Response.json({ jwks: Deno.env.get('SUPABASE_JWKS') ?? null }))\n"], { type: "application/typescript" }), "index.ts");
    const d = await fetch(`${API_URL}/v1/projects/${REF}/functions/deploy?slug=echo`, { method: "POST", headers: { authorization: `Bearer ${PAT}` }, body: form, signal: AbortSignal.timeout(300_000) });
    ok(d.status === 200 || d.status === 201, `deploying echo: ${d.status} ${(await d.text()).slice(0, 300)}`);
  }
  await until("PostgREST to serve whoami", 120, async () => (await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB } })).status === 200);
  if (SVC.includes("fn")) await until("the echo function", 180, async () => (await req("GET", `${PROJECT_URL}/functions/v1/echo`, { headers: { apikey: PUB, authorization: `Bearer ${PUB}` } })).status !== 404);
}
async function signIn() {
  const si = await req("POST", `${PROJECT_URL}/auth/v1/token?grant_type=password`, { headers: { apikey: PUB, "content-type": "application/json" }, body: JSON.stringify({ email: ctx.email, password: ctx.password }) });
  ok(si.status === 200 && si.json?.access_token, `sign-in: ${show(si)}`);
  return si.json.access_token;
}
async function legacyAnon() {
  const r = await req("GET", `${API_URL}/v1/projects/${REF}/api-keys?reveal=true`, { headers: auth });
  const k = (r.json ?? []).map((x) => x.api_key).find((v) => typeof v === "string" && v.startsWith("eyJ") && claims(v).role === "anon");
  ok(k, `no legacy anon key in the list: ${redact(r.text).slice(0, 200)}`);
  return k;
}
const jwksKids = (j) => (j?.keys ?? []).map((k) => k.kid).sort();
function noPrivate(j, where) {
  for (const k of j.keys) for (const m of ["d", "p", "q", "dp", "dq", "qi", "k"]) ok(!(m in k), `${where}: a key lists the private member ${m}`);
}

if (MODE === "main") {
  step("K-01 legacy mode: no keys, the legacy key is 404, the JWKS is empty", async () => {
    const l = await kget("");
    ok(l.status === 200 && JSON.stringify(l.json) === '{"keys":[]}', `list: ${show(l)}`);
    const lg = await kget("/legacy");
    ok(lg.status === 404, `GET legacy: ${show(lg)}`);
    const j = await jwks();
    ok(j.status === 200 && JSON.stringify(j.json) === '{"keys":[]}', `JWKS: ${show(j)}`);
    ok((j.headers.get("cache-control") ?? "").includes("public") && (j.headers.get("cache-control") ?? "").includes("max-age=600"), `JWKS Cache-Control: ${j.headers.get("cache-control")}`);
    const bare = await req("GET", `${PROJECT_URL}/auth/v1/.well-known/jwks.json`, { headers: { apikey: "not-a-key" } });
    ok(bare.status === 200, `the JWKS answers without a valid apikey: ${show(bare)}`);
    await setupUserAndFunction();
    ctx.legacyToken = await signIn();
    ctx.anon = await legacyAnon();
    ok(header(ctx.legacyToken).alg === "HS256" && !header(ctx.legacyToken).kid, `a legacy project signs HS256 without a kid, got ${JSON.stringify(header(ctx.legacyToken))}`);
    await accepts("the user's HS256 token", ctx.legacyToken);
    await accepts("the legacy anon key", ctx.anon, NO_AUTH);
    log("  legacy mode answers as before");
  });

  step("K-02 POST legacy migrates: legacy in use, an ES256 key on standby, no token changes", async () => {
    const lg = await change("POST legacy", () => kpost("/legacy"));
    ok(lg.algorithm === "HS256" && lg.status === "in_use" && lg.public_jwk == null, `the legacy key: ${JSON.stringify(lg)}`);
    ok(!JSON.stringify(lg).includes('"d"') && !("private_jwk" in lg), "the answer carries private material");
    const keys = await list();
    ok(keys.length === 2, `${keys.length} keys after the migration`);
    const sb = byStatus(keys, "standby");
    ok(sb.length === 1 && sb[0].algorithm === "ES256" && sb[0].public_jwk?.kid === sb[0].id, `the standby key: ${JSON.stringify(sb)}`);
    ctx.s1 = sb[0].id; ctx.legacyId = lg.id;
    const j = await jwks();
    ok(JSON.stringify(jwksKids(j.json)) === JSON.stringify([ctx.s1]), `the JWKS lists ${JSON.stringify(jwksKids(j.json))}, want only the standby ${ctx.s1}`);
    noPrivate(j.json, "JWKS");
    const again = await kpost("/legacy");
    ok(again.status < 300 || again.status === 409, `POST legacy twice: ${show(again)}`);
    await accepts("the HS256 token after the migration", ctx.legacyToken);
    await accepts("the legacy anon key after the migration", ctx.anon, NO_AUTH);
    const fresh = await signIn();
    ok(header(fresh).alg === "HS256", `the migration changed the signer: ${JSON.stringify(header(fresh))}`);
  });

  step("K-03 rotation under load: 50 requests a second, no failure once the apply answers", async () => {
    const pubGet = () => req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB } }).then((r) => r.status);
    const oldRest = () => SERVICES.rest(ctx.legacyToken);
    const secStorage = () => req("GET", `${PROJECT_URL}/storage/v1/bucket`, { headers: { apikey: SEC, authorization: `Bearer ${SEC}` } }).then((r) => r.status);
    const oldFn = () => SERVICES.fn(ctx.legacyToken);
    const oldAuth = () => SERVICES.auth(ctx.legacyToken);
    const stop = startLoop([["rest sb_publishable_", pubGet], ["rest old HS256", oldRest], ["storage sb_secret_", secStorage], ["function old HS256", oldFn], ["auth old HS256", oldAuth]]);
    await sleep(3000);
    const applied = [];
    // The rotation, then a new standby (a generated RS256 key): both inside the loop.
    // The first rotation changes the units' environment, so PostgREST restarts inside the call: requests
    // that start while it runs may fail, and are in neither window below. What the apply promises is that
    // none fails once it has answered.
    const applyStart = Date.now();
    await change("PATCH standby -> in_use", () => kpatch(ctx.s1, "in_use")); applied.push(Date.now());
    await sleep(2000);
    const s2 = await change("POST standby (RS256)", () => kpost("", { algorithm: "RS256", status: "standby" })); applied.push(Date.now());
    ok(s2.status === "standby" && s2.algorithm === "RS256", `the new standby: ${JSON.stringify(s2)}`);
    ctx.s2 = s2.id;
    await sleep(3000);
    const results = await stop();
    const after = results.filter((r) => r.t0 >= applied[0]);
    const bad = after.filter((r) => r.status !== 200);
    const during = results.filter((r) => r.t0 < applyStart && r.status !== 200);
    log(`  ${results.length} requests, ${after.length} started after the first apply returned, ${bad.length} failed after it, ${during.length} failed before the apply started`);
    ok(results.length > 400, `the loop only made ${results.length} requests`);
    ok(bad.length === 0, `failures after the apply returned: ${JSON.stringify(bad.slice(0, 5))}`);
    ok(during.length === 0, `failures before the rotation, with nothing changing: ${JSON.stringify(during.slice(0, 5))}`);
  });

  step("K-04 after the rotation: ES256 sign-in, minted keys, the old token still verifies", async () => {
    const keys = await list();
    ok(byStatus(keys, "in_use")[0].id === ctx.s1 && byStatus(keys, "previously_used")[0].id === ctx.legacyId, `states: ${JSON.stringify(keys.map((k) => [k.algorithm, k.status]))}`);
    ctx.token1 = await signIn();
    const h = header(ctx.token1);
    ok(h.alg === "ES256" && h.kid === ctx.s1, `a new sign-in is signed ${JSON.stringify(h)}, want ES256 with kid ${ctx.s1}`);
    await accepts("the new ES256 token", ctx.token1);
    await accepts("the HS256 token signed before the rotation", ctx.legacyToken);
    await accepts("the legacy anon key", ctx.anon, NO_AUTH);
    // sb_publishable_ reaches PostgREST as anon, with a JWT of the key in use made by the proxy.
    const w = await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB } });
    ok(w.status === 200 && w.json?.role === "anon" && w.json?.ref === REF, `whoami with the publishable key: ${show(w)}`);
    const minted = String(w.json.authorization ?? "").replace(/^Bearer /, "");
    ok(minted.split(".").length === 3, `PostgREST got no minted JWT: ${redact(JSON.stringify(w.json))}`);
    ok(header(minted).alg === "ES256" && header(minted).kid === ctx.s1, `the minted token is ${JSON.stringify(header(minted))}`);
    const sw = await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: SEC } });
    ok(sw.status === 200 && sw.json?.role === "service_role", `whoami with the secret key: ${show(sw)}`);
    const j = await jwks();
    ok(JSON.stringify(jwksKids(j.json)) === JSON.stringify([ctx.s1, ctx.s2].sort()), `the JWKS lists ${JSON.stringify(jwksKids(j.json))}`);
    // The Edge Function sees the same keys.
    const echo = await until("the function to see the new key set", 30, async () => {
      const r = await req("GET", `${PROJECT_URL}/functions/v1/echo`, { headers: { authorization: `Bearer ${ctx.token1}` } });
      return r.status === 200 && JSON.stringify(jwksKids(JSON.parse(r.json.jwks))) === JSON.stringify(jwksKids(j.json)) ? JSON.parse(r.json.jwks) : null;
    });
    noPrivate(echo, "SUPABASE_JWKS");
  });

  step("K-05 disable the legacy API keys and revoke the legacy secret", async () => {
    let r = await req("PUT", `${API_URL}/v1/projects/${REF}/api-keys/legacy?enabled=false`, { headers: auth });
    ok(r.status === 200, `disable legacy keys: ${show(r)}`);
    const lk = await req("GET", `${API_URL}/v1/projects/${REF}/api-keys/legacy`, { headers: auth });
    ok(lk.status === 200 && lk.json?.enabled === false, `legacy keys state: ${show(lk)}`);
    await refuses("the legacy anon key", ctx.anon, NO_AUTH);
    await change("PATCH legacy -> revoked", () => kpatch(ctx.legacyId, "revoked"));
    const v = await refuses("the HS256 token of the legacy secret", ctx.legacyToken);
    ok(v.rest === 401 && v.fn === 401, `the legacy token on PostgREST and the function: ${JSON.stringify(v)}`);
    ok(v.auth === 403 || v.auth === 401, `the legacy token on GoTrue: ${JSON.stringify(v)}`);
    await accepts("the ES256 token", ctx.token1);
    const stillPub = await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB } });
    ok(stillPub.status === 200, `the publishable key after the revoke: ${show(stillPub)}`);
    const keys = await list();
    ok(byStatus(keys, "revoked").length === 1 && byStatus(keys, "revoked")[0].id === ctx.legacyId, `states: ${JSON.stringify(keys.map((k) => [k.algorithm, k.status]))}`);
    // The old secret no longer turns into anything: no way back to HS256 for the legacy keys.
    const re = await req("PUT", `${API_URL}/v1/projects/${REF}/api-keys/legacy?enabled=true`, { headers: auth });
    ok(re.status === 409, `enabling the legacy keys after the revoke: ${show(re)}`);
    const cfg = await req("PATCH", `${API_URL}/platform/projects/${REF}/config/secrets`, { headers: auth, body: JSON.stringify({ jwt_secret: "x".repeat(40) }) });
    ok(cfg.status === 409 || cfg.status === 401, `changing the legacy secret on a migrated project: ${show(cfg)}`);
  });

  step("K-06 delete a key: standby, previously used, revoked, deleted", async () => {
    await change("PATCH standby -> previously_used", () => kpatch(ctx.s2, "previously_used"));
    const bad = await kdelete(ctx.s2);
    ok(bad.status >= 400 && bad.status < 500, `deleting a key that is not revoked: ${show(bad)}`);
    await change("PATCH previously_used -> revoked", () => kpatch(ctx.s2, "revoked"));
    await change("DELETE", () => kdelete(ctx.s2));
    ok((await kget(`/${ctx.s2}`)).status === 404, "the deleted key is still there");
    ok(!jwksKids((await jwks()).json).includes(ctx.s2), "the JWKS still lists the deleted key");
    const lgDel = await kdelete(ctx.legacyId);
    ok(lgDel.status >= 400 && lgDel.status < 500, `deleting the legacy key: ${show(lgDel)}`);
  });

  step("K-07 import an ES256 key, rotate to it, sign with it", async () => {
    ctx.k2 = genKey("ES256");
    const created = await change("POST standby (imported ES256)", () => kpost("", { algorithm: "ES256", status: "standby", private_jwk: ctx.k2.jwk }));
    ok(created.id === ctx.k2.kid && created.status === "standby", `the imported key: ${JSON.stringify(created)}`);
    ok(JSON.stringify(jwksKids((await jwks()).json)).includes(ctx.k2.kid), "the JWKS does not list the imported key");
    await change("PATCH imported -> in_use", () => kpatch(ctx.k2.kid, "in_use"));
    const mine = resign(ctx.token1, ctx.k2);
    await accepts("a token signed with the imported ES256 key", mine);
    const fresh = await signIn();
    ok(header(fresh).kid === ctx.k2.kid, `sign-in after the import: ${JSON.stringify(header(fresh))}`);
    await accepts("the token of the previous key", ctx.token1);
    // A malformed or private-less import is a 400 that changes nothing.
    const { d, ...pub } = ctx.k2.jwk;
    const noD = await kpost("", { algorithm: "ES256", status: "standby", private_jwk: { ...pub, kid: crypto.randomUUID() } });
    ok(noD.status === 400, `an import without the private half: ${show(noD)}`);
    const eddsa = await kpost("", { algorithm: "EdDSA", status: "standby" });
    ok(eddsa.status === 400 && /EdDSA/.test(eddsa.text), `EdDSA: ${show(eddsa)}`);
  });

  step("K-08 import RS256, then HS256, rotate to each and sign with it", async () => {
    for (const alg of ["RS256", "HS256"]) {
      const key = genKey(alg);
      const created = await change(`POST standby (imported ${alg})`, () => kpost("", { algorithm: alg, status: "standby", private_jwk: key.jwk }));
      ok(created.id === key.kid, `the imported ${alg} key: ${JSON.stringify(created)}`);
      if (alg === "HS256") ok(created.public_jwk == null, "an HS256 key has a public key in the answer");
      const j = await jwks();
      if (alg === "HS256") ok(!jwksKids(j.json).includes(key.kid), "the JWKS lists a shared secret");
      else ok(jwksKids(j.json).includes(key.kid), "the JWKS does not list the imported RS256 key");
      noPrivate(j.json, "JWKS");
      await change(`PATCH ${alg} -> in_use`, () => kpatch(key.kid, "in_use"));
      await accepts(`a token signed with the imported ${alg} key`, resign(ctx.token1, key));
      const fresh = await signIn();
      ok(header(fresh).alg === alg && header(fresh).kid === key.kid, `sign-in with ${alg} in use: ${JSON.stringify(header(fresh))}`);
      await accepts(`the sign-in token of ${alg}`, fresh);
      const mint = await req("GET", `${PROJECT_URL}/rest/v1/rpc/whoami`, { headers: { apikey: PUB } });
      ok(mint.status === 200 && header(String(mint.json.authorization).replace(/^Bearer /, "")).alg === alg, `the minted token under ${alg}: ${redact(show(mint))}`);
      ctx[alg] = key;
    }
  });

  step("K-09 revoke the imported ES256 key: a token it signed is refused everywhere, then delete it", async () => {
    const tok = resign(ctx.token1, ctx.k2);
    await accepts("the token of the imported ES256 key before the revoke", tok);
    await change("PATCH ES256 -> revoked", () => kpatch(ctx.k2.kid, "revoked").then(async (r) => r.status === 400 ? kpatch(ctx.k2.kid, "previously_used").then(() => kpatch(ctx.k2.kid, "revoked")) : r));
    const v = await refuses("the token of the revoked ES256 key", tok);
    ok(v.rest === 401 && v.fn === 401, `the revoked key on PostgREST and the function: ${JSON.stringify(v)}`);
    await change("DELETE", () => kdelete(ctx.k2.kid));
    ok(!jwksKids((await jwks()).json).includes(ctx.k2.kid), "the JWKS lists the deleted key");
    await accepts("a token of the key in use", await signIn());
  });
} else if (MODE === "throttle") {
  SVC = ["rest", "storage", "realtime", "auth"];
  step("T-01 a new project starts with the node's default key: RS256 in use, the legacy secret previously used", async () => {
    const keys = await list();
    ok(keys.length === 2, `${keys.length} keys on a new project`);
    const inUse = byStatus(keys, "in_use")[0];
    const prev = byStatus(keys, "previously_used")[0];
    ok(inUse?.algorithm === "RS256" && prev?.algorithm === "HS256", `states: ${JSON.stringify(keys.map((k) => [k.algorithm, k.status]))}`);
    ctx.inUse = inUse.id; ctx.legacyId = prev.id;
    const lg = await kget("/legacy");
    ok(lg.status === 200 && lg.json?.status === "previously_used", `GET legacy: ${show(lg)}`);
    const j = await jwks();
    ok(JSON.stringify(jwksKids(j.json)) === JSON.stringify([ctx.inUse]) && j.json.keys[0].kty === "RSA" && j.json.keys[0].alg === "RS256", `the JWKS: ${redact(show(j))}`);
    noPrivate(j.json, "JWKS");
    await setupUserAndFunction();
    const t = await signIn();
    ok(header(t).alg === "RS256" && header(t).kid === ctx.inUse, `sign-in: ${JSON.stringify(header(t))}`);
    await accepts("the RS256 token", t);
    await accepts("the legacy anon key", await legacyAnon(), NO_AUTH.filter((s) => SVC.includes(s)));
  });

  step("T-02 the cooldown: a second change inside it is a 429 with Studio's text and Retry-After", async () => {
    await change("POST standby", () => kpost("", { algorithm: "ES256", status: "standby" }));
    const keys = await list();
    const sb = byStatus(keys, "standby")[0];
    const r = await kpatch(sb.id, "in_use");
    ok(r.status === 429, `the second change: ${show(r)}`);
    ok(/Please wait until \d{4}-\d\d-\d\dT[\d:.]+(Z|[+-]\d\d:\d\d) before attempting this request again\./.test(r.text), `the 429 text: ${r.text}`);
    const wait = Number(r.headers.get("retry-after"));
    ok(wait > 0 && wait <= 30, `Retry-After: ${r.headers.get("retry-after")}`);
    const still = byStatus(await list(), "in_use")[0];
    ok(still.id === ctx.inUse, "a refused change moved the key in use");
    ok((await kdelete(sb.id)).status === 429, "a delete inside the cooldown was not throttled");
    log(`  429, Retry-After ${wait}`);
    await sleep((wait + 1) * 1000);
    await change("PATCH standby -> in_use after the cooldown", () => kpatch(sb.id, "in_use"));
    await accepts("a token of the new key", await signIn());
  });
} else fail(`unknown mode ${MODE}`);

let n = 0;
for (const [name, fn] of steps) {
  log(`== ${name}`);
  await fn();
  n++;
}
log(`signing keys walk (${MODE}) passed (${n} steps)`);
