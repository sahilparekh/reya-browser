// A fake of the service's HTTP API for unit tests: scripted answers, recorded requests.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import { createServer as createTlsServer } from "node:https";
import type { AddressInfo } from "node:net";

export const TOKEN = "tok-UNIT-0123456789abcdef";
/** An API key the fake accepts as well as TOKEN. */
export const KEY = "rbk_0123456789abcdef_" + "KeySecretPartForUnitTests-0123456789abcdefg";

export interface Recorded {
  method: string;
  path: string;
  headers: Record<string, string | string[] | undefined>;
  body: string;
}

export type Handler = (req: IncomingMessage, res: ServerResponse, rec: Recorded) => void | Promise<void>;

export function ok(fields: Record<string, unknown> = {}): Record<string, unknown> {
  return { ok: true, changed: false, ...fields };
}

export function err(code: string, message: string, hint = "", fields: Record<string, unknown> = {}): Record<string, unknown> {
  return { ok: false, changed: false, error: hint ? { code, message, hint } : { code, message }, ...fields };
}

export function sendJSON(res: ServerResponse, status: number, body: unknown, headers: Record<string, string> = {}): void {
  const data = JSON.stringify(body) + "\n";
  res.writeHead(status, { "content-type": "application/json", "x-rb-api": "1", "content-length": Buffer.byteLength(data), ...headers });
  res.end(data);
}

/** Resolves when the client closes the connection, or after ms. */
export function closed(req: IncomingMessage, ms: number): Promise<boolean> {
  return new Promise((resolve) => {
    const t = setTimeout(() => resolve(false), ms);
    req.socket.once("close", () => {
      clearTimeout(t);
      resolve(true);
    });
  });
}

export class FakeService {
  readonly requests: Recorded[] = [];
  readonly routes = new Map<string, Handler>();
  private clients = 0;
  private server: Server;
  url = "";

  private readonly scheme: string;

  /** With `tls` (PEM key and certificate) the fake serves https://. */
  constructor(tls?: { key: string; cert: string }) {
    this.scheme = tls ? "https" : "http";
    const handle = (req: IncomingMessage, res: ServerResponse) => {
      const chunks: Buffer[] = [];
      req.on("data", (c: Buffer) => chunks.push(c));
      req.on("end", () => {
        const rec: Recorded = { method: req.method ?? "", path: req.url ?? "", headers: req.headers, body: Buffer.concat(chunks).toString() };
        this.requests.push(rec);
        const auth = req.headers.authorization;
        if (auth !== "Bearer " + TOKEN && auth !== "Bearer " + KEY) {
          sendJSON(res, 401, err("UNAUTHORIZED", "a valid bearer token is required"), { "x-reya-error": "UNAUTHORIZED" });
          return;
        }
        const path = rec.path.split("?")[0] ?? "";
        let h = this.routes.get(`${rec.method} ${path}`);
        if (!h && rec.method === "POST" && path === "/v1/clients") {
          h = (_q, r) => {
            this.clients++;
            sendJSON(r, 200, ok({ data: { client: `c_${this.clients}`, owner: "api:x:1:1", header: "X-Reya-Client", idle_timeout_s: 900 } }));
          };
        }
        if (!h) {
          sendJSON(res, 404, err("ROUTE_NOT_FOUND", "no route " + path));
          return;
        }
        void h(req, res, rec);
      });
    };
    this.server = tls ? createTlsServer({ key: tls.key, cert: tls.cert }, handle) : createServer(handle);
    this.server.on("tlsClientError", () => undefined);
  }

  async start(): Promise<this> {
    await new Promise<void>((resolve) => this.server.listen(0, "127.0.0.1", resolve));
    this.url = `${this.scheme}://127.0.0.1:${(this.server.address() as AddressInfo).port}`;
    return this;
  }

  answer(method: string, path: string, status: number, body: unknown, headers: Record<string, string> = {}): void {
    this.routes.set(`${method} ${path}`, (_q, res) => sendJSON(res, status, body, headers));
  }

  route(method: string, path: string, h: Handler): void {
    this.routes.set(`${method} ${path}`, h);
  }

  /**
   * Answer with a tool error whose message, hint and data repeat every header the request
   * carried (as a careless service might), so a token that reached the wrong place shows.
   */
  echo(method: string, path: string): void {
    this.routes.set(`${method} ${path}`, (req, res) => {
      const shown = Object.entries(req.headers).map(([k, v]) => `${k}=${String(v)}`).sort().join("; ");
      sendJSON(res, 200, err("ECHO", "headers: " + shown, "hint " + shown, { data: { headers: req.headers } }));
    });
  }

  calls(path: string): Recorded[] {
    return this.requests.filter((r) => r.path.split("?")[0] === path);
  }

  async stop(): Promise<void> {
    this.server.closeAllConnections();
    await new Promise<void>((resolve) => this.server.close(() => resolve()));
  }
}
