import { Token, readCaFile, resolveBaseUrl, resolveCredential } from "./config.js";
import {
  BAD_RESPONSE,
  TLS_UNTRUSTED,
  ReyaAuthError,
  ReyaCancelledError,
  ReyaConnectionError,
  ReyaError,
  ReyaRateLimitError,
  ReyaTimeoutError,
  errorFor,
} from "./errors.js";
import { fetchWithCa } from "./https.js";
import {
  API_VERSION,
  CLIENT_HEADER,
  RETRYABLE_TOOLS,
  SessionToolMethods,
  TOOL_NAMES,
  ToolMethods,
  type CallOptions,
  type Result,
  type ToolName,
} from "./generated.js";
import { SSEParser, type StreamItem } from "./sse.js";

export const VERSION = "0.1.0";
const USER_AGENT = `reya-browser-typescript/${VERSION}`;

/** The service sends a keep-alive comment every 20 s. */
const DEFAULT_IDLE_TIMEOUT_MS = 60_000;
const DEFAULT_RATE_LIMIT_RETRIES = 2;
const DEFAULT_MAX_RETRY_WAIT_MS = 10_000;

/** The reason the service gives when it ends a stream because its API key was revoked, rotated or expired. */
const KEY_GONE = "key no longer valid";

/** Errors of a TLS certificate that could not be verified (Node's codes). */
const UNTRUSTED_CERT = new Set([
  "UNABLE_TO_VERIFY_LEAF_SIGNATURE",
  "UNABLE_TO_GET_ISSUER_CERT",
  "UNABLE_TO_GET_ISSUER_CERT_LOCALLY",
  "SELF_SIGNED_CERT_IN_CHAIN",
  "DEPTH_ZERO_SELF_SIGNED_CERT",
  "CERT_HAS_EXPIRED",
  "CERT_NOT_YET_VALID",
  "CERT_UNTRUSTED",
  "CERT_REJECTED",
  "ERR_TLS_CERT_ALTNAME_INVALID",
  "HOSTNAME_MISMATCH",
]);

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
  /** The agent token (default: see the credential order below). Never printed or logged by this client. */
  token?: string;
  /** A file holding the agent token, read with the same checks as the service. */
  tokenFile?: string;
  /**
   * An API key (rbk_...) instead of the token, for use from other machines. Never printed or
   * logged. Credentials, first found: apiKey, apiKeyFile, token or tokenFile (at most one);
   * REYA_BROWSER_KEY_FILE; REYA_BROWSER_KEY; REYA_BROWSER_API_TOKEN; the service's token file.
   */
  apiKey?: string;
  /** A file holding the API key, owner-only (0600) like the token file. */
  apiKeyFile?: string;
  /** PEM certificates to trust for https:// besides Node's own (default REYA_BROWSER_CA_FILE). Verification cannot be turned off. */
  caFile?: string;
  /** A name for this agent, shown in lease owners. */
  name?: string;
  /** Default milliseconds to wait for each call's answer; unset waits as long as the service lets a call run. */
  timeoutMs?: number;
  /** The fetch to use (default: the global one). */
  fetch?: typeof fetch;
  /**
   * Send the credential over plain http:// to a host other than this machine. Off by default: it
   * would cross the network unencrypted, and the service refuses it (TLS_REQUIRED) unless set up for it.
   */
  dangerouslyAllowInsecureHttp?: boolean;
  /** How many times a read-only or idempotent call refused with RATE_LIMITED is repeated after Retry-After (default 2; 0: never). */
  rateLimitRetries?: number;
  /** The longest Retry-After to wait for, in milliseconds (default 10000); a longer one is thrown at once. */
  maxRetryWaitMs?: number;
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

/** Seconds to wait from Retry-After (whole seconds, as the service sends), else from retry_after_s. */
function retryAfterOf(res: Response, data: unknown): number | undefined {
  const v = (res.headers.get("retry-after") ?? "").trim();
  if (/^\d+$/.test(v)) return Number(v);
  const d = (data as { retry_after_s?: unknown } | undefined)?.retry_after_s;
  return typeof d === "number" && d >= 0 ? d : undefined;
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
    if (text.slice(0, 512).includes("HTTP request to an HTTPS server")) {
      throw new ReyaError(BAD_RESPONSE, "the service expects TLS, and the base URL is plain http://",
        "Use the https:// URL, with caFile (or REYA_BROWSER_CA_FILE) if its certificate is not publicly trusted.", { status: res.status });
    }
    const ctype = res.headers.get("content-type") || "no content type";
    throw new ReyaError(BAD_RESPONSE, `the answer (HTTP ${res.status}, ${ctype}) is not the service's JSON envelope`,
      "Check that the base URL points at reya-browser.", { status: res.status });
  }
  const env = d as Envelope;
  const result = env as unknown as Result;
  if (env.ok === true && !env.error) return result;
  const code = env.error?.code || res.headers.get("x-reya-error") || "INTERNAL";
  const message = env.error?.message || `the call failed (HTTP ${res.status})`;
  const retryAfter = retryAfterOf(res, result.data);
  throw errorFor(code, message, env.error?.hint ?? "", { status: res.status, result, ...(retryAfter !== undefined ? { retryAfter } : {}) });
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
    const raw = (e as { cause?: { code?: unknown } })?.cause?.code ?? (e as { code?: unknown })?.code;
    const code = typeof raw === "string" && /^[A-Z0-9_]{1,40}$/.test(raw) ? raw : undefined;
    if (code && UNTRUSTED_CERT.has(code)) {
      return new ReyaConnectionError(
        `the TLS certificate of ${baseUrl} could not be verified (${code})`,
        "Pass caFile (or set REYA_BROWSER_CA_FILE) with the certificate authority that signed it, and use the host name the certificate names.",
        { code: TLS_UNTRUSTED },
      );
    }
    return new ReyaConnectionError(
      `cannot reach the service at ${baseUrl}${code ? ` (${code})` : ""}`,
      "Is it running? Start it with `reya-browser start`, or pass baseUrl.",
    );
  }
}

/**
 * A session's live events: iterate it with `for await`. Iteration ends when the service ends the
 * stream, with `endReason` set; when it ends it because the API key was revoked, rotated or
 * expired, iteration throws a ReyaAuthError (UNAUTHORIZED) instead. Nothing reconnects.
 */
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
          if (this.parser.endReason === KEY_GONE) {
            throw new ReyaAuthError("UNAUTHORIZED",
              "the event stream ended: the API key it was opened with is no longer valid (revoked, rotated or expired)",
              "Get the current key from the operator and open a new stream; this client does not reconnect on its own.");
          }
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
  #fetch: typeof fetch;
  #token: Token | undefined;
  #credential: Promise<Token> | undefined;
  #baseUrl: string | undefined;
  #ready: Promise<void> | undefined;
  readonly #retries: number;
  readonly #maxWaitMs: number;
  #clientId: string | undefined;
  #connecting: Promise<string> | undefined;
  #closed = false;

  constructor(options: ClientOptions = {}) {
    super();
    this.#options = { ...options };
    delete this.#options.token; // kept only inside a Token
    delete this.#options.apiKey;
    this.name = options.name ?? "typescript";
    this.timeoutMs = options.timeoutMs;
    const retries = options.rateLimitRetries ?? DEFAULT_RATE_LIMIT_RETRIES;
    if (!Number.isInteger(retries) || retries < 0) throw new ReyaError("INVALID_PARAMS", "rateLimitRetries must be 0 (off) or more");
    this.#retries = retries;
    this.#maxWaitMs = options.maxRetryWaitMs ?? DEFAULT_MAX_RETRY_WAIT_MS;
    const f = options.fetch ?? globalThis.fetch;
    if (typeof f !== "function") throw new ReyaError("INVALID_PARAMS", "no fetch: use Node.js 18 or later, or pass options.fetch");
    // Called unbound-safe: some fetch implementations need globalThis as this.
    this.#fetch = ((input: Parameters<typeof fetch>[0], init?: Parameters<typeof fetch>[1]) => f.call(globalThis, input, init)) as typeof fetch;
    if (options.token !== undefined || options.apiKey !== undefined) {
      // Resolved now, so the value lives only inside a Token; a bad one is reported by the first
      // call, and until then the rejection is not "unhandled".
      this.#credential = resolveCredential({ token: options.token, apiKey: options.apiKey, tokenFile: options.tokenFile, apiKeyFile: options.apiKeyFile });
      this.#credential.catch(() => undefined);
    }
  }

  /** Which kind of credential this client sends, once known: "key" (an API key) or "token". */
  get credential(): "key" | "token" | undefined {
    return this.#token?.kind;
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
      const o = this.#options;
      this.#ready = (async () => {
        const url = await resolveBaseUrl(o.baseUrl, process.env, o.dangerouslyAllowInsecureHttp === true);
        const tok = await (this.#credential ?? resolveCredential({ tokenFile: o.tokenFile, apiKeyFile: o.apiKeyFile }));
        if (url.startsWith("https:")) {
          const pem = await readCaFile(o.caFile);
          if (pem !== undefined) {
            if (o.fetch) throw new ReyaError("INVALID_PARAMS", "pass caFile or fetch, not both", "A custom fetch brings its own TLS settings.");
            this.#fetch = fetchWithCa(pem);
          }
        }
        this.#baseUrl = url;
        this.#token = tok;
      })();
    }
    const ready = this.#ready;
    try {
      await ready;
    } catch (e) {
      // Files and addresses may be fixed later (e.g. the service starts): try again next time. A
      // credential passed as a value stays refused.
      if (this.#ready === ready) this.#ready = undefined;
      throw e;
    }
  }

  /** Repeat a call refused with RATE_LIMITED after its Retry-After, when it is safe to. */
  async #retrying<T>(retryable: boolean, options: CallOptions, attempt: (o: CallOptions) => Promise<T>): Promise<T> {
    const timeout = options.timeoutMs ?? this.timeoutMs;
    const deadline = timeout !== undefined && timeout > 0 ? Date.now() + timeout : undefined;
    for (let tries = 0; ; tries++) {
      const o: CallOptions = { ...options };
      if (deadline !== undefined) o.timeoutMs = Math.max(1, deadline - Date.now());
      try {
        return await attempt(o);
      } catch (e) {
        if (!(e instanceof ReyaRateLimitError) || e.code !== "RATE_LIMITED" || !retryable || tries >= this.#retries) throw e;
        const waitMs = (e.retryAfter ?? 1) * 1000;
        if (waitMs > this.#maxWaitMs || (deadline !== undefined && Date.now() + waitMs >= deadline)) throw e;
        await sleep(waitMs, options.signal);
      }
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
    return this.#retrying(RETRYABLE_TOOLS.has(tool as ToolName), options, async (o) => {
      const id = await this.connect(o);
      return this.#request("POST", path, args, id, o);
    });
  }

  #get(path: string, options: CallOptions): Promise<Result> {
    return this.#retrying(true, options, (o) => this.#request("GET", path, undefined, undefined, o));
  }

  /**
   * Which credential the service takes this client's for (GET /v1/auth) and, for an API key, its
   * id, name, expiry and restrictions (tools, profiles, secrets, limits). Never the key itself.
   */
  async whoami(options: CallOptions = {}): Promise<AuthInfo> {
    const res = await this.#get("/v1/auth", options);
    return authInfo(res.data);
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
    const res = await this.#get("/v1/tools", options);
    const tools = (res.data as { tools?: unknown } | undefined)?.tools;
    return Array.isArray(tools) ? tools : [];
  }

  /** The service's version and API version. */
  async version(options: CallOptions = {}): Promise<{ version: string; api: number }> {
    const res = await this.#get("/v1/version", options);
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

function sleep(ms: number, signal: AbortSignal | undefined): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(new ReyaCancelledError("the call was cancelled while waiting to retry"));
      return;
    }
    const onAbort = () => {
      clearTimeout(t);
      reject(new ReyaCancelledError("the call was cancelled while waiting to retry"));
    };
    const t = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

/** What an API key is narrowed to; empty lists and zeros mean the service's defaults. */
export interface KeyRestrictions {
  /** Client addresses or networks the key is accepted from; empty accepts any. */
  cidrs: string[];
  /** Tools the key may call; empty allows every tool the service serves. */
  tools: string[];
  /** Persistent profiles it may use ("*": any); empty allows throwaway sessions only. */
  profiles: string[];
  /** The only vault secrets it may use; empty allows every secret. */
  secrets: string[];
  /** Requests per minute; 0 means the service's default. */
  ratePerMin: number;
  /** Sessions, API clients and event streams it may hold at once; 0 means its default share. */
  maxSessions: number;
  maxClients: number;
  maxStreams: number;
}

/** An API key as its holder may see it: never the key itself. */
export interface KeyInfo {
  /** The public id (the 16 hex characters after rbk_). */
  id: string;
  name: string;
  /** Always "agent". */
  role: string;
  status: string;
  /** RFC 3339 times. */
  created: string;
  expires?: string;
  revoked?: string;
  rotated?: string;
  /** How many times its secret was rotated. */
  generation: number;
  restrict: KeyRestrictions;
}

/** Who the service takes this client for (whoami()). */
export interface AuthInfo {
  /** "key" or "agent_token". */
  credential: string;
  /** Whether the service counts the request as coming from another machine. */
  remote: boolean;
  /** Whether it came over TLS (the service's own, or a trusted proxy's). */
  tls: boolean;
  /** The API key's description, when the credential is a key. */
  key?: KeyInfo;
}

function strs(v: unknown): string[] {
  return Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : [];
}

function int(v: unknown): number {
  return typeof v === "number" && Number.isInteger(v) ? v : 0;
}

function authInfo(data: unknown): AuthInfo {
  const d = (data && typeof data === "object" ? data : {}) as Record<string, unknown>;
  const out: AuthInfo = { credential: String(d.credential ?? ""), remote: d.remote === true, tls: d.tls === true };
  const k = d.key;
  if (k && typeof k === "object") {
    const kk = k as Record<string, unknown>;
    const r = (kk.restrict && typeof kk.restrict === "object" ? kk.restrict : {}) as Record<string, unknown>;
    const key: KeyInfo = {
      id: String(kk.id ?? ""),
      name: String(kk.name ?? ""),
      role: String(kk.role ?? ""),
      status: String(kk.status ?? ""),
      created: String(kk.created ?? ""),
      generation: int(kk.generation),
      restrict: {
        cidrs: strs(r.cidrs),
        tools: strs(r.tools),
        profiles: strs(r.profiles),
        secrets: strs(r.secrets),
        ratePerMin: int(r.rate_per_min),
        maxSessions: int(r.max_sessions),
        maxClients: int(r.max_clients),
        maxStreams: int(r.max_streams),
      },
    };
    for (const f of ["expires", "revoked", "rotated"] as const) {
      const v = kk[f];
      if (typeof v === "string" && v) key[f] = v;
    }
    out.key = key;
  }
  return out;
}
