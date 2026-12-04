# Fixture site

Static files for the integration-test website served by `internal/testsite`.
Each top-level folder is a virtual host: `app.test/index.html` is served at `http(s)://app.test/`.

- `app.test`: the application under test
- `idp.test`: a separate origin acting as an identity provider (OAuth popup, FedCM)
- `evil.test`: an untrusted origin for cross-site and secret-scoping tests

Dynamic endpoints are registered in Go with `Site.Handle`.
