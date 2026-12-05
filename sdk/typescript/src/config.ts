// Where the service listens and where its agent token is, found the way the CLI finds them.
// Nothing here writes a file or prints a token.

import { constants } from "node:fs";
import { lstat, open } from "node:fs/promises";
import { isIP } from "node:net";
import { homedir } from "node:os";
import { isAbsolute, join, normalize } from "node:path";

import { ReyaAuthError, ReyaError } from "./errors.js";

export const DEFAULT_URL = "http://127.0.0.1:9333";
export const URL_ENV = "REYA_BROWSER_URL";
export const TOKEN_ENV = "REYA_BROWSER_API_TOKEN";
export const KEY_ENV = "REYA_BROWSER_KEY";
export const KEY_FILE_ENV = "REYA_BROWSER_KEY_FILE";
export const CA_FILE_ENV = "REYA_BROWSER_CA_FILE";
/** An API key: rbk_, a 16-hex id, _, 43 base64url characters (256 random bits). */
const KEY_RE = /^rbk_[0-9a-f]{16}_[A-Za-z0-9_-]{43}$/;
export const HOME_ENV = "REYA_BROWSER_HOME";
const APP = "reya-browser";
const MAX_TOKEN_FILE = 4 << 10;

type Env = Record<string, string | undefined>;

const inspect = Symbol.for("nodejs.util.inspect.custom");

/** A credential (the agent token or an API key), kept out of logs, JSON and inspection. */
export class Token {
  readonly #value: string;
  /** "token" or "key". */
  readonly kind: "token" | "key";
  constructor(value: string, kind: "token" | "key" = "token") {
    this.#value = value;
    this.kind = kind;
  }
  reveal(): string {
    return this.#value;
  }
  toString(): string {
    return this.kind === "key" ? "APIKey(<hidden>)" : "Token(<hidden>)";
  }
  toJSON(): string {
    return "<hidden>";
  }
  [inspect](): string {
    return this.toString();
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
  return new ReyaAuthError("UNAUTHORIZED", message, hint);
}

/**
 * The token with surrounding whitespace removed, refused unless it is one word of printable
 * ASCII: anything else could not be sent in a header, or would add headers of its own. The error
 * names where the token came from, never the token.
 */
export function checkToken(value: unknown, source: string): string {
  const tok = typeof value === "string" ? value.trim() : "";
  if (!tok) throw unauthorized(`the ${source} is empty`);
  if (!/^[\x21-\x7e]+$/.test(tok)) {
    throw unauthorized(
      `the ${source} holds a space, a line break, a control or a non-ASCII character`,
      "A token or API key is one word; check what was passed (it is not shown here).",
    );
  }
  return tok;
}

/** An API key held to checkToken's rules and to the key format; the error never shows it. */
export function checkKey(value: unknown, source: string): string {
  const key = checkToken(value, source);
  if (!KEY_RE.test(key)) {
    throw unauthorized(`the ${source} is not an API key`,
      "An API key looks like rbk_<16 hex characters>_<43 characters>, as `reya-browser key create` prints it.");
  }
  return key;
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
export async function readTokenFile(path: string, what = "token file"): Promise<string> {
  let raw: Buffer;
  try {
    raw = await readBounded(path, MAX_TOKEN_FILE + 1, (st) => {
      if (!st.isFile()) throw unauthorized(`the ${what} ${path} is not a regular file`);
      if (process.platform !== "win32") {
        if (st.mode & 0o077) {
          throw unauthorized(`the ${what} ${path} is open to other users (mode 0o${(st.mode & 0o777).toString(8)})`, "Make it 0600.");
        }
        if (typeof process.geteuid === "function" && st.uid !== process.geteuid()) {
          throw unauthorized(`the ${what} ${path} belongs to another user`);
        }
      }
    });
  } catch (e) {
    if (e instanceof ReyaError) throw e;
    const code = errno(e);
    if (code === "ENOENT") {
      throw unauthorized(
        `no credential: the ${what} ${path} does not exist`,
        "Start the service (reya-browser start), or pass token or apiKeyFile.",
      );
    }
    if (code === "ELOOP" || code === "EMLINK") throw unauthorized(`the ${what} ${path} is a symbolic link`, "Use the file itself.");
    throw unauthorized(`the ${what} ${path} cannot be read (${code})`);
  }
  if (raw.length > MAX_TOKEN_FILE) throw unauthorized(`the ${what} ${path} is too large to hold a token`);
  try {
    return checkToken(new TextDecoder("utf-8", { fatal: true }).decode(raw), `${what} ${path}`);
  } catch {
    throw unauthorized(`the ${what} ${path} does not hold a token or key`);
  }
}

/** Where the service writes the agent token by default. */
export function defaultTokenFile(env: Env = process.env): string | undefined {
  const d = dataDir(env);
  return d ? join(d, "api-token") : undefined;
}

/** The agent token alone (see resolveCredential). */
export async function resolveToken(token: string | undefined, tokenFile: string | undefined, env: Env = process.env): Promise<Token> {
  return resolveCredential({ token, tokenFile }, env);
}

/** Credential options of a client. */
export interface CredentialOptions {
  token?: string | undefined;
  tokenFile?: string | undefined;
  apiKey?: string | undefined;
  apiKeyFile?: string | undefined;
}

/**
 * The credential to send, in this order: an option (apiKey, apiKeyFile, token or tokenFile: at
 * most one); REYA_BROWSER_KEY_FILE, then REYA_BROWSER_KEY (an API key); REYA_BROWSER_API_TOKEN;
 * the service's default token file (on the service's machine). Every source is held to the same
 * rules; files are read like the service reads its own.
 */
export async function resolveCredential(o: CredentialOptions, env: Env = process.env): Promise<Token> {
  const given = (["apiKey", "apiKeyFile", "token", "tokenFile"] as const).filter((k) => o[k]);
  if (given.length > 1) {
    throw new ReyaError("INVALID_PARAMS", "pass one credential: " + given.join(" or "), "An API key and the agent token are alternatives.");
  }
  if (o.apiKey !== undefined) return new Token(checkKey(o.apiKey, "API key passed"), "key");
  if (o.apiKeyFile) return new Token(checkKey(await readTokenFile(o.apiKeyFile, "API key file"), `API key file ${o.apiKeyFile}`), "key");
  if (o.token !== undefined) return new Token(checkToken(o.token, "token passed"));
  if (o.tokenFile) return new Token(await readTokenFile(o.tokenFile));
  const kf = (env[KEY_FILE_ENV] ?? "").trim();
  if (kf) return new Token(checkKey(await readTokenFile(kf, "API key file"), `API key file ${kf} (${KEY_FILE_ENV})`), "key");
  const kv = env[KEY_ENV] ?? "";
  if (kv.trim()) return new Token(checkKey(kv, `API key in ${KEY_ENV}`), "key");
  const v = env[TOKEN_ENV] ?? "";
  if (v.trim()) return new Token(checkToken(v, `token in ${TOKEN_ENV}`));
  const path = defaultTokenFile(env);
  if (!path) {
    throw unauthorized("no credential, and this system has no default token file",
      "Pass apiKeyFile or token, or set REYA_BROWSER_KEY_FILE or REYA_BROWSER_API_TOKEN.");
  }
  return new Token(await readTokenFile(path));
}

/**
 * The extra certificates to trust for https:// (PEM), from the option or REYA_BROWSER_CA_FILE,
 * or undefined for the default trust store. At most 1 MiB is read.
 */
export async function readCaFile(caFile: string | undefined, env: Env = process.env): Promise<string | undefined> {
  const path = caFile || (env[CA_FILE_ENV] ?? "").trim() || undefined;
  if (!path) return undefined;
  let pem = "";
  try {
    const raw = await readBounded(path, (1 << 20) + 1, (st) => {
      if (!st.isFile()) throw new Error("not a file");
    });
    if (raw.length <= 1 << 20) pem = raw.toString("utf8");
  } catch {
    pem = "";
  }
  if (!/-----BEGIN CERTIFICATE-----[\s\S]+?-----END CERTIFICATE-----/.test(pem)) {
    throw new ReyaError("INVALID_PARAMS", `the CA file ${path} cannot be read or holds no PEM certificate`,
      "Pass the PEM file of the certificate authority that signed the service's certificate.");
  }
  return pem;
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
async function recordedUrl(env: Env, insecure: boolean): Promise<string | undefined> {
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
  if (!insecure && !isLoopback(host)) return undefined;
  if (host.includes(":")) host = `[${host}]`;
  return `http://${host}:${port}`;
}

/**
 * The base URL from the option, else REYA_BROWSER_URL, else the address the running service
 * recorded (loopback only; the record does not say whether the listener uses TLS), else
 * http://127.0.0.1:9333. Plain http:// is accepted for a loopback host only (the token or key
 * would cross the network in clear text otherwise; the service answers TLS_REQUIRED to that too),
 * unless `dangerouslyAllowInsecureHttp` is set. Errors never echo the URL.
 */
export async function resolveBaseUrl(baseUrl: string | undefined, env: Env = process.env, dangerouslyAllowInsecureHttp = false): Promise<string> {
  const insecure = dangerouslyAllowInsecureHttp;
  let url = baseUrl || env[URL_ENV] || (await recordedUrl(env, insecure)) || DEFAULT_URL;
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
  if (u.protocol === "http:" && !insecure && !isLoopback(u.hostname)) {
    throw new ReyaAuthError(
      "TLS_REQUIRED",
      "the base URL is plain http:// to a host that is not this machine: the token or API key would cross the network unencrypted",
      "Use https:// (the service's TLS, server.tls_cert). Only on a network you fully trust: dangerouslyAllowInsecureHttp: true.",
    );
  }
  return url;
}
