// Hardening: tokens and ids that could inject headers, paths that could change route, redirects,
// plain HTTP to other hosts, unbound fetch, close() racing the handshake, bodies that cannot be sent.

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmod, mkdir, mkdtemp, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { inspect } from "node:util";

import { ReyaBrowser, ReyaError } from "../src/index.js";
import { readTokenFile, resolveBaseUrl, resolveToken } from "../src/config.js";
import { FakeService, TOKEN, ok, sendJSON } from "./fake.js";

const SECRET = "tok-HIDDEN-0123456789";
const BAD_TOKENS = [SECRET + "\nX-Injected: 1", SECRET + "\r\nX: 1", "x\u0000" + SECRET, SECRET + " more", SECRET + "é", "\u007f" + SECRET];

function shown(e: unknown): string {
  return inspect(e, { depth: 10 }) + String((e as Error)?.stack) + JSON.stringify(e, Object.getOwnPropertyNames(e as object));
}

async function caught(p: Promise<unknown>): Promise<unknown> {
  try {
    await p;
  } catch (e) {
    return e;
  }
  throw new Error("no error");
}

let dir = "";
let svc: FakeService;
before(async () => {
  dir = await mkdtemp(join(tmpdir(), "rbhard-"));
  svc = await new FakeService().start();
});
after(async () => {
  await svc.stop();
  await rm(dir, { recursive: true, force: true });
});

async function put(name: string, text: string, mode = 0o600): Promise<string> {
  const p = join(dir, name);
  await writeFile(p, text);
  await chmod(p, mode);
  return p;
}

describe("tokens", () => {
  it("a token with whitespace or a control character is refused on every entry path, unseen, and nothing is sent", async () => {
    const before = svc.requests.length;
    for (const [i, bad] of BAD_TOKENS.entries()) {
      const file = await put(`t${i}`, bad);
      const entries: Record<string, () => Promise<unknown>> = {
        option: () => resolveToken(bad, undefined, {}),
        env: () => resolveToken(undefined, undefined, { REYA_BROWSER_API_TOKEN: bad }),
        file: () => resolveToken(undefined, file, {}),
        client: () => new ReyaBrowser({ baseUrl: svc.url, token: bad }).version(),
        "client token file": () => new ReyaBrowser({ baseUrl: svc.url, tokenFile: file }).snapshot(),
      };
      for (const [where, f] of Object.entries(entries)) {
        const e = await caught(f());
        assert.ok(e instanceof ReyaError && e.code === "UNAUTHORIZED", `${where}: ${String(e)}`);
        assert.ok(!shown(e).includes(SECRET), `${where}: the token shows`);
      }
    }
    assert.equal(svc.requests.length, before);
  });

  it("a client never used with a bad token does not leave an unhandled rejection", async () => {
    let unhandled = 0;
    const on = () => unhandled++;
    process.on("unhandledRejection", on);
    try {
      new ReyaBrowser({ baseUrl: svc.url, token: SECRET + "\n" + "x" });
      await new Promise((r) => setTimeout(r, 50));
    } finally {
      process.off("unhandledRejection", on);
    }
    assert.equal(unhandled, 0);
  });

  it("the token reaches only the authorization header, even when the service echoes headers", async () => {
    svc.echo("POST", "/v1/snapshot");
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
    const e = await caught(c.snapshot());
    assert.ok(e instanceof ReyaError && e.code === "ECHO");
    for (const r of svc.calls("/v1/snapshot")) {
      assert.deepEqual(Object.entries(r.headers).filter(([, v]) => String(v).includes(TOKEN)).map(([k]) => k), ["authorization"]);
      assert.equal(r.headers["x-injected"], undefined);
    }
    assert.ok(!inspect(c).includes(TOKEN) && !JSON.stringify(c).includes(TOKEN));
  });

  it("reads a token file through a descriptor that does not follow links, and refuses a FIFO without blocking", async () => {
    const real = await put("real", SECRET);
    const link = join(dir, "link");
    await symlink(real, link);
    const e = await caught(readTokenFile(link));
    assert.ok(e instanceof ReyaError && /symbolic link/.test(e.message) && !shown(e).includes(SECRET), String(e));
    if (process.platform !== "win32") {
      const fifo = join(dir, "fifo");
      execFileSync("mkfifo", ["-m", "600", fifo]);
      const f = await Promise.race([caught(readTokenFile(fifo)), new Promise((r) => setTimeout(() => r("blocked"), 3000))]);
      assert.ok(f instanceof ReyaError && /not a regular file/.test(f.message), String(f));
    }
    const big = await put("big", "x".repeat(5000));
    assert.match(String(await caught(readTokenFile(big))), /too large/);
  });
});

describe("addresses", () => {
  it("allows plain http:// to loopback only, unless dangerouslyAllowInsecureHttp", async () => {
    for (const u of ["http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1", "http://127.9.9.9:1", "https://example.com"]) {
      await resolveBaseUrl(u, {});
    }
    for (const u of ["http://example.com:9333", "http://10.0.0.5:9333", "http://[2001:db8::1]:1"]) {
      const e = await caught(resolveBaseUrl(u, {}));
      assert.ok(e instanceof ReyaError && e.code === "TLS_REQUIRED" && /dangerouslyAllowInsecureHttp/.test(e.hint), u);
      assert.equal(await resolveBaseUrl(u, {}, true), u);
    }
    const e = await caught(new ReyaBrowser({ baseUrl: "http://10.0.0.5:9", token: TOKEN }).snapshot());
    assert.ok(e instanceof ReyaError && e.code === "TLS_REQUIRED");
  });

  it("takes the recorded address only when it is loopback", async () => {
    const home = join(dir, "home");
    await mkdir(join(home, "run"), { recursive: true });
    await writeFile(join(home, "run", "daemon.json"), JSON.stringify({ http: "192.168.1.9:4000" }));
    assert.equal(await resolveBaseUrl(undefined, { REYA_BROWSER_HOME: home }), "http://127.0.0.1:9333");
    assert.equal(await resolveBaseUrl(undefined, { REYA_BROWSER_HOME: home }, true), "http://192.168.1.9:4000");
  });

  it("refuses URLs with control characters or bad ports, without echoing them", async () => {
    for (const u of ["http://127.0.0.1:99999", "http://127.0.0.1:1/\nX: " + SECRET, "http://127.0.0.1:1\t" + SECRET]) {
      const e = await caught(resolveBaseUrl(u, {}));
      assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS" && !e.message.includes(SECRET), u);
    }
  });
});

describe("requests", () => {
  it("refuses sessions that could change the route, and tools it does not know", async () => {
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
    const before = svc.requests.length;
    for (const bad of ["", ".", "..", "a/b", "a\n", "-a", "x".repeat(65), "a b"]) {
      assert.throws(() => c.useSession(bad), ReyaError, JSON.stringify(bad));
      await assert.rejects(c.streamEvents(bad), ReyaError);
    }
    for (const bad of ["open\n", "clients", "opens", "admin", "OPEN"]) {
      await assert.rejects(c.call(bad), (e: unknown) => e instanceof ReyaError && e.code === "INVALID_PARAMS" && !e.detail.includes(bad.trim()));
    }
    assert.equal(svc.requests.length, before);
  });

  it("takes stream types as one string", async () => {
    svc.route("GET", "/v1/sessions/s_one/events", (_q, res) => {
      res.writeHead(200, { "content-type": "text/event-stream", "x-rb-api": "1" });
      res.end('event: end\ndata: {"reason":"done"}\n\n');
    });
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
    const st = await c.streamEvents("s_one", { types: "download.*" });
    for await (const _ of st) void _;
    assert.match(svc.calls("/v1/sessions/s_one/events").at(-1)!.path, /types=download\.\*|types=download\.%2A/);
  });

  it("refuses a client id that could inject headers", async () => {
    const s = await new FakeService().start();
    try {
      s.answer("POST", "/v1/clients", 200, ok({ data: { client: "c_1\r\nX-Injected: 1" } }));
      const e = await caught(new ReyaBrowser({ baseUrl: s.url, token: TOKEN }).snapshot());
      assert.ok(e instanceof ReyaError && e.code === "BAD_RESPONSE", String(e));
      assert.equal(s.calls("/v1/snapshot").length, 0);
    } finally {
      await s.stop();
    }
  });

  it("does not follow a redirect on a stream either", async () => {
    const other = await new FakeService().start();
    try {
      svc.route("GET", "/v1/sessions/s_red/events", (_q, res) => {
        res.writeHead(302, { location: other.url + "/v1/sessions/s_red/events" });
        res.end();
      });
      const e = await caught(new ReyaBrowser({ baseUrl: svc.url, token: TOKEN }).streamEvents("s_red"));
      assert.ok(e instanceof ReyaError && e.code === "BAD_RESPONSE", String(e));
      assert.equal(other.requests.length, 0);
    } finally {
      await other.stop();
    }
  });

  it("calls a fetch that needs globalThis as this", async () => {
    const strict = function (this: unknown, input: Parameters<typeof fetch>[0], init?: Parameters<typeof fetch>[1]) {
      if (this !== globalThis) throw new TypeError("Illegal invocation");
      return fetch(input, init);
    };
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN, fetch: strict as typeof fetch });
    svc.answer("POST", "/v1/tabs", 200, ok());
    assert.equal((await c.tabs({ action: "list" })).ok, true);
  });

  it("an argument that cannot be encoded is an argument error, not a connection error", async () => {
    const c = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
    const cyclic: Record<string, unknown> = {};
    cyclic.self = cyclic;
    const e = await caught(c.call("eval", { expression: "1", extra: cyclic }));
    assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS", String(e));
    const big = await caught(c.call("eval", { expression: "1", n: 1n }));
    assert.ok(big instanceof ReyaError && big.code === "INVALID_PARAMS", String(big));
  });

  it("close() during the handshake ends the client the service made", async () => {
    const s = await new FakeService().start();
    try {
      let release!: () => void;
      const gate = new Promise<void>((r) => (release = r));
      s.route("POST", "/v1/clients", async (_q, res) => {
        await gate;
        sendJSON(res, 200, ok({ data: { client: "c_9" } }));
      });
      s.answer("DELETE", "/v1/clients/c_9", 200, ok());
      const c = new ReyaBrowser({ baseUrl: s.url, token: TOKEN });
      const connecting = c.connect();
      await new Promise((r) => setTimeout(r, 50));
      const closing = c.close();
      release();
      await assert.rejects(connecting, (e: unknown) => e instanceof ReyaError && e.code === "CLIENT_UNKNOWN");
      await closing;
      assert.equal(s.calls("/v1/clients/c_9").filter((r) => r.method === "DELETE").length, 1);
      assert.equal(c.clientId, undefined);
    } finally {
      await s.stop();
    }
  });
});
