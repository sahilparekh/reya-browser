// Unit tests of the client against a fake service.

import assert from "node:assert/strict";
import { chmod, mkdir, mkdtemp, rm, symlink, writeFile } from "node:fs/promises";
import { readFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { inspect } from "node:util";

import {
  ErrorCode,
  ReyaBrowser,
  ReyaCancelledError,
  ReyaConnectionError,
  ReyaError,
  ReyaTimeoutError,
  Session,
  TOOL_NAMES,
  VERSION,
  dataDir,
  runDir,
  secretRef,
  totpRef,
  type StreamItem,
} from "../src/index.js";
import { readTokenFile, resolveBaseUrl, resolveToken } from "../src/config.js";
import { FakeService, TOKEN, closed, err, ok, sendJSON } from "./fake.js";

let svc: FakeService;
let rb: ReyaBrowser;

async function fresh(): Promise<void> {
  if (svc) await svc.stop();
  svc = await new FakeService().start();
  rb = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN, name: "unit" });
}

describe("calls", () => {
  before(fresh);
  after(() => svc.stop());

  it("introduces itself once, then calls tools with its id and token", async () => {
    await fresh();
    svc.answer("POST", "/v1/open", 200, ok({ session: "a", url: "about:blank", changed: true,
      snapshot: { kind: "full", refs: 2, text: "x", truncated: false }, notices: [{ seq: 3, type: "tab.opened", text: "t1" }] }));
    const r = await rb.open({ url: "about:blank" });
    assert.equal(r.ok, true);
    assert.equal(r.snapshot?.refs, 2);
    assert.equal(r.notices?.[0]?.type, "tab.opened");
    await rb.open({ url: "about:blank" });
    assert.equal(svc.calls("/v1/clients").length, 1);
    assert.deepEqual(JSON.parse(svc.calls("/v1/clients")[0]!.body), { name: "unit" });
    const call = svc.calls("/v1/open")[0]!;
    assert.deepEqual(JSON.parse(call.body), { url: "about:blank" });
    assert.equal(call.headers["x-reya-client"], "c_1");
    assert.equal(call.headers.authorization, "Bearer " + TOKEN);
    assert.equal(call.headers["content-type"], "application/json");
    assert.equal(rb.clientId, "c_1");
  });

  it("sends wait's for as is", async () => {
    svc.answer("POST", "/v1/wait", 200, ok());
    await rb.wait({ for: "time", value: "10" });
    assert.deepEqual(JSON.parse(svc.calls("/v1/wait")[0]!.body), { for: "time", value: "10" });
  });

  it("throws the tool's error with its code, hint and result", async () => {
    svc.answer("POST", "/v1/click", 200, err("STALE_REF", "@e9 is not a ref of this tab", "Take a new snapshot.", { url: "https://x.test/" }));
    const e = await rb.click({ target: "@e9" }).catch((x: unknown) => x);
    assert.ok(e instanceof ReyaError);
    assert.equal(e.code, ErrorCode.STALE_REF);
    assert.equal(e.hint, "Take a new snapshot.");
    assert.equal(e.status, 200);
    assert.equal(e.result?.url, "https://x.test/");
    assert.match(e.message, /^STALE_REF: @e9 is not a ref of this tab/);
  });

  it("maps request errors, timeouts and cancellations by code", async () => {
    svc.answer("POST", "/v1/snapshot", 400, err("INVALID_PARAMS", 'unknown param "bogus"'), { "x-reya-error": "INVALID_PARAMS" });
    const e = await rb.call("snapshot", { bogus: 1 }).catch((x: unknown) => x);
    assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS" && e.status === 400);
    svc.answer("POST", "/v1/wait", 408, err("TIMEOUT", "too long"));
    await assert.rejects(rb.wait({ for: "time" }), ReyaTimeoutError);
    svc.answer("POST", "/v1/wait", 409, err("CANCELLED", "client ended"));
    await assert.rejects(rb.wait({ for: "time" }), ReyaCancelledError);
  });

  it("refuses an answer that is not the envelope, and another API version", async () => {
    svc.route("POST", "/v1/snapshot", (_q, res) => {
      res.writeHead(200, { "content-type": "text/html" });
      res.end("<html></html>");
    });
    await assert.rejects(rb.snapshot(), (e: unknown) => e instanceof ReyaError && e.code === "BAD_RESPONSE");
    svc.answer("POST", "/v1/snapshot", 200, ok(), { "x-rb-api": "2" });
    await assert.rejects(rb.snapshot(), (e: unknown) => e instanceof ReyaError && e.code === "SERVICE_VERSION_MISMATCH");
  });

  it("decodes images", async () => {
    svc.answer("POST", "/v1/screenshot", 200, ok({ image: { mime: "image/png", data: Buffer.from("PNGDATA").toString("base64") } }));
    const r = await rb.screenshot();
    assert.equal(Buffer.from(r.image!.data, "base64").toString(), "PNGDATA");
  });

  it("abandons a call at its timeout, closing the connection", async () => {
    let gone: Promise<boolean> = Promise.resolve(false);
    svc.route("POST", "/v1/wait", (req) => {
      gone = closed(req, 5000);
    });
    const t0 = Date.now();
    const e = await rb.wait({ for: "time", value: "60000" }, { timeoutMs: 300 }).catch((x: unknown) => x);
    assert.ok(e instanceof ReyaTimeoutError, String(e));
    assert.equal(e.status, undefined);
    assert.ok(Date.now() - t0 < 3000);
    assert.equal(await gone, true);
  });

  it("abandons a call when its signal aborts", async () => {
    let gone: Promise<boolean> = Promise.resolve(false);
    svc.route("POST", "/v1/wait", (req) => {
      gone = closed(req, 5000);
    });
    const ac = new AbortController();
    setTimeout(() => ac.abort(), 200);
    await assert.rejects(rb.wait({ for: "time", value: "60000" }, { signal: ac.signal }), ReyaCancelledError);
    assert.equal(await gone, true);
    await assert.rejects(rb.snapshot({}, { signal: ac.signal }), ReyaCancelledError);
  });

  it("uses the client's default timeout", async () => {
    svc.route("POST", "/v1/wait", () => {});
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN, timeoutMs: 200 });
    await assert.rejects(c.wait({ for: "time" }), ReyaTimeoutError);
  });

  it("reports a service that is not there", async () => {
    const c = new ReyaBrowser({ baseUrl: "http://127.0.0.1:9", token: TOKEN });
    const e = await c.snapshot().catch((x: unknown) => x);
    assert.ok(e instanceof ReyaConnectionError);
    assert.equal(e.code, "SERVICE_UNAVAILABLE");
  });

  it("binds a session handle, and creates sessions on /v1/sessions", async () => {
    svc.answer("POST", "/v1/sessions", 200, ok({ session: "s1", changed: true, data: { name: "s1" } }));
    svc.answer("POST", "/v1/click", 200, ok({ session: "s1" }));
    svc.answer("POST", "/v1/session", 200, ok({ session: "s1" }));
    const s = await rb.createSession({ name: "s1", headless: true, block: ["images"] });
    assert.ok(s instanceof Session);
    assert.equal(s.name, "s1");
    await s.click({ target: "@e1" });
    await s.close();
    assert.deepEqual(JSON.parse(svc.calls("/v1/sessions")[0]!.body), { name: "s1", headless: true, block: ["images"] });
    assert.deepEqual(JSON.parse(svc.calls("/v1/click").at(-1)!.body), { target: "@e1", session: "s1" });
    assert.deepEqual(JSON.parse(svc.calls("/v1/session")[0]!.body), { action: "close", name: "s1" });
  });

  it("refuses names that are not tools", async () => {
    const before = svc.requests.length;
    for (const name of ["admin/shutdown", "../v1/admin", "sessions", "clients", "Open", "", "sessions/s_1/secrets"]) {
      await assert.rejects(rb.call(name), (e: unknown) => e instanceof ReyaError && e.code === "INVALID_PARAMS");
    }
    assert.equal(svc.requests.length, before);
  });

  it("ends the client on close", async () => {
    await fresh();
    svc.answer("POST", "/v1/snapshot", 200, ok());
    svc.answer("DELETE", "/v1/clients/c_1", 200, ok({ data: { ended: true } }));
    await rb.snapshot();
    await rb.close();
    assert.equal(svc.calls("/v1/clients/c_1").length, 1);
    await assert.rejects(rb.snapshot(), ReyaError);
  });

  it("pings, lists tools and reads the version", async () => {
    await fresh();
    svc.answer("POST", "/v1/clients/c_1/ping", 200, ok({ data: { client: "c_1" } }));
    svc.answer("GET", "/v1/tools", 200, ok({ data: { tools: [{ name: "open" }] } }));
    svc.answer("GET", "/v1/version", 200, ok({ data: { version: "dev", api: 1 } }));
    await rb.ping();
    assert.deepEqual(await rb.listTools(), [{ name: "open" }]);
    assert.equal((await rb.version()).api, 1);
  });
});

describe("event streams", () => {
  before(fresh);
  after(() => svc.stop());

  it("yields events and gaps, and ends with the service's reason", async () => {
    svc.route("GET", "/v1/sessions/my-s/events", (_q, res) => {
      res.writeHead(200, { "content-type": "text/event-stream", "x-rb-api": "1" });
      res.write(": events of session s_1\n\n");
      res.write('id: 7\ndata: {"seq":7,"session":"s_1","tab":"t1","type":"tab.opened","ts":"t","data":{"url":"about:blank"}}\n\n');
      res.write(": ping\n\n");
      res.write('event: gap\ndata: {"oldest":20,"dropped":5}\n\n');
      res.write('id: 21\ndata: {"seq":21,"session":"s_1","type":"session.closed",');
      res.write('"ts":"t","data":null}\r\n\r\n');
      res.write('event: end\ndata: {"reason":"session closed"}\n\n');
      res.end();
    });
    const st = await rb.streamEvents("my-s", { types: ["tab.*", "session.*"], since: 5 });
    const items: StreamItem[] = [];
    for await (const it of st) items.push(it);
    assert.equal(items.length, 3);
    assert.deepEqual(items[0], { kind: "event", event: { seq: 7, session: "s_1", tab: "t1", type: "tab.opened", ts: "t", data: { url: "about:blank" } } });
    assert.deepEqual(items[1], { kind: "gap", gap: { oldest: 20, dropped: 5 } });
    assert.equal(st.endReason, "session closed");
    assert.equal(st.lastSeq, 21);
    const req = svc.calls("/v1/sessions/my-s/events")[0]!;
    assert.match(req.path, /types=tab\.\*%2Csession\.\*/);
    assert.match(req.path, /since=5/);
    assert.equal(req.headers.accept, "text/event-stream");
    assert.equal(req.headers["x-reya-client"], "c_1");
  });

  it("throws the error a refused stream carries", async () => {
    await assert.rejects(rb.streamEvents("nope"), (e: unknown) => e instanceof ReyaError && e.code === "ROUTE_NOT_FOUND");
  });

  it("closes a live stream", async () => {
    let gone: Promise<boolean> = Promise.resolve(false);
    svc.route("GET", "/v1/sessions/s/events", (req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream" });
      res.write('id: 1\ndata: {"seq":1,"session":"s","type":"x","ts":"t"}\n\n');
      gone = closed(req, 5000);
    });
    const st = await rb.streamEvents("s");
    for await (const it of st) {
      assert.equal(it.kind, "event");
      break;
    }
    assert.equal(await gone, true);
  });

  it("fails after the idle timeout, and on abort", async () => {
    svc.route("GET", "/v1/sessions/s/events", (_req, res) => {
      res.writeHead(200, { "content-type": "text/event-stream" });
      res.write(": hello\n\n");
    });
    const st = await rb.streamEvents("s", { idleTimeoutMs: 200 });
    await assert.rejects(async () => {
      for await (const _ of st) {
        /* nothing comes */
      }
    }, ReyaTimeoutError);
    const ac = new AbortController();
    const st2 = await rb.streamEvents("s", { signal: ac.signal, idleTimeoutMs: 0 });
    setTimeout(() => ac.abort(), 150);
    await assert.rejects(async () => {
      for await (const _ of st2) {
        /* nothing comes */
      }
    }, ReyaCancelledError);
  });
});

describe("token and secret hygiene", () => {
  it("never shows the token", async () => {
    const s = await new FakeService().start();
    try {
      s.answer("POST", "/v1/fill", 200, err("SECRET_UNKNOWN", "no secret ACME_PASS"));
      s.route("POST", "/v1/wait", () => {});
      const c = new ReyaBrowser({ baseUrl: s.url, token: TOKEN });
      const seen: string[] = [inspect(c, { showHidden: true, depth: 5 }), JSON.stringify(c), String(c)];
      for (const call of [
        () => c.fill({ target: "@e1", value: secretRef("ACME_PASS") }),
        () => c.wait({ for: "time" }, { timeoutMs: 100 }),
        () => new ReyaBrowser({ baseUrl: s.url, token: "tok-OTHER-0123456789" }).snapshot(),
      ]) {
        const e = await call().catch((x: unknown) => x);
        assert.ok(e instanceof ReyaError);
        seen.push(String(e), e.stack ?? "", inspect(e, { depth: 5 }), JSON.stringify(e));
      }
      seen.push(inspect(c, { showHidden: true, depth: 5 }));
      for (const x of seen) {
        assert.ok(!x.includes(TOKEN), x);
        assert.ok(!x.includes("tok-OTHER"), x);
      }
    } finally {
      await s.stop();
    }
  });

  it("builds placeholders and refuses values without echoing them", () => {
    assert.equal(secretRef("ACME_PASS"), "<secret>ACME_PASS</secret>");
    assert.equal(secretRef("ACME_LOGIN", "password"), "<secret>ACME_LOGIN.password</secret>");
    assert.equal(totpRef("ACME_2FA"), "<totp>ACME_2FA</totp>");
    for (const bad of ["hunter2-Value!", "acme pass", "Q", "1QZ", "Z".repeat(65)]) {
      assert.throws(() => secretRef(bad), (e: unknown) => e instanceof ReyaError && !e.message.includes(bad));
    }
  });
});

describe("finding the service and its token", () => {
  let dir: string;
  before(async () => {
    dir = await mkdtemp(join(tmpdir(), "rbsdk-"));
    await chmod(dir, 0o700);
  });
  after(() => rm(dir, { recursive: true, force: true }));

  async function put(name: string, text: string, mode = 0o600): Promise<string> {
    const p = join(dir, name);
    await writeFile(p, text);
    await chmod(p, mode);
    return p;
  }

  it("resolves directories per system", () => {
    assert.equal(dataDir({ REYA_BROWSER_HOME: "/h" }, "linux"), "/h");
    assert.equal(runDir({ REYA_BROWSER_HOME: "/h" }, "darwin"), "/h/run");
    assert.equal(dataDir({}, "darwin", "/u"), "/u/Library/Application Support/reya-browser");
    assert.equal(dataDir({}, "linux", "/u"), "/u/.local/share/reya-browser");
    assert.equal(dataDir({ XDG_DATA_HOME: "/x" }, "linux", "/u"), "/x/reya-browser");
    assert.equal(runDir({ XDG_RUNTIME_DIR: "/r" }, "linux", "/u"), "/r/reya-browser");
    assert.equal(dataDir({}, "win32", "/u"), undefined);
  });

  it("takes the URL from the option, the environment, the service's record, or the default", async () => {
    const env: Record<string, string> = { REYA_BROWSER_HOME: dir };
    assert.equal(await resolveBaseUrl(undefined, env), "http://127.0.0.1:9333");
    await mkdir(join(dir, "run"), { recursive: true });
    await writeFile(join(dir, "run", "daemon.json"), JSON.stringify({ http: "127.0.0.1:41234" }));
    assert.equal(await resolveBaseUrl(undefined, env), "http://127.0.0.1:41234");
    env.REYA_BROWSER_URL = "http://localhost:1/";
    assert.equal(await resolveBaseUrl(undefined, env), "http://localhost:1");
    assert.equal(await resolveBaseUrl("http://127.0.0.1:2/v1", env), "http://127.0.0.1:2");
    for (const bad of ["ftp://x", "http://user:pw@127.0.0.1:1", "http://127.0.0.1:1/?q=1", "nope"]) {
      await assert.rejects(resolveBaseUrl(bad, env), (e: unknown) => e instanceof ReyaError && !e.message.includes("pw"));
    }
  });

  it("takes the token from the option, the file option, the environment, or the default file", async () => {
    await put("api-token", "tok-FILE-0123456789\n");
    const env: Record<string, string> = { REYA_BROWSER_HOME: dir };
    assert.equal((await resolveToken(undefined, undefined, env)).reveal(), "tok-FILE-0123456789");
    env.REYA_BROWSER_API_TOKEN = "tok-ENV-0123456789";
    assert.equal((await resolveToken(undefined, undefined, env)).reveal(), "tok-ENV-0123456789");
    const other = await put("other", "tok-OTHER-0123456789");
    assert.equal((await resolveToken(undefined, other, env)).reveal(), "tok-OTHER-0123456789");
    assert.equal((await resolveToken("tok-ARG-0123456789", undefined, env)).reveal(), "tok-ARG-0123456789");
    // Two credentials passed at once are a mistake, not a precedence question.
    await assert.rejects(resolveToken("tok-ARG-0123456789", other, env), (e: unknown) => e instanceof ReyaError && e.code === "INVALID_PARAMS");
    const t = await resolveToken(undefined, undefined, env);
    assert.ok(!inspect(t).includes("tok-") && !JSON.stringify({ t }).includes("tok-") && !String(t).includes("tok-"));
  });

  it("checks token files like the service, without echoing them", async () => {
    const cases: Record<string, string> = {
      open: await put("open", "tok-OPEN-0123456789", 0o644),
      words: await put("words", "tok-TWO-0123 tok-WORDS-4567"),
      empty: await put("empty", "  \n"),
      dir,
      missing: join(dir, "nope"),
    };
    cases.link = join(dir, "link");
    await symlink(cases.empty!, cases.link);
    for (const [name, path] of Object.entries(cases)) {
      const e = await readTokenFile(path).catch((x: unknown) => x);
      assert.ok(e instanceof ReyaError, name);
      assert.equal(e.code, "UNAUTHORIZED", name);
      assert.ok(!e.message.includes("tok-"), name);
    }
  });
});

describe("generated surface", () => {
  const catalog = JSON.parse(readFileSync(new URL("../../catalog.json", import.meta.url.replace("/build-test/", "/")), "utf8")) as {
    tools: Array<{ name: string; description: string; inputSchema: { properties?: Record<string, unknown> } }>;
  };

  it("has one method per served tool, on the client and (with a session parameter) on sessions", () => {
    assert.deepEqual([...TOOL_NAMES], catalog.tools.map((t) => t.name));
    const c = new ReyaBrowser({ baseUrl: "http://127.0.0.1:1", token: TOKEN });
    for (const t of catalog.tools) {
      assert.equal(typeof (c as unknown as Record<string, unknown>)[t.name], "function", t.name);
      const s = c.useSession("x") as unknown as Record<string, unknown>;
      assert.equal(typeof s[t.name] === "function", "session" in (t.inputSchema.properties ?? {}), t.name);
    }
  });

  it("offers no operator functions", () => {
    const names = new Set<string>();
    for (let p: object | null = ReyaBrowser.prototype; p && p !== Object.prototype; p = Object.getPrototypeOf(p)) {
      for (const n of Object.getOwnPropertyNames(p)) names.add(n.toLowerCase());
    }
    for (const word of ["provide", "takeover", "dashboard", "webhook", "shutdown", "secrets", "recordings"]) {
      assert.deepEqual([...names].filter((n) => n.includes(word)), [], word);
    }
  });

  it("matches the package version", () => {
    const pkg = JSON.parse(readFileSync(new URL("../package.json", import.meta.url.replace("/build-test/", "/")), "utf8")) as { version: string };
    assert.equal(pkg.version, VERSION);
  });
});

// Keep the type-level surface honest: these must not compile.
export function typeChecks(c: ReyaBrowser, s: Session): void {
  // @ts-expect-error for takes only the listed conditions
  void c.wait({ for: "nope" });
  // @ts-expect-error click needs a target
  void s.click({});
  // @ts-expect-error a session handle fills in session itself
  void s.open({ session: "other" });
  void sendJSON;
}
