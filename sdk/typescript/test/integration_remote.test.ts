// Remote use against the real service: TLS on loopback with a certificate from a test CA, and an
// API key made with `reya-browser key create`, narrowed to a few tools.
//
// Skipped with REYA_SDK_SKIP_INTEGRATION=1, without Go (and no REYA_BROWSER_BIN), or without the
// openssl command; the stream test also without a browser.

import assert from "node:assert/strict";
import { execFileSync, spawn, type ChildProcess } from "node:child_process";
import { chmodSync, existsSync, mkdtempSync, readFileSync, renameSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, before, describe, it } from "node:test";
import { fileURLToPath } from "node:url";

import { ReyaAuthError, ReyaBrowser, ReyaConnectionError, ReyaError, type ClientOptions } from "../src/index.js";
import { type Certs, hasOpenssl, makeCerts } from "./tls.js";

const here = fileURLToPath(new URL(".", import.meta.url));
const pkgDir = join(here, here.includes("build-test") ? "../.." : "..");
const repo = join(pkgDir, "..", "..");

const CLEARED = ["REYA_BROWSER_HOME", "REYA_BROWSER_API_TOKEN", "REYA_BROWSER_URL", "REYA_BROWSER_KEY", "REYA_BROWSER_KEY_FILE", "REYA_BROWSER_CA_FILE"];

function haveGo(): boolean {
  try {
    execFileSync("go", ["version"], { stdio: "ignore" });
    return true;
  } catch {
    return false;
  }
}

const skip =
  process.env.REYA_SDK_SKIP_INTEGRATION === "1"
    ? "REYA_SDK_SKIP_INTEGRATION=1"
    : !process.env.REYA_BROWSER_BIN && !haveGo()
      ? "no Go toolchain and no REYA_BROWSER_BIN"
      : !hasOpenssl()
        ? "no openssl command to make a test CA"
        : false;

function recordedAddress(state: string): string {
  try {
    return (JSON.parse(readFileSync(state, "utf8")) as { http?: string }).http ?? "";
  } catch {
    return "";
  }
}

describe("remote use against the real service", { skip }, () => {
  let home = "";
  let bin = "";
  let env: NodeJS.ProcessEnv = {};
  let daemon: ChildProcess | undefined;
  let certs: Certs;
  let url = "";
  let keyFile = "";
  const saved: Record<string, string | undefined> = {};

  function cli(...args: string[]): string {
    return execFileSync(bin, args, { env, encoding: "utf8", stdio: ["ignore", "pipe", "pipe"], timeout: 60_000 });
  }

  function client(o: ClientOptions = {}): ReyaBrowser {
    return new ReyaBrowser({ baseUrl: url, apiKeyFile: keyFile, caFile: certs.ca, timeoutMs: 60_000, ...o });
  }

  before(async () => {
    try {
      await start();
    } catch (e) {
      await stopAll(); // the after hook does not run when this one fails: leave nothing behind
      throw e;
    }
  });

  async function start(): Promise<void> {
    home = mkdtempSync(join(tmpdir(), "rbsdk-")); // short: the service's socket path is limited
    chmodSync(home, 0o700);
    bin = process.env.REYA_BROWSER_BIN ?? "";
    if (!bin) {
      bin = join(home, "reya-browser");
      execFileSync("go", ["build", "-o", bin, "./cmd/reya-browser"], { cwd: repo, stdio: "inherit" });
    }
    certs = makeCerts(home)!;
    writeFileSync(
      join(home, "config.toml"),
      `[server]\nport = 0\ntls_cert = ${JSON.stringify(certs.cert)}\ntls_key = ${JSON.stringify(certs.key)}\n` +
        '[browser]\nheadless = "true"\n[secrets]\nsource = "off"\n[dashboard]\nenabled = false\n',
    );
    env = { ...process.env, REYA_BROWSER_HOME: home };
    for (const k of CLEARED) if (k !== "REYA_BROWSER_HOME") delete env[k];
    keyFile = join(home, "sdk.key");
    cli("key", "create", "sdk-it-ts", "--tools", "events,session,snapshot", "--out", keyFile);
    daemon = spawn(bin, ["daemon", "--log-file", join(home, "daemon.log")], { env, stdio: "ignore" });
    const state = join(home, "run", "daemon.json");
    const deadline = Date.now() + 30_000;
    let addr = "";
    while (!(addr = recordedAddress(state))) {
      if (daemon.exitCode !== null || Date.now() > deadline) throw new Error("the service did not start");
      await new Promise((r) => setTimeout(r, 100));
    }
    url = "https://" + addr;
    // The client must not find a credential or address anywhere but its options.
    for (const k of CLEARED) {
      saved[k] = process.env[k];
      delete process.env[k];
    }
  }

  after(stopAll);

  async function stopAll(): Promise<void> {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete process.env[k];
      else process.env[k] = v;
    }
    if (daemon && daemon.exitCode === null) {
      const exited = new Promise((r) => daemon!.once("exit", r));
      daemon.kill("SIGTERM");
      const t = setTimeout(() => daemon!.kill("SIGKILL"), 30_000);
      await exited;
      clearTimeout(t);
    }
    if (home && existsSync(home)) rmSync(home, { recursive: true, force: true });
  }

  it("uses a key over TLS", async () => {
    const rb = client({ name: "sdk-remote-ts" });
    try {
      const info = await rb.whoami();
      console.log(`whoami: credential=${info.credential} tls=${info.tls} remote=${info.remote} key=${info.key?.id} (${info.key?.name}) tools=${info.key?.restrict.tools}`);
      assert.deepEqual([info.credential, info.tls, rb.credential], ["key", true, "key"]);
      assert.deepEqual([info.key?.name, info.key?.restrict.tools], ["sdk-it-ts", ["events", "session", "snapshot"]]);
      const listed = await rb.session({ action: "list" });
      console.log(`session list: ok=${listed.ok}`);
      assert.equal(listed.ok, true);
      // A tool outside the key's list: the service's own refusal, as it gave it.
      const e = await rb.click({ target: "@e1" }).then(() => undefined, (x: unknown) => x);
      console.log(`tool outside the key's list: ${String(e)} (HTTP ${(e as ReyaError).status})`);
      assert.ok(e instanceof ReyaError && e.message.includes("click"));
    } finally {
      await rb.close();
    }
  });

  it("makes transport mistakes clear", async () => {
    const e = await new ReyaBrowser({ baseUrl: url, apiKeyFile: keyFile, timeoutMs: 10_000 }).whoami().then(() => undefined, (x: unknown) => x);
    console.log(`without the CA: ${String(e)}`);
    assert.ok(e instanceof ReyaConnectionError && e.code === "TLS_UNTRUSTED");
    const e2 = await new ReyaBrowser({ baseUrl: url.replace("https://", "http://"), apiKeyFile: keyFile, timeoutMs: 10_000 })
      .whoami()
      .then(() => undefined, (x: unknown) => x);
    console.log(`plain http to the TLS port: ${String(e2)}`);
    assert.ok(e2 instanceof ReyaError && e2.hint.includes("https://"));
    const e3 = await client({ apiKeyFile: undefined, apiKey: "rbk_0123456789abcdef_" + "x".repeat(43) }).whoami().then(() => undefined, (x: unknown) => x);
    assert.ok(e3 instanceof ReyaAuthError && e3.code === "UNAUTHORIZED", String(e3));
  });

  it("ends a stream when its key is rotated", async (t) => {
    const rb = client({ name: "sdk-rotate-ts" });
    let s;
    try {
      s = await rb.createSession({ name: "ts-remote", headless: true });
    } catch (e) {
      await rb.close().catch(() => undefined);
      if (e instanceof ReyaError && e.code === "BROWSER_NOT_FOUND") {
        t.skip("no browser installed");
        return;
      }
      throw e;
    }
    const stream = await s.streamEvents();
    const newKey = join(home, "sdk-rotated.key");
    cli("key", "rotate", "sdk-it-ts", "--out", newKey);
    const e = await (async () => {
      for await (const _ of stream) {
        // events until the service ends the stream
      }
    })().then(() => undefined, (x: unknown) => x);
    console.log(`stream after rotation: ${(e as ReyaError)?.code}; endReason=${stream.endReason}`);
    assert.ok(e instanceof ReyaAuthError && e.code === "UNAUTHORIZED");
    // The old secret is refused, and not retried.
    await assert.rejects(rb.whoami(), ReyaAuthError);
    // The new secret works. (The session stays leased to the first client; the service closes it
    // when it stops.)
    const rb2 = client({ apiKeyFile: newKey, name: "sdk-rotate-ts-2" });
    assert.equal((await rb2.whoami()).credential, "key");
    await rb2.close();
    renameSync(newKey, keyFile);
  });
});
