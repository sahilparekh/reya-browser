import type { ErrorCode, Result } from "./generated.js";

/**
 * The answer was not the service's JSON envelope. The one code only this client uses; every
 * other code is the service's own (see ErrorCode).
 */
export const BAD_RESPONSE = "BAD_RESPONSE";

/** A code the service answers with, or a newer one this client does not list. */
export type Code = ErrorCode | typeof BAD_RESPONSE | (string & {});

/**
 * A call failed: the service refused it, the tool reported an error, or the request did not
 * complete. `code` is stable; `hint` says what to do next. Messages never contain the token,
 * request bodies or headers.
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

  constructor(
    code: Code,
    message: string,
    hint = "",
    extra: { status?: number; result?: Result; cause?: unknown } = {},
  ) {
    super(`${code}: ${message}${hint ? ` (hint: ${hint})` : ""}`, extra.cause === undefined ? undefined : { cause: extra.cause });
    this.name = "ReyaError";
    this.code = code;
    this.detail = message;
    this.hint = hint;
    if (extra.status !== undefined) this.status = extra.status;
    if (extra.result !== undefined) this.result = extra.result;
  }
}

/** The service could not be reached (code SERVICE_UNAVAILABLE). */
export class ReyaConnectionError extends ReyaError {
  constructor(message: string, hint = "", extra: { status?: number; result?: Result; cause?: unknown } = {}) {
    super("SERVICE_UNAVAILABLE", message, hint, extra);
    this.name = "ReyaConnectionError";
  }
}

/**
 * The answer did not come in time (code TIMEOUT). When the client's own timeout ran out,
 * `status` is undefined and the request was abandoned, which makes the service cancel the call.
 */
export class ReyaTimeoutError extends ReyaError {
  constructor(message: string, hint = "", extra: { status?: number; result?: Result; cause?: unknown } = {}) {
    super("TIMEOUT", message, hint, extra);
    this.name = "ReyaTimeoutError";
  }
}

/** The call was cancelled (code CANCELLED): by an AbortSignal, or by the service. */
export class ReyaCancelledError extends ReyaError {
  constructor(message: string, hint = "", extra: { status?: number; result?: Result; cause?: unknown } = {}) {
    super("CANCELLED", message, hint, extra);
    this.name = "ReyaCancelledError";
  }
}
