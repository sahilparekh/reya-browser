import { BAD_RESPONSE, ReyaError } from "./errors.js";

/** One event of a session's event stream. */
export interface Event {
  /** The event's sequence number; pass it as `since` to resume after it. */
  seq: number;
  /** The session's id. */
  session: string;
  /** A dotted type such as tab.opened or download.done. */
  type: string;
  /** When the service stored it (RFC 3339). */
  ts: string;
  /** The tab it concerns, if any. */
  tab?: string;
  /** The event's own payload. */
  data?: unknown;
}

/** Events were lost between the cursor and `oldest` (they left the service's retention). */
export interface Gap {
  oldest: number;
  dropped?: number;
}

/** What an event stream yields: an event, or a report of lost events. */
export type StreamItem = { kind: "event"; event: Event } | { kind: "gap"; gap: Gap };

/** Parses the lines of a text/event-stream. `endReason` is set when the service ends the stream. */
export class SSEParser {
  private eventName = "";
  private data: string[] = [];
  lastId: string | undefined;
  endReason: string | undefined;

  /** Feed one line (without its line break); returns an item when one is complete. */
  feed(line: string): StreamItem | undefined {
    if (line === "") return this.dispatch();
    if (line.startsWith(":")) return undefined;
    const i = line.indexOf(":");
    const name = i < 0 ? line : line.slice(0, i);
    let value = i < 0 ? "" : line.slice(i + 1);
    if (value.startsWith(" ")) value = value.slice(1);
    if (name === "event") this.eventName = value;
    else if (name === "data") this.data.push(value);
    else if (name === "id") this.lastId = value;
    return undefined;
  }

  private dispatch(): StreamItem | undefined {
    const name = this.eventName || "message";
    const text = this.data.join("\n");
    this.eventName = "";
    this.data = [];
    if (!text) return undefined;
    let d: unknown;
    try {
      d = JSON.parse(text);
    } catch {
      throw new ReyaError(BAD_RESPONSE, "an event stream message is not JSON");
    }
    if (!d || typeof d !== "object" || Array.isArray(d)) throw new ReyaError(BAD_RESPONSE, "an event stream message is not a JSON object");
    const o = d as Record<string, unknown>;
    if (name === "end") {
      this.endReason = typeof o.reason === "string" && o.reason ? o.reason : "ended";
      return undefined;
    }
    if (name === "gap") {
      const gap: Gap = { oldest: Number(o.oldest ?? 0) };
      if (typeof o.dropped === "number") gap.dropped = o.dropped;
      return { kind: "gap", gap };
    }
    if (name !== "message") return undefined;
    const event: Event = {
      seq: Number(o.seq ?? 0),
      session: String(o.session ?? ""),
      type: String(o.type ?? ""),
      ts: String(o.ts ?? ""),
    };
    if (typeof o.tab === "string" && o.tab) event.tab = o.tab;
    if (o.data !== undefined && o.data !== null) event.data = o.data;
    return { kind: "event", event };
  }
}
