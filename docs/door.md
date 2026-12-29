# Scoped keys for one production site

[Page's site rules](mvp.md#누가-볼-수-있는가) apply to browsers and scripts.
A browser continues to sign in through its OpenID Connect issuer. A script
presents a scoped Roster key to the reverse proxy. Roster Door authenticates
the key and signs a short-lived assertion for the request. Page verifies that
assertion independently and then applies the site's rules.

This integration is off by default. It requires a trusted proxy, a Door
service configured to issue assertions, and [Page configuration](../examples/door.yaml)
for each site taking them. Leave the browser issuer and its audience intact.

## Configure both ends

In the example a script requests `https://app.example.com/`. Door must
authorize the key for that host, HTTP method and service in the intended
tenant before signing. Configure the issuer, audience and tenant below to
match the values sent by Door. The JWKS address is a fixed, trusted location
of Door's public keys.

```yaml
access:
  issuers:
    - name: staff
      issuer: https://sso.example.com
      audience: browser
      on: [base]
      allow:
        - group: engineering
  door:
    issuer: https://door.example.com
    jwks: https://door.example.com/.well-known/jwks.json
    sites:
      - site: app
        host: app.example.com
        audience: page-app
        tenant_id: 12345678-1234-4234-b234-123456789abc
        policy_issuer: staff
```

Each binding names exactly one protected site, its production hostname under
`base_domain`, one tenant and one audience. The deployment chooses the
binding. A site's own manifest cannot enable Door. Previews and the separate
`hosts` listener never take Door assertions. Public production sites keep
their public behavior and cannot be listed here.

`policy_issuer` explicitly authorizes Door to supply facts for the named
issuer's rules on this site, including the common allow when inherited.
It must name an existing issuer restricted to `on: [base]`. Omitting `on`
would enable both listeners. Keep any guest issuer on its separate listener.
Choose a distinct issuer and dedicated signing keys for Door. Page never
uses the browser's discovery document to check a Door assertion.

For this example, ask Door for groups visible to the intended client.
Someone in `engineering` can see `app` if it inherits the common allow.
A site with `inherit: false` must grant access through its own rules.
Group names and provider accounts must match the values the site expects.
Select the same client for group visibility as the browser where parity is
required. Compare the verified email Door selects with the address the
browser supplies before enabling an email rule. Those policies may select
different addresses. A holder UUID cannot satisfy an account rule such as
`github:123`.

## Proxy contract

- Forward a single raw compact JWS in `X-Door-Assertion` only to the
  intended Page upstream. Replace any client-supplied value, including
  removing it when authentication supplies none. Preserve the request host
  and method. Keep the auth endpoint and Page upstream private.
- For a scoped key, strip the original authorization credential and all
  browser token headers before contacting Page. For a browser, forward the
  existing ID token and remove the Door header. Page refuses a duplicate
  assertion or a mixture with `Authorization` or any configured ID token
  header. No failed assertion falls back to a browser sign-in.
- Keep credentials, assertions and personal fields out of logs, error
  details, response headers and browser redirects. Never copy a successful
  forward-auth response into a client response.
- Preserve Page's response. A missing or invalid credential yields `401`
  on a protected site. An authenticated person with no matching site rule
  gets `403`. A key set that cannot be obtained or validated yields `503`
  when verification needs it. Keep the site's own denial visible to the
  script.

## What Page verifies

The wire format is specific to Door. Page accepts at most 8 KiB of compact
JWS with exactly the following protected fields and payload. Duplicate
JSON names, unknown fields and malformed optional claims are errors.

| Field | Required value |
| --- | --- |
| `alg`, `typ`, `kid` | `ES256`, `door-assertion+jwt` and the unpadded base64url SHA-256 JWK thumbprint |
| `iss` | The exact Door issuer URL |
| `aud` | One configured string, 1–255 printable ASCII bytes excluding spaces, commas and `*` |
| `sub`, `tenant_id` | Nonzero lowercase UUIDs for the holder and configured tenant |
| `host` | The actual production DNS name in lowercase, without port or trailing dot |
| `method` | The request's exact `GET` or `HEAD` |
| `iat`, `exp` | Integer Unix seconds, lifetime 1–30 seconds, issuance at most 5 seconds in the future, no grace at expiry |
| `email`, `email_verified` | Optional pair consisting of one address and the boolean `true` |
| `groups` | Optional list of group aliases |
| `identities` | Optional list of provider accounts expressed as `provider:subject` |

An omitted or empty list satisfies no rule of that kind. A service depending
on current group membership must require a successful lookup at Door.
An issuer must bound the assertion by the source credential's expiry and
stop issuing when access ends. Page checks offline. A revocation cannot
recall an assertion already issued before its expiry. The short lifetime
limits this window. Page retains public keys only and repeats all signature,
time, request and site checks on each request.

## Key rotation and rollout

Both URLs require HTTPS with the system trust store. HTTP loopback is
available for local tests. Page follows no JWKS redirect and accepts at
most 64 KiB containing 1–16 distinct public keys. Each entry contains
`kty: EC`, `crv: P-256`, `alg: ES256`, `use: sig`, `kid`, `x` and `y`.
The key ID must match the public JWK thumbprint.

Page fetches the JWKS on demand, shares simultaneous reads and retries
at most every 5 seconds for unknown key IDs. Cached keys expire after
30 seconds. Publish the new public key alongside the current one before
switching signers. Allow a full cache interval for propagation. Retain the
old public key until every assertion signed with it has expired, allowing
for clock differences. Removal from the JWKS takes effect when Page
refreshes its keys.

Test an allowed and a denied account with both a browser and a scoped key.
Confirm that switching the site, listener or method fails, and that removing
a service grant stops issuance. For rollback, stop forwarding assertions on
the route and remove the site's binding. Remove `access.door` entirely when
its last site is removed.
