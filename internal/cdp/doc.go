// Package cdp is Reya Browser's own thin Chrome DevTools Protocol client.
//
// It moves messages over a Transport (the --remote-debugging-pipe pipes by
// default), correlates replies with calls by id, routes events to flat target
// sessions by sessionId, and puts a stealth call policy in front of every
// outgoing call. Typed commands come from cdproto: a *Session implements
// cdproto's cdp.Session, so cdp.Call(ctx, s, page.Navigate, params) works.
//
// Why not an existing client: we need one choke point that every outgoing
// method passes (so methods that pages can detect, such as Runtime.enable, are
// never sent), and a reader that never blocks on a slow consumer.
//
// The layers, bottom up:
//
//   - Transport: whole JSON messages in and out (PipeTransport, the fake in
//     package cdptest, and RecordingTransport, a wrapper that records every
//     outgoing frame).
//   - Conn: one per browser. A reader goroutine resolves replies and queues
//     events per session; a writer goroutine serializes writes; Close fails
//     every pending call at once and waits for all goroutines.
//   - Session: Call, Subscribe/Listen, OnEvent. One dispatcher goroutine per
//     session delivers events in order.
//   - Policy: the table of banned and restricted methods, script hygiene, the
//     off/standard/strict modes, grants carried in the call's context, and an
//     AuditLog of every call.
package cdp
