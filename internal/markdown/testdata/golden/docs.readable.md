# Configuring the HTTP client

Every request the SDK makes goes through a single `Client`. You can tune its timeouts, retry policy and proxy settings when you create it. The defaults are safe for most applications, but long-running jobs usually want longer timeouts and more retries.

Note

Options set on a request override the client's defaults for that request only.

## Timeouts

Use `WithTimeout` to bound the whole request, including reading the body:

```go
client := widget.NewClient(
	widget.WithTimeout(30 * time.Second),
	widget.WithUserAgent("my-app/1.0"),
)
```

On the command line, the same setting is an environment variable:

```shell
export WIDGET_TIMEOUT=30s
widget fetch --url https://api.widget.test/items
```

## Retries

Failed requests are retried with exponential backoff. The table lists the options:

| Option | Default | Description |
| --- | --- | --- |
| `MaxRetries` | 3 | How many times a request is retried. |
| `MinBackoff` | 100ms | Delay before the first retry. |
| `RetryOn` | 5xx, 429 | Status codes that are retried \| including rate limits. |

In JavaScript the option names are camel-cased:

```js
const client = new Client({ maxRetries: 5, minBackoff: "200ms" });
// Template literals contain backticks: `${client.name}`
```

## Proxies

The client honours `HTTPS_PROXY`. To set a proxy explicitly, see [WithProxy](https://docs.widget.test/v2/api/client.html#WithProxy) in the API reference.

```
plain preformatted text
    with indentation kept
```
