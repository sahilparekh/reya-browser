/**
 * TypeScript client for the Reya Browser agent API.
 *
 * Every tool the service serves is a method with typed parameters, generated from the
 * service's own tool catalog; every call resolves to a Result or rejects with a ReyaError. Only
 * the agent API is covered: operator functions (providing secrets, takeover, dashboard links,
 * webhooks, recordings management) are not part of this client.
 *
 * @packageDocumentation
 */

export {
  EventStream,
  ReyaBrowser,
  Session,
  VERSION,
  type AuthInfo,
  type ClientOptions,
  type KeyInfo,
  type KeyRestrictions,
  type StreamOptions,
} from "./client.js";
export { CA_FILE_ENV, KEY_ENV, KEY_FILE_ENV, dataDir, defaultTokenFile, runDir } from "./config.js";
export {
  BAD_RESPONSE,
  TLS_UNTRUSTED,
  ReyaAuthError,
  ReyaCancelledError,
  ReyaConnectionError,
  ReyaError,
  ReyaForbiddenError,
  ReyaRateLimitError,
  ReyaTimeoutError,
  type Code,
} from "./errors.js";
export * from "./generated.js";
export { secretRef, totpRef } from "./secrets.js";
export type { Event, Gap, StreamItem } from "./sse.js";
