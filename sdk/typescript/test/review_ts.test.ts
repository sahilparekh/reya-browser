// Review tests: each documents a defect found in an independent review, now fixed; they guard
// against it coming back.

import assert from "node:assert/strict";
import { closeSync, ftruncateSync, openSync, rmSync, mkdtempSync } from "node:fs";
import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { describe, it } from "node:test";
import { inspect } from "node:util";

import { ReyaBrowser } from "../src/index.js";
import { readTokenFile } from "../src/config.js";
import { FakeService, TOKEN, ok, sendJSON } from "./fake.js";


function listen(h: Parameters<typeof createServer>[1]): Promise<{ server: Server; url: string }> {
  return new Promise((resolve) => {
    const server = createServer(h);
    server.listen(0, "127.0.0.1", () => resolve({ server, url: `http://127.0.0.1:${(server.address() as AddressInfo).port}` }));
  });
}

function stop(s: Server): Promise<void> {
  s.closeAllConnections();
  return new Promise((r) => s.close(() => r()));
}

describe("review: token hygiene", () => {
  it("a token with a control character does not end up in an error's message, stack or cause", async () => {
    const svc = await new FakeService().start();
    try {
      const secret = "tok-LEAKME-0123456789";
      const rb = new ReyaBrowser({ baseUrl: svc.url, token: secret + "\nX-Injected: 1" });
      let caught: unknown;
      try {
        await rb.version();
      } catch (e) {
        caught = e;
      }
      assert.ok(caught, "the call should fail");
      const shown = inspect(caught, { depth: 10 }) + String((caught as Error).stack) + JSON.stringify(caught, Object.getOwnPropertyNames(caught as object));
      assert.ok(!shown.includes(secret), "the token appears in the error: " + shown.slice(0, 300));
    } finally {
      await svc.stop();
    }
  });
});

describe("review: redirects", () => {
  it("does not follow a redirect to another origin", async () => {
    const hits: Array<Record<string, unknown>> = [];
    const other = await listen((req, res) => {
      hits.push({ ...req.headers });
      sendJSON(res, 200, ok({ data: {} }));
    });
    const svc = await new FakeService().start();
    try {
      svc.route("POST", "/v1/snapshot", (_q, res) => {
        res.writeHead(307, { location: other.url + "/v1/snapshot" });
        res.end();
      });
      const rb = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
      await rb.snapshot({}).catch(() => undefined);
      assert.equal(hits.length, 0, "the client followed a redirect to another origin and sent " + Object.keys(hits[0] ?? {}).join(", "));
      await rb.close().catch(() => undefined);
    } finally {
      await stop(other.server);
      await svc.stop();
    }
  });
});

describe("review: paths", () => {
  it("a session named .. does not turn the stream request into another route", async () => {
    const svc = await new FakeService().start();
    try {
      const rb = new ReyaBrowser({ baseUrl: svc.url, token: TOKEN });
      await rb.streamEvents("..").catch(() => undefined);
      const paths = svc.requests.map((r) => r.path.split("?")[0]);
      assert.ok(!paths.includes("/v1/events"), "the request went to " + paths.join(", "));
      await rb.close().catch(() => undefined);
    } finally {
      await svc.stop();
    }
  });
});

describe("review: token file", () => {
  it("reads at most a few KiB of a token file, as the Python client does", async () => {
    const dir = mkdtempSync(join(tmpdir(), "rbrev-"));
    const path = join(dir, "api-token");
    let peak = 0;
    const timer = setInterval(() => {
      peak = Math.max(peak, process.memoryUsage().arrayBuffers);
    }, 1);
    try {
      const fd = openSync(path, "w", 0o600);
      ftruncateSync(fd, 384 << 20); // a sparse file of 384 MiB of NULs
      closeSync(fd);
      const before = process.memoryUsage().arrayBuffers;
      await readTokenFile(path).catch(() => undefined);
      assert.ok(peak - before < 16 << 20, `the whole file was read into memory (${((peak - before) / 1048576).toFixed(0)} MiB)`);
    } finally {
      clearInterval(timer);
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
