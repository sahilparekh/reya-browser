import { Token, resolveBaseUrl, resolveToken } from "./config.js";
import { BAD_RESPONSE, ReyaCancelledError, ReyaConnectionError, ReyaError, ReyaTimeoutError } from "./errors.js";
import {
  API_VERSION,
  CLIENT_HEADER,
  SessionToolMethods,
  TOOL_NAMES,
  ToolMethods,
  type CallOptions,
  type Result,
  type ToolName,
} from "./generated.js";
import { SSEParser, type StreamItem } from "./sse.js";

export const VERSION = "0.0.0";
const USER_AGENT = `reya-browser-typescript/${VERSION}`;

/** The service sends a keep-alive comment every 20 s. */
const DEFAULT_IDLE_TIMEOUT_MS = 60_000;

const TOOLS: ReadonlySet<string> = new Set(TOOL_NAMES);
/** How the service names sessions (ids such as s_abcdef are of the same form). */
const SESSION_RE = /^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/;
const CLIENT_ID_RE = /^[A-Za-z0-9_-]{1,128}$/;
// Header values: printable ASCII and tabs only (no line break could start a header of its own).
const HEADER_VALUE_RE = /^[\t\x20-\x7e]*$/;

const inspect = Symbol.for("nodejs.util.inspect.custom");

/** Options of a client. */
export interface ClientOptions {
  /** The service's URL, e.g. http://127.0.0.1:9333 (default: REYA_BROWSER_URL, then the running service's recorded address, then that). */
  baseUrl?: string;
  /** The agent token (default: REYA_BROWSER_API_TOKEN, then the service's token file). Never printed or logged by this client. */
  token?: string;
  /** A file holding the agent token, read with the same checks as the service. */
  tokenFile?: string;
  /** A name for this agent, shown in lease owners. */
  name?: string;
  /** Default milliseconds to wait for each call's answer; unset waits as long as the service lets a call run. */
  timeoutMs?: number;
  /** The fetch to use (default: the global one). */
  fetch?: typeof fetch;
  /** Allow a plain http:// URL to a host other than this machine. Off by default: the agent token would cross the network unencrypted. */
  allowRemoteHttp?: boolean;
}

/** Options of an event stream. */
export interface StreamOptions {
  /** Type globs such as download.*, one or several (default: every event). */
  types?: string | string[];
  /** Only events of this tab. */
  tab?: string;
  /** Start after this sequence number with the events the service still keeps (default: the next event). */
  since?: number;
  /** Milliseconds without any traffic before the stream fails with TIMEOUT (default 60000; 0: none). */
  idleTimeoutMs?: number;
  /** Ends the stream when aborted. */
  signal?: AbortSignal;
}

interface Envelope {
  ok?: unknown;
  error?: { code?: string; message?: string; hint?: string };
  [k: string]: unknown;
}

function checkApi(res: Response): void {
  const v = res.headers.get("x-rb-api");
  if (v !== null && v.trim() !== String(API_VERSION)) {
    throw new ReyaError(
      "SERVICE_VERSION_MISMATCH",
      `the service speaks API version ${v.trim()}, this client ${API_VERSION}`,
      "Use the client release that matches the service.",
      { status: res.status },
    );
  }
}

function errorFor(code: string, message: string, hint: string, extra: { status?: number; result?: Result }): ReyaError {
  switch (code) {
    case "TIMEOUT":
      return new ReyaTimeoutError(message, hint, extra);
    case "CANCELLED":
      return new ReyaCancelledError(message, hint, extra);
    case "SERVICE_UNAVAILABLE":
      return new ReyaConnectionError(message, hint, extra);
  }
  return new ReyaError(code, message, hint, extra);
}

/** Turn an answer into a Result, or throw the error it carries. */
function decode(res: Response, text: string): Result {
  checkApi(res);
  let d: unknown;
  try {
    d = JSON.parse(text);
  } catch {
    d = undefined;
  }
  if (!d || typeof d !== "object" || Array.isArray(d) || !("ok" in d)) {
    const ctype = res.headers.get("content-type") || "no content type";
    throw new ReyaError(BAD_RESPONSE, `the answer (HTTP ${res.status}, ${ctype}) is not the service's JSON envelope`,
      "Check that the base URL points at reya-browser.", { status: res.status });
  }
  const env = d as Envelope;
  const result = env as unknown as Result;
  if (env.ok === true && !env.error) return result;
  const code = env.error?.code || res.headers.get("x-reya-error") || "INTERNAL";
  const message = env.error?.message || `the call failed (HTTP ${res.status})`;
  throw errorFor(code, message, env.error?.hint ?? "", { status: res.status, result });
}

/** Refuse anything but a tool this client knows, so call() cannot reach other routes. The argument is not echoed. */
function checkToolName(tool: string): string {
  if (typeof tool !== "string" || !TOOLS.has(tool)) {
    throw new ReyaError("INVALID_PARAMS", "not the name of a tool this client knows", "Tool names are listed in TOOL_NAMES, such as open or click.");
  }
  return tool;
}

/** Refuse a session reference the service could not have issued or accepted, so it cannot change a request's path. */
export function checkSession(name: string): string {
  if (typeof name !== "string" || !SESSION_RE.test(name)) {
    throw new ReyaError("INVALID_PARAMS", "not a session id or name", "A session is named by its id (s_xxxxxx) or by 1-64 letters, digits, '_' or '-'.");
  }
  return name;
}

function checkClientId(id: unknown): string {
  if (typeof id !== "string" || !CLIENT_ID_RE.test(id)) throw new ReyaError(BAD_RESPONSE, "the service did not issue a usable client id");
  return id;
}

function encodeBody(body: object | undefined): string | null {
  if (body === undefined) return null;
  try {
    return JSON.stringify(body);
  } catch {
    // The engine's message can quote the arguments: not repeated.
    throw new ReyaError("INVALID_PARAMS", "the arguments cannot be encoded as JSON (a cycle, a BigInt or a similar value)", "Pass plain JSON values.");
  }
}

/** A redirect is never followed: it would replay the token and the call to another address. */
function refuseRedirect(res: Response): void {
  if (res.type === "opaqueredirect" || (res.status >= 300 && res.status < 400)) {
    res.body?.cancel().catch(() => undefined);
    throw new ReyaError(BAD_RESPONSE, `the answer is a redirect (HTTP ${res.status}), which this client does not follow`,
      "Pass the service's own address as baseUrl.", { status: res.status });
  }
}

/** Links an optional caller signal and a timeout to one AbortController, remembering why it fired. */
class Abort {
  readonly controller = new AbortController();
  reason: "timeout" | "cancel" | "close" | undefined;
  private timer: ReturnType<typeof setTimeout> | undefined;
  private unlink: (() => void) | undefined;

  constructor(signal: AbortSignal | undefined, private readonly timeoutMs: number | undefined) {
    if (signal) {
      if (signal.aborted) this.fire("cancel");
      const on = () => this.fire("cancel");
      signal.addEventListener("abort", on, { once: true });
      this.unlink = () => signal.removeEventListener("abort", on);
    }
    this.arm();
  }

  /** (Re)start the timer. */
  arm(): void {
    if (this.timer !== undefined) clearTimeout(this.timer);
    if (this.timeoutMs !== undefined && this.timeoutMs > 0) {
      this.timer = setTimeout(() => this.fire("timeout"), this.timeoutMs);
    }
  }

  fire(reason: "timeout" | "cancel" | "close"): void {
    if (!this.reason) this.reason = reason;
    this.controller.abort();
  }

  done(): void {
    if (this.timer !== undefined) clearTimeout(this.timer);
    this.unlink?.();
  }

  /** The error for a failure while this was in force. */
  failure(e: unknown, baseUrl: string, what: string): ReyaError {
    if (e instanceof ReyaError) return e;
    if (this.reason === "timeout") {
      return new ReyaTimeoutError(
        what === "stream" ? "the service sent nothing for too long" : `no answer within ${this.timeoutMs} ms; the call was abandoned`,
        "Pass a larger timeoutMs, or split the work into shorter calls.",
      );
    }
    if (this.reason === "cancel") return new ReyaCancelledError("the call was cancelled");
    // No cause is attached: fetch's errors can quote a request header. Only a system error code
    // (such as ECONNREFUSED) is kept.
    const raw = (e as { cause?: { code?: unknown } })?.cause?.code;
    const code = typeof raw === "string" && /^[A-Z0-9_]{1,40}$/.test(raw) ? raw : undefined;
    return new ReyaConnectionError(
      `cannot reach the service at ${baseUrl}${code ? ` (${code})` : ""}`,
      "Is it running? Start it with `reya-browser start`, or pass baseUrl.",
    );
  }
}

/** A session's live events: iterate it with `for await`. Iteration ends when the service ends the stream, with `endReason` set. */
export class EventStream implements AsyncIterable<StreamItem> {
  private readonly parser = new SSEParser();
  private readonly iterator: AsyncGenerator<StreamItem, void, undefined>;

  constructor(
    private readonly res: Response,
    private readonly abort: Abort,
    private readonly baseUrl: string,
  ) {
    this.iterator = this.items();
  }

  /** Why the service ended the stream, once it did. */
  get endReason(): string | undefined {
    return this.parser.endReason;
  }

  /** The sequence number of the last event received: pass it as `since` to resume. */
  get lastSeq(): number | undefined {
    const v = this.parser.lastId;
    return v && /^\d+$/.test(v) ? Number(v) : undefined;
  }

  [Symbol.asyncIterator](): AsyncGenerator<StreamItem, void, undefined> {
    return this.iterator;
  }

  /** Stop reading and close the connection. */
  async close(): Promise<void> {
    this.abort.fire("close");
    this.abort.done();
    await this.iterator.return(undefined);
  }

  private async *items(): AsyncGenerator<StreamItem, void, undefined> {
    const body = this.res.body;
    if (!body) return;
    const reader = body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    try {
      for (;;) {
        let chunk: Awaited<ReturnType<typeof reader.read>>;
        try {
          chunk = await reader.read();
        } catch (e) {
          if (this.abort.reason === "close") return;
          throw this.abort.failure(e, this.baseUrl, "stream");
        }
        if (chunk.done) {
          if (this.abort.reason === "cancel") throw new ReyaCancelledError("the stream was cancelled");
          return;
        }
        this.abort.arm();
        buf += decoder.decode(chunk.value, { stream: true });
        let i: number;
        while ((i = buf.indexOf("\n")) >= 0) {
          const line = buf.slice(0, i).replace(/\r$/, "");
          buf = buf.slice(i + 1);
          const item = this.parser.feed(line);
          if (item) yield item;
          if (this.parser.endReason !== undefined) return;
        }
        if (buf.length > 1 << 20) throw new ReyaError(BAD_RESPONSE, "an event stream line is too long");
      }
    } finally {
      this.abort.fire("close");
      this.abort.done();
      reader.cancel().catch(() => {});
    }
  }
}

/**
 * A client of the agent API. It finds the service and its agent token the way the CLI does,
 * introduces itself on the first call, and keeps that identity for every call: sessions it
 * creates are leased to it, and close() ends it, which closes those sessions. A client that
 * sends nothing for the service's idle limit (15 minutes by default) expires; ping() keeps it
 * alive.
 */
export class ReyaBrowser extends ToolMethods<Session> {
  /** The name shown in lease owners. */
  readonly name: string;
  /** Default milliseconds to wait for each call's answer. */
  timeoutMs: number | undefined;
  readonly #options: ClientOptions;
  readonly #fetch: typeof fetch;
  #token: Token | undefined;
  #baseUrl: string | undefined;
  #ready: Promise<void> | undefined;
  #clientId: string | undefined;
  #connecting: Promise<string> | undefined;
  #closed = false;

  constructor(options: ClientOptions = {}) {
    super();
    this.#options = { ...options };
    delete this.#options.token; // kept only inside a Token
    this.name = options.name ?? "typescript";
    this.timeoutMs = options.timeoutMs;
    const f = options.fetch ?? globalThis.fetch;
    if (typeof f !== "function") throw new ReyaError("INVALID_PARAMS", "no fetch: use Node.js 18 or later, or pass options.fetch");
    // Called unbound-safe: some fetch implementations need globalThis as this.
    this.#fetch = ((input: Parameters<typeof fetch>[0], init?: Parameters<typeof fetch>[1]) => f.call(globalThis, input, init)) as typeof fetch;
    if (options.token !== undefined) {
      const t = options.token;
      this.#ready = resolveToken(t, undefined).then((tok) => {
        this.#token = tok;
      });
      // A bad token is reported by the first call; until then the rejection is not "unhandled".
      this.#ready.catch(() => undefined);
    }
  }

  /** The service's base URL, once known. */
  get baseUrl(): string | undefined {
    return this.#baseUrl;
  }

  /** The id the service gave this client, once connected. */
  get clientId(): string | undefined {
    return this.#clientId;
  }

  toJSON(): object {
    return { baseUrl: this.#baseUrl, clientId: this.#clientId };
  }

  [inspect](): string {
    return `ReyaBrowser { baseUrl: ${JSON.stringify(this.#baseUrl)}, clientId: ${JSON.stringify(this.#clientId)} }`;
  }

  async #init(): Promise<void> {
    if (!this.#ready) {
      this.#ready = resolveToken(undefined, this.#options.tokenFile).then((tok) => {
        this.#token = tok;
      });
    }
    const ready = this.#ready;
    const url = this.#baseUrl ? Promise.resolve(this.#baseUrl) : resolveBaseUrl(this.#options.baseUrl, process.env, this.#options.allowRemoteHttp === true);
    try {
      await ready;
      this.#baseUrl = await url;
    } catch (e) {
      if (this.#ready === ready && !this.#token) this.#ready = undefined; // retry later (e.g. the service starts)
      throw e;
    }
  }

  async #request(
    method: string,
    path: string,
    body: object | undefined,
    clientId: string | undefined,
    options: CallOptions,
  ): Promise<Result> {
    await this.#init();
    const payload = encodeBody(body);
    const headers = this.#headers(body !== undefined, clientId, "application/json");
    const abort = new Abort(options.signal, options.timeoutMs ?? this.timeoutMs);
    const base = this.#baseUrl as string;
    try {
      if (abort.reason === "cancel") throw new ReyaCancelledError("the call was cancelled before it was sent");
      const res = await this.#fetch(base + path, {
        method,
        headers,
        body: payload,
        redirect: "manual",
        signal: abort.controller.signal,
      });
      refuseRedirect(res);
      const text = await res.text();
      return decode(res, text);
    } catch (e) {
      throw abort.failure(e, base, "call");
    } finally {
      abort.done();
    }
  }

  #headers(body: boolean, clientId: string | undefined, accept: string): Record<string, string> {
    const h: Record<string, string> = {
      authorization: "Bearer " + (this.#token as Token).reveal(),
      accept,
      "user-agent": USER_AGENT,
    };
    if (body) h["content-type"] = "application/json";
    if (clientId) h[CLIENT_HEADER.toLowerCase()] = checkClientId(clientId);
    for (const v of Object.values(h)) {
      if (!HEADER_VALUE_RE.test(v)) throw new ReyaError("INVALID_PARAMS", "a request header holds a line break or a control character");
    }
    return h;
  }

  /** Introduce this client to the service (done on the first call otherwise); resolves to its id. */
  async connect(options: CallOptions = {}): Promise<string> {
    if (this.#closed) throw new ReyaError("CLIENT_UNKNOWN", "this client was closed", "Create a new ReyaBrowser.");
    if (this.#clientId) return this.#clientId;
    if (!this.#connecting) {
      this.#connecting = (async () => {
        const res = await this.#request("POST", "/v1/clients", this.name ? { name: this.name } : {}, undefined, options);
        const id = checkClientId((res.data as { client?: unknown } | undefined)?.client);
        if (this.#closed) {
          // close() ran while this was in flight: end the client the service just made.
          await this.#request("DELETE", `/v1/clients/${encodeURIComponent(id)}`, undefined, undefined, {}).catch(() => undefined);
          throw new ReyaError("CLIENT_UNKNOWN", "this client was closed", "Create a new ReyaBrowser.");
        }
        this.#clientId = id;
        return id;
      })().finally(() => {
        this.#connecting = undefined;
      });
    }
    return this.#connecting;
  }

  /** Tell the service this client is still here. */
  async ping(options: CallOptions = {}): Promise<void> {
    const id = await this.connect(options);
    await this.#request("POST", `/v1/clients/${encodeURIComponent(id)}/ping`, undefined, undefined, options);
  }

  /** End this client. The service closes the sessions it holds. */
  async close(options: CallOptions = {}): Promise<void> {
    this.#closed = true;
    // A handshake in flight ends the client it makes itself (see connect).
    if (this.#connecting) await this.#connecting.catch(() => undefined);
    const id = this.#clientId;
    this.#clientId = undefined;
    if (!id) return;
    try {
      await this.#request("DELETE", `/v1/clients/${encodeURIComponent(id)}`, undefined, undefined, options);
    } catch (e) {
      if (!(e instanceof ReyaError && e.code === "CLIENT_UNKNOWN")) throw e;
    }
  }

  protected async _call(tool: ToolName | string, args: object, options: CallOptions = {}): Promise<Result> {
    const path = "/v1/" + checkToolName(tool);
    const id = await this.connect(options);
    return this.#request("POST", path, args, id, options);
  }

  protected async _createSession(args: object, options: CallOptions = {}): Promise<Session> {
    const id = await this.connect(options);
    const res = await this.#request("POST", "/v1/sessions", args, id, options);
    const name = res.session || (res.data as { name?: unknown } | undefined)?.name;
    if (typeof name !== "string" || !name) throw new ReyaError(BAD_RESPONSE, "the service did not name the session it created");
    return new Session(this, name, res);
  }

  /** Call a tool by name with an argument object: the untyped escape hatch. */
  call(tool: string, args: object = {}, options: CallOptions = {}): Promise<Result> {
    return this._call(tool, args, options);
  }

  /** A handle on an existing session, by id or name (no call is made). */
  useSession(name: string): Session {
    return new Session(this, checkSession(name));
  }

  /** The tools this service serves, with their input schemas. */
  async listTools(options: CallOptions = {}): Promise<Array<{ name: string; description: string; inputSchema: unknown }>> {
    const res = await this.#request("GET", "/v1/tools", undefined, undefined, options);
    const tools = (res.data as { tools?: unknown } | undefined)?.tools;
    return Array.isArray(tools) ? tools : [];
  }

  /** The service's version and API version. */
  async version(options: CallOptions = {}): Promise<{ version: string; api: number }> {
    const res = await this.#request("GET", "/v1/version", undefined, undefined, options);
    return res.data as { version: string; api: number };
  }

  /**
   * Stream a session's events live (Server-Sent Events). Without `since` the stream starts with
   * the next event; with it, events after that sequence number that the service still keeps come
   * first.
   */
  async streamEvents(session: string, options: StreamOptions = {}): Promise<EventStream> {
    checkSession(session);
    const q = new URLSearchParams();
    const types = typeof options.types === "string" ? [options.types] : options.types;
    if (types?.length) q.set("types", types.join(","));
    if (options.tab) q.set("tab", options.tab);
    if (options.since !== undefined) q.set("since", String(Math.trunc(options.since)));
    const qs = q.toString();
    const path = `/v1/sessions/${encodeURIComponent(session)}/events${qs ? "?" + qs : ""}`;
    const idle = options.idleTimeoutMs ?? DEFAULT_IDLE_TIMEOUT_MS;
    const id = await this.connect({ ...(options.signal ? { signal: options.signal } : {}), ...(idle > 0 ? { timeoutMs: idle } : {}) });
    const headers = this.#headers(false, id, "text/event-stream");
    const abort = new Abort(options.signal, idle > 0 ? idle : undefined);
    const base = this.#baseUrl as string;
    let res: Response;
    try {
      res = await this.#fetch(base + path, {
        method: "GET",
        headers,
        redirect: "manual",
        signal: abort.controller.signal,
      });
      refuseRedirect(res);
    } catch (e) {
      abort.done();
      throw abort.failure(e, base, "stream");
    }
    if (res.status !== 200 || !(res.headers.get("content-type") ?? "").startsWith("text/event-stream")) {
      try {
        decode(res, await res.text());
      } finally {
        abort.done();
      }
      throw new ReyaError(BAD_RESPONSE, `the event stream answered HTTP ${res.status}`, "", { status: res.status });
    }
    return new EventStream(res, abort, base);
  }
}

/**
 * A handle on one session: every tool method fills in the session. Get one from
 * ReyaBrowser.createSession or ReyaBrowser.useSession.
 */
export class Session extends SessionToolMethods {
  constructor(
    readonly client: ReyaBrowser,
    readonly name: string,
    /** The result of the call that created the session, when this handle made it. */
    readonly created?: Result,
  ) {
    super();
  }

  protected _call(tool: ToolName, args: object, options?: CallOptions): Promise<Result> {
    return this.client.call(tool, { ...args, session: this.name }, options);
  }

  /** The session's description (session get). */
  info(options?: CallOptions): Promise<Result> {
    return this.client.session({ action: "get", name: this.name }, options);
  }

  /** Give up the lease and leave the session open for others. */
  release(options?: CallOptions): Promise<Result> {
    return this.client.session({ action: "release", name: this.name }, options);
  }

  /** Renew the lease. */
  renew(leaseTtlS?: number, options?: CallOptions): Promise<Result> {
    return this.client.session({ action: "renew", name: this.name, ...(leaseTtlS ? { lease_ttl_s: leaseTtlS } : {}) }, options);
  }

  /** Close the session and its browser. */
  close(options?: CallOptions): Promise<Result> {
    return this.client.session({ action: "close", name: this.name }, options);
  }

  /** Stream the session's events live. See ReyaBrowser.streamEvents. */
  streamEvents(options?: StreamOptions): Promise<EventStream> {
    return this.client.streamEvents(this.name, options);
  }
}
