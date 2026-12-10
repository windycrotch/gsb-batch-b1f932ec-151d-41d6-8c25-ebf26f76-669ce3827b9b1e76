# Rizzbase Mini Cloud: API Design

Base host: `api.rizzbase.tech`. Every route is served over HTTPS.

## Shape

Requests and responses speak JSON, with one exception: the two file routes move the raw encrypted bytes of the project file itself. The Worker never opens the file. It checks who is asking, checks the version, and moves bytes between the caller and storage.

## Auth

Every route except the health check and the two account routes (sign up and log in) needs an API key. The caller sends the key in the `X-Api-Key` header. The Worker hashes the key with SHA 256 and looks the hash up in D1. The plain key is never stored. A key that is missing, unknown, or revoked gets a 401 response.

Accounts sign up and log in with an email and a password. The Worker keeps no sessions: sign up and log in each answer with a fresh API key, and every later call uses that key. Passwords are hashed with PBKDF2 (HMAC SHA 256, 100,000 iterations, the production Workers WebCrypto ceiling, 16 byte salt, 32 byte output) through WebCrypto and stored as one self describing string, `pbkdf2-sha256$<iterations>$<salt hex>$<hash hex>`, in the `users.password_hash` column. Passwords must be 10 to 128 characters; length is the only rule.

## CORS

Browser pages on `rizzbase.tech` call this API cross origin, so the Worker answers CORS preflights and stamps CORS headers on every response, errors included. Only three origins are allowed: `https://rizzbase.tech`, `http://localhost:5173`, and `http://127.0.0.1:5173`. Allowed methods are GET, POST, PUT, DELETE, and OPTIONS. Allowed request headers are `Content-Type`, `X-Api-Key`, and `X-Expected-Version`. The `X-Project-Version` response header is exposed, so the dashboard can read the version after a download. Requests from any other origin get no CORS headers, which is what makes the browser block them.

## Endpoints

1. `GET /health`. Health check. Public. Answers with the service name and the current time, so uptime checks and first contact tests have a real target.
2. `POST /projects`. Create a project. The body carries the project name. The server creates the project record and answers with the project id and version 1.
3. `GET /projects`. List the projects of the caller, with name, size, version, and update time for each.
4. `GET /projects/:id/file`. Download the encrypted project file. Answers with the file bytes and the current version in the `X-Project-Version` header.
5. `PUT /projects/:id/file`. Upload the encrypted project file. The caller sends the version it started from in the `X-Expected-Version` header. If that number matches the stored version, the file is stored and the version moves up by one. If it does not match, the push is refused with status 409 and the code `VERSION_CONFLICT`, and nothing is written.
6. `POST /keys`. Create an API key for the caller account. The plain key is shown once, in this response only. Only its hash is stored.
7. `DELETE /keys/:id`. Revoke an API key. The key stops working at once and can never be used again.
8. `POST /auth/signup`. Create an account. Public. The body carries `email` and `password`. The email is trimmed and lowercased before it is stored. On success the answer is 201 with the new user and the account's first API key, named `Default`, shown once: `{ user: { id, email, createdAt }, key: { id, name, apiKey, createdAt } }`. An address that already holds an account gets 409 with the code `EMAIL_ALREADY_REGISTERED`. Bad input gets 400 with `VALIDATION_FAILED`. When the `TURNSTILE_SECRET` secret is set on the Worker, the body must also carry a `turnstileToken` from the Turnstile widget on the sign up form, and the Worker verifies it with Cloudflare before creating anything; when the secret is not set, the check is skipped.
9. `POST /auth/login`. Log in. Public. The body carries `email` and `password`. On success the answer carries the user and a fresh API key named `Dashboard`, in the same shape as sign up. Every earlier key named `Dashboard` for that account is revoked in the same request, so one live dashboard credential exists per account; keys with other names are untouched. An unknown email and a wrong password get the identical answer: 401 with the code `INVALID_CREDENTIALS` and the same message, and the unknown email path runs a dummy PBKDF2 verification so timing does not reveal which emails hold accounts.
10. `GET /keys`. List the API keys of the caller: id, name, created at, last used at, and revoked at for each. Hash material is never returned, and a plain key is never shown again after creation.
11. `GET /usage`. Read the account usage against the Free allowance: `{ projectCount, projectLimit, storageBytes, storageLimitBytes }`. The limits come from the same constants the create and upload routes enforce (3 projects, 100 MB in version one).

## Errors

Every error answers with the same shape:

```json
{
  "error": {
    "code": "VERSION_CONFLICT",
    "message": "The project changed since you pulled it. Pull the fresh copy and push again."
  }
}
```

Codes in version one: `MISSING_API_KEY`, `INVALID_API_KEY`, `NOT_FOUND`, `VERSION_CONFLICT`, `PROJECT_LIMIT_REACHED`, `STORAGE_LIMIT_REACHED`, `VALIDATION_FAILED`, `NOT_IMPLEMENTED`, `EMAIL_ALREADY_REGISTERED` (409, sign up with an address that already holds an account), `INVALID_CREDENTIALS` (401, log in failed; the answer is the same for an unknown email and a wrong password).

## Where things live

1. The `users` table in D1 holds accounts: id, email, password hash, created at.
2. The `api_keys` table in D1 holds one row per key: id, user id, key hash, name, created at, last used at, revoked at. Auth reads this table on every call.
3. The `projects` table in D1 holds one row per project: id, user id, name, R2 key, size in bytes, version, created at, updated at. The list route reads this table. The version check reads and updates this table.
4. Project files live in R2 under one key pattern: `{userId}/{projectId}/{fileName}`, where fileName is the name of the encrypted project file. The matching value is stored on the project row as its R2 key, so the Worker never has to guess a path.

Route mapping in short: create and list read and write the `projects` table; download and upload read and write the `projects` table plus the R2 object; key create, list, and revoke read and write the `api_keys` table; sign up writes one `users` row and one `api_keys` row; log in reads the `users` row, revokes earlier `Dashboard` keys, and writes one `api_keys` row; usage reads the `projects` table; the health check touches nothing.

## Deploy steps for the account routes

Two protections around sign up and log in are configured at deploy time, not in code. Both are Paul steps, done once:

1. **Turnstile on sign up.** Create a Turnstile widget in the Cloudflare dashboard for the `rizzbase.tech` hostname. Put the site key in the sign up form on the site, and set the secret on the Worker with `wrangler secret put TURNSTILE_SECRET`. The Worker enforces the check only when the secret is set, so the deploy order is safe either way: set the secret after the form ships the widget, and sign up is gated from that moment.
2. **Rate limiting on the account routes.** In the Cloudflare dashboard for the `rizzbase.tech` zone, add a rate limiting rule matching the `api.rizzbase.tech` host with a path starting `/auth/`, with a low limit per IP (for example 10 requests per minute) and a block or managed challenge action. This needs no code and no redeploy.

A smoke script lives at `cloud/worker/smoke.mjs`. Run it against a local `wrangler dev` (default address `http://127.0.0.1:8787`) or against production by setting `SMOKE_BASE_URL`. It covers sign up, duplicate sign up, log in key rotation, indistinguishable credential failures, the key list, usage, and the CORS contract. Note: the hand seeded test account keeps working through its existing keys, but its placeholder password hash means log in for that account fails by design.
