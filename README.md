# idp-browser

The browser of the IDP TELOS platform: a render pool that idp-web uses to read pages whose text is made by JavaScript (layer 1), later browsing sessions and member takeover (layers 2 and 3). Plan: the platform repository, `docs/adr/browser-capability-plan.md`.

This repository holds **layer 1** (tasks L1-1 and L1-2 of the plan): the render pool and the browser egress proxy. Of layer 2 (`docs/adr/browser-layer2-design.md` in the platform repository) it holds the proxy's half, registrations for browsing sessions (ADR-0001 D15 to D19; off until a session key is configured), and the **session pod** (D20 to D26): one Chromium for one browsing session, driven step by step by a session manager that does not exist yet (batch L2-3). Nothing deploys either.

```
idp-web ──POST /render (signed, ES256)──▶ idp-browser ──▶ Chromium (one browser context per render)
                                               │                    │
                                  register/finish a render          └─ every request ─▶ idp-browser-proxy ──▶ the public internet
                                  (admin port, shared key)               (public addresses only, per-render budget, audit)
```

| Binary | What it is | Image |
|---|---|---|
| `cmd/idp-browser` | the renderer: `POST /render {url, timeoutMs, maxBytes}`, the pool of Chromium processes (chromedp) | `idp-browser`: a pinned Chromium (chromedp `headless-shell`) and the binary, no shell |
| `cmd/idp-browser-proxy` | the egress proxy: CONNECT and plain-HTTP forwarding to public addresses only | `idp-browser-proxy`: one static binary |
| `cmd/idp-browser-session` | a session pod: open an address a member confirmed, read the page with numbered links, follow them, go back, extract the text. One process serves one session and exits | in `idp-browser`, next to the renderer (`--entrypoint /idp-browser-session`) |

Why two binaries and not a mode of one: the renderer pod may reach only the proxy and the proxy pod may reach the internet and not the cluster (NetworkPolicy); one pod cannot have both rules, and the pod that is on the internet should not carry a browser (ADR-0001 D3).

## The API

`POST /render`, body `{"url": "https://example.com/a", "timeoutMs": 15000, "maxBytes": 5242880}` (`timeoutMs` 1000 to 60000, default 15000; `maxBytes` 1024 to 20 MiB, default 5 MiB). Header `Authorization: Bearer <assertion>`: idp-web's ES256 signature over the request (`internal/caller`; ADR-0001 D8).

Success, 200: `{"finalUrl", "html", "status", "title", "requests", "blocked", "bytes", "ms", "truncated"?, "limit"?, "settled"}`.
Failure: `{"error": {"code": "<reason code>", "message": "..."}}` with 400 `invalid_request`, 422 `not_allowed`, 502 `render_failed` and `blocked_by_site`, 503 `render_busy`, 504 `render_timeout`, and 401 `unauthorized` for a request that is not idp-web's.

## The messages of a session pod

For the session manager (L2-3); `internal/sessionwire` has the types, the reason codes, the bounds and the signer. One port, `POST` with a JSON object, one action at a time.

- **Who**: `GET /v1/identity` (no signature) → `{"pod": "<POD_UID, or a random id>", "state": "fresh|claimed|ended"}`.
- **Envelope**, on every other message: `Authorization: Idp-Session <claims>.<signature>`, both base64url without padding. Claims: `{"pod", "session" (32 hex digits), "exp" (Unix seconds, at most 60 s ahead), "id" (16 to 64 of A-Za-z0-9_-, used once), "method", "path", "body" (SHA-256 of the body, hex)}`. The signature is Ed25519 over `idp-browser-session/1\n` and the claims as sent (the base64url text). The pod holds the public key (PEM, PKIX).

| Path | Body | Answer | The window at the proxy |
|---|---|---|---|
| `/v1/claim` | `{"proxy": "host:3128", "registration", "token", "lifeMs", "idleMs", "actionMs"}` (1 s to 60 min, 60 min, 30 s) | status | closed |
| `/v1/open`, `/v1/navigate` | `{"url"}`, an address the member confirmed | page | open, new page |
| `/v1/follow` | `{"ref": "e12", "generation": 3}` | page | open, new page |
| `/v1/back` | `{}` | page | open, new page |
| `/v1/scroll` | `{}` (to the bottom) | page | open |
| `/v1/snapshot` | `{}` | page | closed |
| `/v1/link` | `{"ref", "generation"}` | `{"ref", "url", "offSite"?}` | closed |
| `/v1/extract` | `{}` | `{"url", "title", "status", "generation", "text", "cut"?}` | closed |
| `/v1/status` | `{}`; the heartbeat, at any time | `{"pod", "state", "busy"?, "site"?, "generation"?, "ended"?}` | closed |
| `/v1/close` | `{}`, at any time | status; the process exits | closed |

A **page**: `{"url", "title", "status", "generation", "pageVisible", "sameDocument"?, "settled", "items": [...], "cut"?: ["items"|"text"|"refs"|"nodes"|"time"], "popupsClosed"?, "stopped"?: [{"code", "host"}], "refs", "requestsRefused"?, "challenge"?}`. `refs` is how many refs the generation has: what one follow could choose between. An **item**: `{"role": "heading|text|link|button|input|image|frame", "text"?, "level"?, "kind"?, "ref"?, "host"?, "cut"?}`, in reading order. `host` on a link says that it leaves the confirmed site, on a frame whose content is not here. Within a generation a ref means one address and never another; every navigation of the main frame begins a new one, and older refs answer `stale_ref`. Strings are the page's own words, bounded and without control characters, **not** neutralised: that is the manager's (T11). An answer is at most 1 MiB: 4,000 items, 192 KiB of text, 2,000 refs.

An **error**: `{"error": {"code", "host"?, "address"?, "detail"?, "ended"?, "pageVisible"?}}`. `pageVisible` goes by the kind of the message: true for `open`, `navigate`, `follow`, `back` and `scroll` as soon as the signature holds, refusals included, because the manager opens the window before it sends them and a page that keeps trying sees that. The manager counts by kind.

For the manager: sign for 30 s, not 60 (a clock that is a few seconds off would make it `valid_too_long`). Going back from an https page to an earlier http page of the same site is a `downgrade` and is refused: the tool's text has to say so. A pod is claimed once for good: it leaves a file `claimed` in its profile directory and does not start on that directory again. One that is killed before any claim leaves the browser's files there and does not start again either: delete pods that never become ready, not only used ones.

| HTTP | Codes |
|---|---|
| 401 | `unsigned`, `bad_signature`, `bad_envelope`, `wrong_pod`, `expired`, `valid_too_long`, `wrong_request`, `replayed`, `wrong_session` |
| 400, 404 | `bad_request`, `not_found` |
| 409 | `not_claimed`, `already_claimed`, `busy`, `stale_ref`, `no_such_ref`, `no_page`, `no_previous` |
| 410 | `session_ended` with `ended`: `closed`, `expired`, `idle`, `memory`, `browser_failed`, `claim_failed`, `stopped`, `fault` |
| 422 | `bad_address` (`address`: the form that may be asked for instead), `not_allowed` (`detail`: the proxy's reason), `off_site`, `downgrade`, `robots_disallowed`, `robots_unreachable` |
| 502, 504 | `claim_failed`, `not_a_page` (a file, an empty answer), `load_failed` (`detail`: `ERR_...`), `load_timeout`, `page_stuck`, `answer_too_large` |

`no_window` occurs only in `stopped`: the page wanted to navigate while no action was under way.

## Build and test

| Command | What it does |
|---|---|
| `make test` | vet, `go test -race ./...`: the proxy, the signature, the service, the address rules, the manifests (`tests/deploy`). Needs no Chromium. |
| `make test-browser` | the tests that need Chromium (`tests/browser`, build tag `browser`): builds the images offline, then runs one static test binary **inside the renderer image** as the pod's user. Needs Docker and the Chromium base image in the daemon (`CHROMIUM_IMAGE=<image>` if it has another name; see `docs/RUNBOOK.md`). `TESTFLAGS="-test.run TestWebRTC"` runs one. |
| `make smoke-real URL=https://…` | renders one real page through the real images on throwaway networks (renderer has no way out but the proxy), signs the request as idp-web will, prints the answer and the proxy's audit summary; removes everything it started. See RUNBOOK 7.1. |
| `make image` | `deploy/build.sh`: both images, offline. |

## Documents

- `docs/adr/ADR-0001-browser-design.md`: the decisions, with the removal table (each control removed once, the test that fails).
- `docs/RUNBOOK.md`: deployment, settings, the Chromium image and its updates, failure table.
- `deploy/kubernetes/`: the manifests (namespace `idp-browser`, RuntimeClass as a setting, NetworkPolicy).

## Licences

This repository: PolyForm Noncommercial 1.0.0 (`LICENSE`). Dependencies: chromedp v0.24.0 and cdproto v0.160.8 (MIT), `golang.org/x/net` and `golang.org/x/text` (BSD-3-Clause), `golang.org/x/crypto/x509roots/fallback` (BSD-3-Clause; Mozilla's root certificates, in the session binary only), `gopkg.in/yaml.v3` (MIT and Apache-2.0, tests only), `github.com/go-json-experiment/json` (BSD-3-Clause). Chromium (the image): BSD-3-Clause and the licences of its third-party components, as shipped by chromedp's `headless-shell` build (ADR-0001 D10).
