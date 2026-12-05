// Remote use: API keys and where they may go, TLS with a test CA made at test time, the remote
// access error codes, Retry-After, whoami and streams ended by a revoked key.

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { chmod, mkdtemp, rm, symlink, writeFile } from "node:fs/promises";
import { createServer as createTcpServer, type AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { inspect } from "node:util";

import {
  ReyaAuthError,
  ReyaBrowser,
  ReyaConnectionError,
  ReyaError,
  ReyaForbiddenError,
  ReyaRateLimitError,
} from "../src/index.js";
import { resolveCredential } from "../src/config.js";
import { FakeService, KEY, TOKEN, err, ok, sendJSON } from "./fake.js";
import { type Certs, hasOpenssl, makeCerts } from "./tls.js";

const OTHER_KEY = "rbk_fedcba9876543210_" + "AnotherSecretPartForUnitTests-0123456789abc";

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
before(async () => {
  dir = await mkdtemp(join(tmpdir(), "rbremote-"));
});
after(async () => {
  await rm(dir, { recursive: true, force: true });
});

async function put(name: string, content: string, mode = 0o600): Promise<string> {
  const p = join(dir, name);
  await writeFile(p, content);
  await chmod(p, mode);
  return p;
}

describe("credentials", () => {
  it("come from one option, else the key file, the key, the token", async () => {
    const kf = await put("k", KEY + "\n");
    const okf = await put("ok", OTHER_KEY);
    const tf = await put("t", TOKEN);
    const env = { REYA_BROWSER_KEY_FILE: okf, REYA_BROWSER_KEY: KEY, REYA_BROWSER_API_TOKEN: TOKEN, REYA_BROWSER_HOME: dir };
    const got = async (o: Parameters<typeof resolveCredential>[0], e: Record<string, string> = env) => {
      const t = await resolveCredential(o, e);
      return [t.kind, t.reveal()];
    };
    // Explicit options beat every environment variable.
    assert.deepEqual(await got({ apiKey: KEY }), ["key", KEY]);
    assert.deepEqual(await got({ apiKeyFile: kf }), ["key", KEY]);
    assert.deepEqual(await got({ token: TOKEN }), ["token", TOKEN]);
    assert.deepEqual(await got({ tokenFile: tf }), ["token", TOKEN]);
    // Then the key file, the key, the token.
    assert.deepEqual(await got({}), ["key", OTHER_KEY]);
    assert.deepEqual(await got({}, { REYA_BROWSER_KEY: KEY, REYA_BROWSER_API_TOKEN: TOKEN }), ["key", KEY]);
    assert.deepEqual(await got({}, { REYA_BROWSER_API_TOKEN: TOKEN }), ["token", TOKEN]);
    const e = await caught(got({ apiKey: KEY, token: TOKEN }));
    assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS");
    const e2 = await caught(new ReyaBrowser({ baseUrl: "http://127.0.0.1:9", apiKey: KEY, tokenFile: tf }).version());
    assert.ok(e2 instanceof ReyaError && e2.code === "INVALID_PARAMS");
  });

  it("refuses bad keys without showing them", async () => {
    const bad = [KEY + "\nX-Injected: 1", KEY.slice(0, 30) + "\r\n" + KEY.slice(30), KEY.slice(0, -1), "rbk_XYZ_" + KEY.slice(21), TOKEN, KEY.replace("rbk_", "rbx_"), KEY + "\u0000"];
    for (const b of bad) {
      const f = await put("b", b);
      for (const [o, env] of [[{ apiKey: b }, {}], [{}, { REYA_BROWSER_KEY: b }], [{ apiKeyFile: f }, {}]] as const) {
        const e = await caught(resolveCredential(o, env));
        assert.ok(e instanceof ReyaAuthError && e.code === "UNAUTHORIZED", JSON.stringify(b));
        assert.ok(!shown(e).includes(KEY.slice(21, 40)));
      }
    }
  });

  it("holds key files to the token file rules", { skip: process.platform === "win32" }, async () => {
    for (const mode of [0o640, 0o604, 0o644]) {
      const p = await put("open" + mode.toString(8), KEY, mode);
      for (const [o, env] of [[{ apiKeyFile: p }, {}], [{}, { REYA_BROWSER_KEY_FILE: p }]] as const) {
        const e = await caught(resolveCredential(o, env));
        assert.ok(e instanceof ReyaAuthError && /open to other users/.test(e.message), String(e));
        assert.ok(!shown(e).includes(KEY.slice(21)));
      }
    }
    const link = join(dir, "link");
    await symlink(await put("real", KEY), link);
    const e = await caught(resolveCredential({ apiKeyFile: link }, {}));
    assert.ok(e instanceof ReyaAuthError && /symbolic link/.test(e.message));
  });
});

describe("key hygiene", () => {
  let svc: FakeService;
  before(async () => {
    svc = await new FakeService().start();
  });
  after(() => svc.stop());

  it("sends the key in the Authorization header only, and never shows it", async () => {
    svc.echo("POST", "/v1/snapshot");
    const rb = new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY });
    const seen = [inspect(rb, { depth: 10 }), String(rb), JSON.stringify(rb)];
    // The echo answer repeats the headers in its own error, by design: only where the key went
    // matters there. Refusals of the client's own making must not show it.
    await assert.rejects(rb.snapshot(), ReyaError);
    assert.equal(rb.credential, "key");
    seen.push(inspect(rb, { depth: 10 }));
    svc.answer("POST", "/v1/click", 401, err("UNAUTHORIZED", "a valid bearer token is required"));
    for (const f of [() => rb.click({ target: "@e1" }), () => rb.streamEvents("s_1", { types: ["x"] }), () => new ReyaBrowser({ baseUrl: "http://127.0.0.1:9", apiKey: KEY }).version()]) {
      seen.push(shown(await caught(f())));
    }
    assert.equal(seen.length, 7);
    for (const s of seen) assert.ok(!s.includes(KEY.slice(21)), s);
    for (const r of svc.requests) {
      assert.deepEqual(Object.entries(r.headers).filter(([, v]) => String(v).includes(KEY)).map(([k]) => k), ["authorization"]);
    }
  });

  it("does not follow a redirect with the key", async () => {
    const other = await new FakeService().start();
    try {
      svc.route("GET", "/v1/auth", (_q, res) => {
        res.writeHead(308, { location: other.url + "/v1/auth", "content-length": "0" });
        res.end();
      });
      const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).whoami());
      assert.ok(e instanceof ReyaError && e.code === "BAD_RESPONSE", String(e));
      assert.deepEqual(other.requests, []);
    } finally {
      await other.stop();
    }
  });

  it("does not send a key in clear to another host", async () => {
    for (const u of ["http://192.0.2.10:9333", "http://browser.example.com:9333"]) {
      const e = await caught(new ReyaBrowser({ baseUrl: u, apiKey: KEY, timeoutMs: 2000 }).version());
      assert.ok(e instanceof ReyaAuthError && e.code === "TLS_REQUIRED", String(e));
      assert.match(e.hint, /dangerouslyAllowInsecureHttp/);
    }
  });
});

describe("TLS", { skip: hasOpenssl() ? false : "no openssl command to make a test CA" }, () => {
  let certs: Certs;
  let svc: FakeService;
  let tlsDir = "";
  before(async () => {
    tlsDir = await mkdtemp(join(tmpdir(), "rbtls-"));
    certs = makeCerts(tlsDir)!;
    svc = await new FakeService({ key: readFileSync(certs.key, "utf8"), cert: readFileSync(certs.cert, "utf8") }).start();
    svc.answer("GET", "/v1/version", 200, ok({ data: { version: "dev", api: 1 } }));
    svc.answer("DELETE", "/v1/clients/c_1", 200, ok());
  });
  after(async () => {
    await svc.stop();
    await rm(tlsDir, { recursive: true, force: true });
  });

  it("speaks https with the CA passed or from the environment", async () => {
    assert.match(svc.url, /^https:/);
    assert.equal((await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, caFile: certs.ca }).version()).api, 1);
    const old = process.env.REYA_BROWSER_CA_FILE;
    process.env.REYA_BROWSER_CA_FILE = certs.ca;
    try {
      assert.equal((await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).version()).api, 1);
    } finally {
      if (old === undefined) delete process.env.REYA_BROWSER_CA_FILE;
      else process.env.REYA_BROWSER_CA_FILE = old;
    }
    assert.equal(svc.requests[0]!.headers.authorization, "Bearer " + KEY);
    // A tool call and an event stream go through the same transport.
    svc.answer("POST", "/v1/snapshot", 200, ok({ data: { refs: 0 } }));
    svc.route("GET", "/v1/sessions/s/events", (_q, res) => {
      res.writeHead(200, { "content-type": "text/event-stream", "x-rb-api": "1" });
      res.write('id: 1\ndata: {"seq":1,"session":"s","type":"tab.opened","ts":"t"}\n\nevent: end\ndata: {"reason":"session closed"}\n\n');
      res.end();
    });
    const rb = new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, caFile: certs.ca });
    assert.equal((await rb.snapshot()).ok, true);
    const items = [];
    for await (const it of await rb.streamEvents("s")) items.push(it);
    assert.equal(items.length, 1);
    await rb.close();
  });

  it("refuses an untrusted certificate before sending anything", async () => {
    const before = svc.requests.length;
    for (const caFile of [undefined, certs.otherCa]) {
      const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, ...(caFile ? { caFile } : {}), timeoutMs: 5000 }).version());
      assert.ok(e instanceof ReyaConnectionError && e.code === "TLS_UNTRUSTED", shown(e));
      assert.match(e.hint, /caFile/);
    }
    assert.equal(svc.requests.length, before);
  });

  it("checks the host name", async () => {
    const wrong = await new FakeService({ key: readFileSync(certs.wrongKey, "utf8"), cert: readFileSync(certs.wrongCert, "utf8") }).start();
    try {
      const e = await caught(new ReyaBrowser({ baseUrl: wrong.url, apiKey: KEY, caFile: certs.ca, timeoutMs: 5000 }).version());
      assert.ok(e instanceof ReyaConnectionError && e.code === "TLS_UNTRUSTED", shown(e));
      assert.deepEqual(wrong.requests, []);
    } finally {
      await wrong.stop();
    }
  });

  it("reports a bad CA file clearly, and refuses caFile with a custom fetch", async () => {
    const notPem = await put("not-pem", "not a certificate", 0o644);
    for (const caFile of [notPem, join(dir, "missing.pem")]) {
      const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, caFile }).version());
      assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS", String(e));
    }
    const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, caFile: certs.ca, fetch: globalThis.fetch }).version());
    assert.ok(e instanceof ReyaError && e.code === "INVALID_PARAMS" && /caFile or fetch/.test(e.message));
  });

  it("says to use https:// when plain http reaches a TLS listener", async () => {
    // What the service's TLS listener answers to a plain-HTTP request.
    const srv = createTcpServer((c) => {
      c.once("data", () => c.end("HTTP/1.0 400 Bad Request\r\n\r\nClient sent an HTTP request to an HTTPS server.\n"));
    });
    await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
    try {
      const url = `http://127.0.0.1:${(srv.address() as AddressInfo).port}`;
      const e = await caught(new ReyaBrowser({ baseUrl: url, apiKey: KEY, timeoutMs: 5000 }).version());
      assert.ok(e instanceof ReyaError && /https:\/\//.test(e.hint), shown(e));
    } finally {
      await new Promise((r) => srv.close(r));
    }
  });
});

describe("error codes", () => {
  let svc: FakeService;
  before(async () => {
    svc = await new FakeService().start();
  });
  after(() => svc.stop());

  it("give remote access refusals their classes and Retry-After", async () => {
    const cases: Array<[string, number, new (...a: never[]) => ReyaError]> = [
      ["UNAUTHORIZED", 401, ReyaAuthError],
      ["AUTH_LOCKED", 429, ReyaAuthError],
      ["TLS_REQUIRED", 403, ReyaAuthError],
      ["REMOTE_KEY_REQUIRED", 403, ReyaAuthError],
      ["OPERATOR_LOCAL_ONLY", 403, ReyaAuthError],
      ["RATE_LIMITED", 429, ReyaRateLimitError],
      ["API_BUSY", 429, ReyaRateLimitError],
      ["SESSION_LIMIT", 429, ReyaRateLimitError],
      ["PROFILE_NOT_ALLOWED", 200, ReyaForbiddenError],
      ["SECRET_NOT_ALLOWED", 200, ReyaForbiddenError],
    ];
    for (const [code, status, cls] of cases) {
      svc.answer("POST", "/v1/click", status, err(code, "refused: " + code, "the hint"), status === 429 ? { "retry-after": "7" } : {});
      const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).click({ target: "@e1" }));
      assert.ok(e instanceof cls, code);
      assert.deepEqual([(e as ReyaError).code, (e as ReyaError).hint, (e as ReyaError).retryAfter], [code, "the hint", status === 429 ? 7 : undefined]);
    }
  });

  it("pass a narrowed key's refusal through as the service gave it", async () => {
    svc.requests.length = 0;
    svc.answer("POST", "/v1/click", 403, err("TOOL_DISABLED", "click is turned off in this server", "the service's hint"));
    const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).click({ target: "@e1" }));
    assert.ok(e instanceof ReyaError && e.code === "TOOL_DISABLED" && e.status === 403 && e.hint === "the service's hint");
    assert.equal(svc.calls("/v1/click").length, 1);
  });
});

describe("Retry-After", () => {
  let svc: FakeService;
  before(async () => {
    svc = await new FakeService().start();
  });
  after(() => svc.stop());

  function limitedThenOk(method: string, path: string, refusals: number, code = "RATE_LIMITED", after = "0"): void {
    let n = 0;
    svc.route(method, path, (_q, res) => {
      n++;
      if (n <= refusals) sendJSON(res, 429, err(code, "slow down", "", { data: { retry_after_s: Number(after) } }), { "retry-after": after });
      else sendJSON(res, 200, ok({ data: { n, version: "x", api: 1 } }));
    });
  }

  it("repeats safe calls after Retry-After", async () => {
    for (const path of ["/v1/snapshot", "/v1/read"]) {
      limitedThenOk("POST", path, 2);
      const rb = new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY });
      const res = path === "/v1/snapshot" ? await rb.snapshot() : await rb.read();
      assert.equal(res.ok, true);
    }
    limitedThenOk("GET", "/v1/version", 1);
    assert.equal((await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).version()).api, 1);
  });

  it("waits for Retry-After", async () => {
    limitedThenOk("POST", "/v1/snapshot", 1, "RATE_LIMITED", "1");
    const t0 = Date.now();
    assert.equal((await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).snapshot()).ok, true);
    assert.ok(Date.now() - t0 >= 900);
  });

  it("does not repeat what is not safe, allowed or possible", async () => {
    // A call that changes the page.
    svc.requests.length = 0;
    limitedThenOk("POST", "/v1/click", 99);
    const e = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).click({ target: "@e1" }));
    assert.ok(e instanceof ReyaRateLimitError && e.code === "RATE_LIMITED");
    assert.equal(svc.calls("/v1/click").length, 1);
    // Retries turned off; more refusals than retries; a wait longer than allowed.
    for (const [o, refusals, after, calls] of [
      [{ rateLimitRetries: 0 }, 1, "0", 1],
      [{}, 5, "0", 3],
      [{ maxRetryWaitMs: 2000 }, 1, "30", 1],
    ] as const) {
      svc.requests.length = 0;
      limitedThenOk("POST", "/v1/snapshot", refusals, "RATE_LIMITED", after);
      await assert.rejects(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, ...o }).snapshot(), ReyaRateLimitError);
      assert.equal(svc.calls("/v1/snapshot").length, calls, JSON.stringify(o));
    }
    // Never: a locked address, a refused credential, a full service.
    for (const code of ["AUTH_LOCKED", "UNAUTHORIZED", "API_BUSY", "SESSION_LIMIT"]) {
      svc.requests.length = 0;
      limitedThenOk("POST", "/v1/snapshot", 1, code);
      const e2 = await caught(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).snapshot());
      assert.ok(e2 instanceof ReyaError && e2.code === code);
      assert.equal(svc.calls("/v1/snapshot").length, 1, code);
    }
    assert.throws(() => new ReyaBrowser({ rateLimitRetries: -1 }), ReyaError);
  });

  it("stays within the call's timeout and its signal", async () => {
    limitedThenOk("POST", "/v1/snapshot", 1, "RATE_LIMITED", "3");
    let t0 = Date.now();
    await assert.rejects(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY, timeoutMs: 1000 }).snapshot(), ReyaRateLimitError);
    assert.ok(Date.now() - t0 < 1000);
    limitedThenOk("POST", "/v1/snapshot", 1, "RATE_LIMITED", "3");
    const ac = new AbortController();
    setTimeout(() => ac.abort(), 200);
    t0 = Date.now();
    await assert.rejects(new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).snapshot({}, { signal: ac.signal }), (e: unknown) => e instanceof ReyaError && e.code === "CANCELLED");
    assert.ok(Date.now() - t0 < 2000);
  });
});

describe("whoami", () => {
  it("describes the key", async () => {
    const svc = await new FakeService().start();
    try {
      svc.answer("GET", "/v1/auth", 200, ok({ data: {
        credential: "key", remote: true, tls: true,
        key: { id: "0123456789abcdef", name: "ci", role: "agent", status: "active", created: "2026-12-01T00:00:00Z",
          expires: "2027-03-01T00:00:00Z", generation: 2,
          restrict: { tools: ["open", "snapshot"], profiles: ["*"], secrets: ["ACME_PASS"], rate_per_min: 60, max_sessions: 2, cidrs: ["10.0.0.0/8"] } },
      } }));
      const info = await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).whoami();
      assert.deepEqual([info.credential, info.remote, info.tls], ["key", true, true]);
      assert.deepEqual([info.key?.id, info.key?.name, info.key?.generation, info.key?.expires, info.key?.revoked], ["0123456789abcdef", "ci", 2, "2027-03-01T00:00:00Z", undefined]);
      assert.deepEqual(info.key?.restrict, {
        cidrs: ["10.0.0.0/8"], tools: ["open", "snapshot"], profiles: ["*"], secrets: ["ACME_PASS"], ratePerMin: 60, maxSessions: 2, maxClients: 0, maxStreams: 0,
      });
      svc.answer("GET", "/v1/auth", 200, ok({ data: { credential: "agent_token", remote: false, tls: false } }));
      assert.equal((await new ReyaBrowser({ baseUrl: svc.url, token: TOKEN }).whoami()).key, undefined);
    } finally {
      await svc.stop();
    }
  });
});

describe("a stream ended by a revoked key", () => {
  it("throws, and does not reconnect", async () => {
    const svc = await new FakeService().start();
    try {
      const stream = (reason: string) => {
        svc.route("GET", "/v1/sessions/s_1/events", (_q, res) => {
          res.writeHead(200, { "content-type": "text/event-stream", "x-rb-api": "1" });
          res.write('id: 1\ndata: {"seq":1,"session":"s_1","type":"tab.opened","ts":"t"}\n\n');
          res.write(`event: end\ndata: {"reason":"${reason}"}\n\n`);
          res.end();
        });
      };
      stream("key no longer valid");
      const st = await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).streamEvents("s_1");
      const items = [];
      const e = await caught((async () => {
        for await (const it of st) items.push(it);
      })());
      assert.ok(e instanceof ReyaAuthError && e.code === "UNAUTHORIZED" && /does not reconnect/.test(e.hint), String(e));
      assert.deepEqual([items.length, st.endReason], [1, "key no longer valid"]);
      assert.equal(svc.calls("/v1/sessions/s_1/events").length, 1);
      stream("session closed");
      const st2 = await new ReyaBrowser({ baseUrl: svc.url, apiKey: KEY }).streamEvents("s_1");
      let n = 0;
      for await (const _ of st2) n++;
      assert.deepEqual([n, st2.endReason], [1, "session closed"]);
    } finally {
      await svc.stop();
    }
  });
});
