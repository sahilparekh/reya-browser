# Warm pool

This page covers the warm pool: browsers the background service starts ahead of time, so that a new session gets
one at once instead of waiting for a browser to start.

Starting a browser takes from a few hundred milliseconds to a few seconds. With the pool on, a session that can use
a pooled browser skips that wait. With the pool off (the default) nothing changes.

## Turn it on

```toml
[pool]
size = 2                  # browsers kept ready; 0 (the default) turns the pool off
max_age = "10m"           # a pooled browser is replaced this long after it started
min_free_memory_mb = 1024 # below this much free memory the pool ends its browsers, one at a time, and starts none
```

Then restart the service (`reya-browser stop`, `reya-browser start`). Limits: `pool.size` is 0 to 16 and at most
`sessions.max`; `pool.max_age` is 30s to 24h; `pool.min_free_memory_mb` of 0 turns the memory check off. See
[Configuration](configuration.md#pool).

Only the background service (`reya-browser start` or `reya-browser daemon`) runs a pool. A `reya-browser mcp`
process that runs its own browsers, a one-shot tool command, `reya-browser login` and `reya-browser replay` start
their browsers as before.

## Which sessions get a pooled browser

Only a session whose browser would be started exactly as the pooled ones were:

- a throwaway profile (a session with a saved profile never does: its profile folder is what it is);
- headless (`browser.headless = true`, or `auto` on a machine without a display);
- the default engine, browser binary and window;
- no proxy, and no `proxy.default`;
- no locale, time zone or download folder of its own.

Any other session starts its own browser as before. If the default session settings cannot be pooled (headed, or
proxied by `proxy.default`), the pool starts nothing.

## What a pooled browser is

A pooled browser has been started and has done nothing else: no page was opened or visited, nothing was attached
to it, it belongs to no agent and has seen no secret. When it is handed out it gets its session's setup (tabs,
recording, the session's own secrets and input) as a new browser would, and it carries a persona of its own made
the way a new session's is. Pages cannot tell a pooled browser from a new one: a page's clock starts at its own
navigation, and storage, history, permissions and the window are those of a new browser.

## How it shares the machine

- Pooled browsers count against `sessions.max`: the pool fills only what the running sessions leave free and gives
  a browser up before a new session would go over the limit.
- It never holds a session back: it starts one browser at a time, waits while any session's browser is starting and
  for a moment after, and backs off after failures.
- Below `pool.min_free_memory_mb` of free memory it ends its browsers, one at a time, and starts none until there is
  room again.
- Pooled browsers are checked for health, replaced when they crash, stop answering or reach `pool.max_age`, ended
  when the service stops and, like any session's browser, ended by the next start's clean-up if the service died.

## See what it does

`reya-browser status` and `reya-browser doctor` show the pool. The metrics (see
[Observability](observability.md#metrics)) count it:

| metric | labels |
|---|---|
| `reya_pool_browsers` | `state` (`ready`, `starting`) |
| `reya_pool_target` | |
| `reya_pool_hits_total` | |
| `reya_pool_misses_total` | `reason`: `profile` (a saved profile), `settings` (its launch would differ), `empty` (none ready), `changed` (the browser or settings changed since the pooled ones started), `unusable` (a hand-out failed; a new browser was started) |
| `reya_pool_discarded_total` | `reason` (`max_age`, `crashed`, `unresponsive`, `shrink`, `changed`, `stopping`) |
| `reya_pool_launches_total` | `outcome` (`ok`, `failed`) |
