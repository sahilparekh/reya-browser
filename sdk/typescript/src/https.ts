// A fetch for https:// with extra trusted certificates. Node's global fetch cannot be given a CA
// without a dependency, so when the client is given one (caFile or REYA_BROWSER_CA_FILE) it
// sends its requests through node:https instead, with the same shape as fetch: no redirects are
// followed, the abort signal ends the request, the host name is always verified.

import { request as httpRequest, type IncomingMessage } from "node:http";
import { request as httpsRequest } from "node:https";
import { Readable } from "node:stream";
import { rootCertificates } from "node:tls";

/** A fetch that trusts `ca` (PEM) besides Node's own trusted certificates. */
export function fetchWithCa(ca: string): typeof fetch {
  const trusted = [...rootCertificates, ca];
  return ((input: Parameters<typeof fetch>[0], init: RequestInit = {}) =>
    new Promise<Response>((resolve, reject) => {
      const url = new URL(typeof input === "string" ? input : input instanceof URL ? input.href : input.url);
      const headers: Record<string, string> = {};
      new Headers(init.headers).forEach((v, k) => {
        headers[k] = v;
      });
      const body = typeof init.body === "string" ? init.body : undefined;
      if (init.body != null && body === undefined) {
        reject(new TypeError("only string bodies are supported"));
        return;
      }
      if (body !== undefined) headers["content-length"] = String(Buffer.byteLength(body));
      const options = {
        method: init.method ?? "GET",
        headers,
        ...(init.signal ? { signal: init.signal } : {}),
      };
      const onResponse = (res: IncomingMessage) => {
        const h = new Headers();
        for (const [k, v] of Object.entries(res.headers)) {
          if (v === undefined) continue;
          for (const one of Array.isArray(v) ? v : [v]) h.append(k, one);
        }
        const status = res.statusCode ?? 0;
        const noBody = status === 204 || status === 205 || status === 304 || options.method === "HEAD";
        if (noBody) res.resume();
        try {
          resolve(new Response(noBody ? null : (Readable.toWeb(res) as unknown as ReadableStream<Uint8Array>), { status, headers: h }));
        } catch (e) {
          res.destroy();
          reject(e);
        }
      };
      const req =
        url.protocol === "https:"
          ? httpsRequest(url, { ...options, ca: trusted, minVersion: "TLSv1.2" }, onResponse)
          : httpRequest(url, options, onResponse);
      req.on("error", reject);
      req.end(body);
    })) as typeof fetch;
}
