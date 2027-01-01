# Corncrake

A server that receives statutory returns over HTTP, checks them against the
scheme's rules and stores them. Payroll software, or
[corncrake-cli](https://github.com/CathalByrneGit/corncrake-cli), sends to it.

> Independent open-source project. Not affiliated with or endorsed by the CSO,
> Revenue or any government department, and none of them runs a Corncrake server.

The URL pattern and the idea of a run of submissions follow Revenue's PAYE
Modernisation API.

## Run it

```bash
APP_ENV=development go run .
```

- API documentation: <http://localhost:3000/api-docs>
- Health: <http://localhost:3000/corncrake/v1/health>

For production, build with a database driver and set the variables in
[`.env.example`](.env.example):

```bash
go build -tags postgres -o corncrake .    # or -tags sqlserver
```

The server will not start in production without a signing key, with a published
example secret, or with the memory store. Behind a load balancer, set
`TRUSTED_PROXIES`, or every request is refused as not being HTTPS.

## Endpoints

Under `/corncrake/v1`:

| Method | Path | |
|---|---|---|
| `POST` | `/{tenant}/submissions/{holding}/{period}/{run}/{id}` | Send a return |
| `GET` | `/{tenant}/submissions/{holding}/{period}/{run}/{id}` | Read it back |
| `GET` | `/{tenant}/submissions/{holding}/{period}/{run}/{id}/history` | The original and its amendments |
| `GET` | `/{tenant}/submissions/{holding}/{period}/{run}` | Summarise a run |
| `GET` | `/{tenant}/submissions/{holding}?period=` | List returns |
| `GET` | `/{tenant}/lookups/{name}` | Reference lists, such as `occupation-codes` |
| `GET` | `/{tenant}/lookups/periods` | Recent reporting periods |
| `POST` | `/tokens/revoke` | Cancel a token |

Periods are written `2026-Q1`, `2026-M03` or `2026`.

- **Retries are safe.** The same return with the same ID gives `200` and the first receipt.
- **Nothing is overwritten.** A different return with a used ID gives `409`.
- **Corrections** are `AMENDED` returns that name the submission they correct.
- **Outages** give `503`, never an empty list or "not found".

## Tenants

Tenants come from [corncrake-sdk](https://github.com/CathalByrneGit/corncrake-sdk):
`cso-ehecs`, `revenue-err` and `ie-gender-pay-gap`. The server runs the same rules
as the client because it runs the same code. To add one, register a
`tenant.Config` and import its package in `main.go`.

Every return is stored under its tenant, employer and ID together. No request can
reach another employer's returns, or another tenant's. Tenants that report totals
refuse individual rows.

## Tokens

JWTs signed with RS256 (`JWT_PUBLIC_KEY`) or HS256 (`JWT_SECRET`), issued by you:

```json
{ "holdingNumber": "EN0038909", "tenants": ["cso-ehecs"], "exp": 1798761600, "jti": "a-unique-id" }
```

`exp` and `tenants` are required. Any token can cancel itself. One with
`"role": "admin"` can cancel others by `jti`. Cancelled tokens are kept in the
database, so they stay cancelled after a restart and on every server.

## Moving from version 1

- URLs use one period, `2026-Q1`, instead of year and quarter.
- The tenant `ehecs` is now `cso-ehecs`.
- Request bodies are the SDK's `Submission`. EHECS bodies hold totals, not employees.
- Tokens need `tenants` and `exp`.
- Returns are kept in a new table, `returns`. An old `submissions` table is left
  alone and not read. It holds PPSNs, so decide whether you should still have it.

## Tests

```bash
go test ./...
TEST_DB_DRIVER=postgres TEST_DATABASE_URL=postgres://... go test -tags postgres ./internal/...
```

## Licence

MIT
