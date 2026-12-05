// Where the service listens and where its agent token is, found the way the CLI finds them.
// Nothing here writes a file or prints a token.

import { constants } from "node:fs";
import { lstat, open } from "node:fs/promises";
import { isIP } from "node:net";
import { homedir } from "node:os";
import { isAbsolute, join, normalize } from "node:path";

import { ReyaError } from "./errors.js";

export const DEFAULT_URL = "http://127.0.0.1:9333";
export const URL_ENV = "REYA_BROWSER_URL";
export const TOKEN_ENV = "REYA_BROWSER_API_TOKEN";
export const HOME_ENV = "REYA_BROWSER_HOME";
const APP = "reya-browser";
const MAX_TOKEN_FILE = 4 << 10;

type Env = Record<string, string | undefined>;

const inspect = Symbol.for("nodejs.util.inspect.custom");

/** The agent token, kept out of logs, JSON and inspection. */
export class Token {
  readonly #value: string;
  constructor(value: string) {
    this.#value = value;
  }
  reveal(): string {
    return this.#value;
  }
  toString(): string {
    return "Token(<hidden>)";
  }
  toJSON(): string {
    return "<hidden>";
  }
  [inspect](): string {
    return "Token(<hidden>)";
  }
}

function abs(p: string | undefined): string | undefined {
  return p && isAbsolute(p) ? normalize(p) : undefined;
}

/** The service's data directory (where it keeps api-token), or undefined on an unknown system. */
export function dataDir(env: Env, platform: string = process.platform, home: string = homedir()): string | undefined {
  const h = abs(env[HOME_ENV]);
  if (h) return h;
  if (platform === "darwin") return join(home, "Library", "Application Support", APP);
  if (platform === "linux") return join(abs(env.XDG_DATA_HOME) ?? join(home, ".local", "share"), APP);
  return undefined;
}

/** The service's run directory (where it records the address it listens on), or undefined. */
export function runDir(env: Env, platform: string = process.platform, home: string = homedir()): string | undefined {
  const h = abs(env[HOME_ENV]);
  if (h) return join(h, "run");
  const data = dataDir(env, platform, home);
  if (!data) return undefined;
  if (platform === "linux") {
    const r = abs(env.XDG_RUNTIME_DIR);
    if (r) return join(r, APP);
  }
  return join(data, "run");
}

function unauthorized(message: string, hint = ""): ReyaError {
  return new ReyaError("UNAUTHORIZED", message, hint);
}

/**
 * The token with surrounding whitespace removed, refused unless it is one word of printable
 * ASCII: anything else could not be sent in a header, or would add headers of its own. The error
 * names where the token came from, never the token.
 */
export function checkToken(value: unknown, source: string): string {
  const tok = typeof value === "string" ? value.trim() : "";
  if (!tok) throw unauthorized(`the token ${source} is empty`);
  if (!/^[\x21-\x7e]+$/.test(tok)) {
    throw unauthorized(
      `the token ${source} holds a space, a line break, a control or a non-ASCII character`,
      "An agent token is one word; check what was passed (it is not shown here).",
    );
  }
  return tok;
}

function errno(e: unknown): string {
  return (e as NodeJS.ErrnoException)?.code ?? "error";
}

/**
 * Read at most `max` bytes of a file opened without following a symbolic link and without
 * blocking (a FIFO), checked through the open descriptor so it cannot be swapped between the
 * check and the read. `check` sees the descriptor's stat and may throw.
 */
async function readBounded(path: string, max: number, check: (st: import("node:fs").Stats) => void): Promise<Buffer> {
  const nofollow = constants.O_NOFOLLOW ?? 0;
  if (!nofollow && (await lstat(path)).isSymbolicLink()) throw Object.assign(new Error("symbolic link"), { code: "ELOOP" });
  const fh = await open(path, constants.O_RDONLY | nofollow | (constants.O_NONBLOCK ?? 0));
  try {
    check(await fh.stat());
    const buf = Buffer.alloc(max);
    let n = 0;
    while (n < max) {
      const { bytesRead } = await fh.read(buf, n, max - n, null);
      if (bytesRead === 0) break;
      n += bytesRead;
    }
    return buf.subarray(0, n);
  } finally {
    await fh.close();
  }
}

/**
 * Read a token file as the service does: a regular file, not a symbolic link, readable by its
 * owner only, owned by this user, holding one word. At most a few KiB are read. Errors name the
 * file, never its contents.
 */
export async function readTokenFile(path: string): Promise<string> {
  let raw: Buffer;
  try {
    raw = await readBounded(path, MAX_TOKEN_FILE + 1, (st) => {
      if (!st.isFile()) throw unauthorized(`the token file ${path} is not a regular file`);
      if (process.platform !== "win32") {
        if (st.mode & 0o077) {
          throw unauthorized(`the token file ${path} is open to other users (mode 0o${(st.mode & 0o777).toString(8)})`, "Make it 0600.");
        }
        if (typeof process.geteuid === "function" && st.uid !== process.geteuid()) {
          throw unauthorized(`the token file ${path} belongs to another user`);
        }
      }
    });
  } catch (e) {
    if (e instanceof ReyaError) throw e;
    const code = errno(e);
    if (code === "ENOENT") {
      throw unauthorized(
        `no agent token: the token file ${path} does not exist`,
        "Start the service (reya-browser start), pass token, or set REYA_BROWSER_API_TOKEN.",
      );
    }
    if (code === "ELOOP" || code === "EMLINK") throw unauthorized(`the token file ${path} is a symbolic link`, "Use the file itself.");
    throw unauthorized(`the token file ${path} cannot be read (${code})`);
  }
  if (raw.length > MAX_TOKEN_FILE) throw unauthorized(`the token file ${path} is too large to hold a token`);
  try {
    return checkToken(new TextDecoder("utf-8", { fatal: true }).decode(raw), `in ${path}`);
  } catch {
    throw unauthorized(`the token file ${path} does not hold a token`);
  }
}

/** Where the service writes the agent token by default. */
export function defaultTokenFile(env: Env = process.env): string | undefined {
  const d = dataDir(env);
  return d ? join(d, "api-token") : undefined;
}

/**
 * The token from the option, else the token file option, else REYA_BROWSER_API_TOKEN, else the
 * service's default token file.
 */
export async function resolveToken(token: string | undefined, tokenFile: string | undefined, env: Env = process.env): Promise<Token> {
  if (token !== undefined) return new Token(checkToken(token, "passed"));
  if (tokenFile) return new Token(await readTokenFile(tokenFile));
  const v = env[TOKEN_ENV] ?? "";
  if (v.trim()) return new Token(checkToken(v, `in ${TOKEN_ENV}`));
  const path = defaultTokenFile(env);
  if (!path) throw unauthorized("no agent token, and this system has no default token file", "Pass token or set REYA_BROWSER_API_TOKEN.");
  return new Token(await readTokenFile(path));
}

/** Whether a host name or address is this machine's loopback. */
export function isLoopback(host: string): boolean {
  const h = host.replace(/^\[|\]$/g, "").toLowerCase();
  if (h === "localhost" || h.endsWith(".localhost")) return true;
  if (isIP(h) === 4) return h.startsWith("127.");
  if (isIP(h) === 6) return h === "::1" || h === "0:0:0:0:0:0:0:1" || /^::ffff:127\./.test(h);
  return false;
}

/**
 * The TCP address the running service recorded in its run directory, as a URL. Only a loopback
 * address is taken, unless remote plain-HTTP addresses are allowed.
 */
async function recordedUrl(env: Env, allowRemoteHttp: boolean): Promise<string | undefined> {
  const d = runDir(env);
  if (!d) return undefined;
  let state: unknown;
  try {
    const raw = await readBounded(join(d, "daemon.json"), 64 << 10, (st) => {
      if (!st.isFile()) throw new Error("not a file");
    });
    state = JSON.parse(raw.toString("utf8"));
  } catch {
    return undefined;
  }
  const addr = state && typeof state === "object" ? (state as { http?: unknown }).http : undefined;
  if (typeof addr !== "string" || !addr) return undefined;
  const i = addr.lastIndexOf(":");
  const port = addr.slice(i + 1);
  let host = addr.slice(0, i).replace(/^\[|\]$/g, "");
  if (!/^\d+$/.test(port)) return undefined;
  if (host === "" || host === "0.0.0.0") host = "127.0.0.1";
  else if (host === "::") host = "::1";
  if (!allowRemoteHttp && !isLoopback(host)) return undefined;
  if (host.includes(":")) host = `[${host}]`;
  return `http://${host}:${port}`;
}

/**
 * The base URL from the option, else REYA_BROWSER_URL, else the address the running service
 * recorded, else http://127.0.0.1:9333. Plain http:// is accepted for a loopback host only (the
 * token would cross the network in clear text otherwise), unless `allowRemoteHttp` is set.
 * Errors never echo the URL.
 */
export async function resolveBaseUrl(baseUrl: string | undefined, env: Env = process.env, allowRemoteHttp = false): Promise<string> {
  let url = baseUrl || env[URL_ENV] || (await recordedUrl(env, allowRemoteHttp)) || DEFAULT_URL;
  // The URL parser drops tabs and line breaks silently; refuse them instead.
  if (typeof url !== "string" || /[\s\x00-\x1f\x7f]/.test(url)) {
    throw new ReyaError("INVALID_PARAMS", "the base URL holds a space or a control character");
  }
  url = url.replace(/\/+$/, "");
  if (url.endsWith("/v1")) url = url.slice(0, -3);
  let u: URL;
  try {
    u = new URL(url);
  } catch {
    throw new ReyaError("INVALID_PARAMS", "the base URL must be http://host:port or https://host:port");
  }
  if ((u.protocol !== "http:" && u.protocol !== "https:") || !u.hostname) {
    throw new ReyaError("INVALID_PARAMS", "the base URL must be http://host:port or https://host:port");
  }
  if (u.username || u.password) throw new ReyaError("INVALID_PARAMS", "the base URL must not carry a user name or password");
  if (u.search || u.hash) throw new ReyaError("INVALID_PARAMS", "the base URL must not carry a query or fragment");
  if (u.protocol === "http:" && !allowRemoteHttp && !isLoopback(u.hostname)) {
    throw new ReyaError(
      "INVALID_PARAMS",
      "the base URL is plain http:// to a host that is not this machine: the agent token would cross the network unencrypted",
      "Use https://, or pass allowRemoteHttp: true if the network is trusted.",
    );
  }
  return url;
}
