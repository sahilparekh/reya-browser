// Drives the real service, built from this repository, on a real browser.
//
// It builds the binary (or takes REYA_BROWSER_BIN), runs `reya-browser daemon` on a temporary
// data directory with a free port, and drives a headless session on a page served from this
// process. It is skipped when Go is missing (and no binary is given), when no browser is
// installed, or when REYA_SDK_SKIP_INTEGRATION=1.

import assert from "node:assert/strict";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { ReyaBrowser, ReyaError, ReyaTimeoutError, type Session, type StreamItem } from "../src/index.js";

const here = fileURLToPath(new URL(".", import.meta.url));
const pkgDir = join(here, here.includes("build-test") ? "../.." : "..");
const repo = join(pkgDir, "..", "..");

const PAGE = `<!doctype html><html><head><title>SDK test page</title></head><body>
<h1>Hello from the SDK test</h1>
<label>Name <input id="name" name="name"></label>
<button id="go" onclick="document.getElementById('out').textContent='Hi ' + document.getElementById('name').value">Greet</button>
<p id="out"></p>
</body></html>`;

function haveGo(): boolean {
  try {
    execFileSync("go", ["version"], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
}

const skip = process.env.REYA_SDK_SKIP_INTEGRATION === "1" ? "REYA_SDK_SKIP_INTEGRATION=1" : !process.env.REYA_BROWSER_BIN && !haveGo() ? "no Go toolchain and no REYA_BROWSER_BIN" : false;

function listening(state: string): boolean {
  try {
    return Boolean((JSON.parse(readFileSync(state, "utf8")) as { http?: string }).http);
  } catch {
    return false;
  }
}

describe("against the real service", { skip }, () => {
  let home = "";
  let daemon: ChildProcess | undefined;
  let site: Server | undefined;
  let page = "";
  const saved: Record<string, string | undefined> = {};

  before(async () => {
    try {
      await start();
    } catch (e) {
      await stopAll(); // the after hook does not run when this one fails: leave nothing behind
      throw e;
    }
  });

  async function start(): Promise<void> {
    // A short directory: the service's Unix socket path must stay under ~100 bytes.
    home = mkdtempSync(join(tmpdir(), "rbsdk-"));
    chmodSync(home, 0o700);
    let bin = process.env.REYA_BROWSER_BIN;
    if (!bin) {
      bin = join(home, "reya-browser");
      execFileSync("go", ["build", "-o", bin, "./cmd/reya-browser"], { cwd: repo, stdio: "inherit" });
    }
    writeFileSync(join(home, "config.toml"), '[server]\nport = 0\n[browser]\nheadless = "true"\n[secrets]\nsource = "off"\n[dashboard]\nenabled = false\n');
    const env: NodeJS.ProcessEnv = { ...process.env, REYA_BROWSER_HOME: home };
    delete env.REYA_BROWSER_API_TOKEN;
    delete env.REYA_BROWSER_URL;
    daemon = spawn(bin, ["daemon", "--log-file", join(home, "daemon.log")], { env, stdio: "ignore" });
    const state = join(home, "run", "daemon.json");
    const deadline = Date.now() + 30_000;
    // The service records its state before it listens, and its TCP address once it does.
    while (!listening(state)) {
      if (daemon.exitCode !== null || Date.now() > deadline) throw new Error("the service did not start");
      await new Promise((r) => setTimeout(r, 100));
    }
    // Let the client find the service and its token the way it does by default.
    for (const k of ["REYA_BROWSER_HOME", "REYA_BROWSER_API_TOKEN", "REYA_BROWSER_URL"]) {
      saved[k] = process.env[k];
      delete process.env[k];
    }
    process.env.REYA_BROWSER_HOME = home;
    const srv = createServer((_req, res) => {
      res.writeHead(200, { "content-type": "text/html; charset=utf-8" });
      res.end(PAGE);
    });
    site = srv;
    await new Promise<void>((r) => srv.listen(0, "127.0.0.1", r));
    page = `http://127.0.0.1:${(srv.address() as AddressInfo).port}/page`;
  }

  after(stopAll);

  async function stopAll(): Promise<void> {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    const srv = site;
    site = undefined;
    srv?.closeAllConnections();
    await new Promise<void>((r) => (srv ? srv.close(() => r()) : r()));
    if (daemon && daemon.exitCode === null) {
      const exited = new Promise((r) => daemon!.once("exit", r));
      daemon.kill("SIGTERM");
      const t = setTimeout(() => daemon!.kill("SIGKILL"), 30_000);
      await exited;
      clearTimeout(t);
    }
    if (home && existsSync(home)) rmSync(home, { recursive: true, force: true });
    home = "";
  }

  async function session(rb: ReyaBrowser, name: string, t: { skip: (m: string) => void }): Promise<Session | undefined> {
    try {
      return await rb.createSession({ name, headless: true });
    } catch (e) {
      if (e instanceof ReyaError && e.code === "BROWSER_NOT_FOUND") {
        t.skip("no browser installed");
        return undefined;
      }
      throw e;
    }
  }

  it("serves the tools sdk/catalog.json lists", async () => {
    const want = (JSON.parse(readFileSync(join(repo, "sdk", "catalog.json"), "utf8")) as { tools: unknown[] }).tools;
    const rb = new ReyaBrowser();
    try {
      assert.deepEqual(await rb.listTools(), want, "the service serves other tools than sdk/catalog.json lists: run go generate ./sdk/...");
    } finally {
      await rb.close();
    }
  });

  it("drives a page", async (t) => {
    const rb = new ReyaBrowser({ name: "sdk-it-ts", timeoutMs: 120_000 });
    try {
      assert.equal((await rb.version()).api, 1);
      const s = await session(rb, "ts-it", t);
      if (!s) return;
      const stream = await s.streamEvents({ types: ["tab.*", "session.*", "lease.*"] });
      const items: StreamItem[] = [];
      const reading = (async () => {
        for await (const it of stream) items.push(it);
      })();

      const r = await s.open({ url: page });
      console.log(`open: ok=${r.ok} url=${r.url} title=${JSON.stringify(r.title)} refs=${r.snapshot?.refs}`);
      assert.equal(r.title, "SDK test page");
      const lines = (r.snapshot?.text ?? "").split("\n");
      const ref = (want: string) => lines.find((l) => l.includes(want))?.split(/\s+/).find((w) => w.startsWith("@e"));
      const input = ref("textbox");
      const button = ref("Greet");
      assert.ok(input && button, r.snapshot?.text);
      await s.fill({ target: input, value: "Ada" });
      await s.click({ target: button });
      const out = await s.eval({ expression: "document.getElementById('out').textContent" });
      console.log(`eval: ${JSON.stringify(out.data)}`);
      assert.deepEqual(out.data, { value: "Hi Ada" });
      const text = await s.read({ format: "text" });
      assert.match(text.text ?? "", /Hello from the SDK test/);
      const shot = await s.screenshot({ format: "png" });
      const png = Buffer.from(shot.image!.data, "base64");
      assert.equal(png.subarray(0, 4).toString("latin1"), "\x89PNG");
      console.log(`screenshot: ${shot.image!.mime}, ${png.length} bytes`);

      const e = await s.click({ target: "@e999" }).catch((x: unknown) => x);
      assert.ok(e instanceof ReyaError && e.code && e.hint, String(e));
      console.log(`expected error: ${(e as Error).message}`);

      const t0 = Date.now();
      await assert.rejects(s.wait({ for: "time", value: "20000" }, { timeoutMs: 1000 }), ReyaTimeoutError);
      console.log(`client timeout after ${((Date.now() - t0) / 1000).toFixed(1)}s`);
      const ac = new AbortController();
      setTimeout(() => ac.abort(), 500);
      await assert.rejects(s.wait({ for: "time", value: "20000" }, { signal: ac.signal }), (x: unknown) => x instanceof ReyaError && x.code === "CANCELLED");
      assert.equal((await s.snapshot()).ok, true);

      await s.close();
      await reading;
      const types = items.flatMap((i) => (i.kind === "event" ? [i.event.type] : []));
      console.log(`stream: ${types.length} events, end: ${stream.endReason}; types ${[...new Set(types)].sort().join(", ")}`);
      assert.equal(stream.endReason, "session closed");
      assert.ok(types.includes("session.closed"));
    } finally {
      await rb.close();
    }
  });
});
