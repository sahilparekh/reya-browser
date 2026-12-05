import type { ErrorCode, Result } from "./generated.js";

/**
 * The answer was not the service's JSON envelope. The one code only this client uses; every
 * other code is the service's own (see ErrorCode).
 */
export const BAD_RESPONSE = "BAD_RESPONSE";

/** The service's TLS certificate could not be verified (this client's own code). */
export const TLS_UNTRUSTED = "TLS_UNTRUSTED";

/** A code the service answers with, or a newer one this client does not list. */
export type Code = ErrorCode | typeof BAD_RESPONSE | typeof TLS_UNTRUSTED | (string & {});

/** Codes of ReyaAuthError. */
export const AUTH_CODES: ReadonlySet<string> = new Set(["UNAUTHORIZED", "AUTH_LOCKED", "TLS_REQUIRED", "REMOTE_KEY_REQUIRED", "OPERATOR_LOCAL_ONLY"]);
/** Codes of ReyaRateLimitError. */
export const LIMIT_CODES: ReadonlySet<string> = new Set(["RATE_LIMITED", "API_BUSY", "SESSION_LIMIT"]);
/** Codes of ReyaForbiddenError. */
export const FORBIDDEN_CODES: ReadonlySet<string> = new Set(["PROFILE_NOT_ALLOWED", "SECRET_NOT_ALLOWED"]);

/** What else an error may carry. */
export interface ErrorExtra {
  status?: number;
  result?: Result;
  /** Seconds the service asked to wait (Retry-After). */
  retryAfter?: number;
}

/**
 * A call failed: the service refused it, the tool reported an error, or the request did not
 * complete. `code` is stable; `hint` says what to do next. Messages never contain the token, the
 * API key, request bodies or headers.
 */
export class ReyaError extends Error {
  /** Stable UPPER_SNAKE code to branch on. */
  readonly code: Code;
  /** What to do next, or "". */
  readonly hint: string;
  /** The HTTP status, or undefined when the service did not answer. */
  readonly status?: number;
  /** The whole result envelope when the service sent one (its notices, the page it was on). */
  readonly result?: Result;
  /** The bare message, without code and hint. */
  readonly detail: string;
  /** Seconds the service asked to wait before trying again (Retry-After, with RATE_LIMITED and AUTH_LOCKED). */
  readonly retryAfter?: number;

  constructor(code: Code, message: string, hint = "", extra: ErrorExtra = {}) {
    super(`${code}: ${message}${hint ? ` (hint: ${hint})` : ""}`);
    this.name = "ReyaError";
    this.code = code;
    this.detail = message;
    this.hint = hint;
    if (extra.status !== undefined) this.status = extra.status;
    if (extra.result !== undefined) this.result = extra.result;
    if (extra.retryAfter !== undefined) this.retryAfter = extra.retryAfter;
  }
}

/** The service could not be reached (code SERVICE_UNAVAILABLE), or its TLS certificate could not be verified (TLS_UNTRUSTED). */
export class ReyaConnectionError extends ReyaError {
  constructor(message: string, hint = "", extra: ErrorExtra & { code?: "SERVICE_UNAVAILABLE" | typeof TLS_UNTRUSTED } = {}) {
    super(extra.code ?? "SERVICE_UNAVAILABLE", message, hint, extra);
    this.name = "ReyaConnectionError";
  }
}

/**
 * The answer did not come in time (code TIMEOUT). When the client's own timeout ran out,
 * `status` is undefined and the request was abandoned, which makes the service cancel the call.
 */
export class ReyaTimeoutError extends ReyaError {
  constructor(message: string, hint = "", extra: ErrorExtra = {}) {
    super("TIMEOUT", message, hint, extra);
    this.name = "ReyaTimeoutError";
  }
}

/** The call was cancelled (code CANCELLED): by an AbortSignal, or by the service. */
export class ReyaCancelledError extends ReyaError {
  constructor(message: string, hint = "", extra: ErrorExtra = {}) {
    super("CANCELLED", message, hint, extra);
    this.name = "ReyaCancelledError";
  }
}

/**
 * The credential or the transport was refused: UNAUTHORIZED (unknown, wrong, revoked or expired;
 * the service does not say which), AUTH_LOCKED (too many refused credentials from this address;
 * see retryAfter), TLS_REQUIRED (plain HTTP from another machine), REMOTE_KEY_REQUIRED (the agent
 * token from another machine: use an API key), OPERATOR_LOCAL_ONLY. Never retried.
 */
export class ReyaAuthError extends ReyaError {
  constructor(code: Code, message: string, hint = "", extra: ErrorExtra = {}) {
    super(code, message, hint, extra);
    this.name = "ReyaAuthError";
  }
}

/**
 * Over a limit: RATE_LIMITED (the API key's request budget; retryAfter says when to retry),
 * API_BUSY or SESSION_LIMIT (the key's or the service's share of clients, streams or sessions).
 */
export class ReyaRateLimitError extends ReyaError {
  constructor(code: Code, message: string, hint = "", extra: ErrorExtra = {}) {
    super(code, message, hint, extra);
    this.name = "ReyaRateLimitError";
  }
}

/** The API key may not use this profile (PROFILE_NOT_ALLOWED) or secret (SECRET_NOT_ALLOWED); whoami() lists what it may use. */
export class ReyaForbiddenError extends ReyaError {
  constructor(code: Code, message: string, hint = "", extra: ErrorExtra = {}) {
    super(code, message, hint, extra);
    this.name = "ReyaForbiddenError";
  }
}

/** The error for a code the service answered with. */
export function errorFor(code: Code, message: string, hint: string, extra: ErrorExtra): ReyaError {
  switch (code) {
    case "TIMEOUT":
      return new ReyaTimeoutError(message, hint, extra);
    case "CANCELLED":
      return new ReyaCancelledError(message, hint, extra);
    case "SERVICE_UNAVAILABLE":
      return new ReyaConnectionError(message, hint, extra);
  }
  if (AUTH_CODES.has(code)) return new ReyaAuthError(code, message, hint, extra);
  if (LIMIT_CODES.has(code)) return new ReyaRateLimitError(code, message, hint, extra);
  if (FORBIDDEN_CODES.has(code)) return new ReyaForbiddenError(code, message, hint, extra);
  return new ReyaError(code, message, hint, extra);
}
