# Rizzbase Cloud

This folder holds the Rizzbase Mini Cloud: the hosted layer that lets a Rizzbase project live online as the same encrypted file it is on a local machine. The engine and the SDKs stay exactly as they are. The cloud adds storage, accounts, and guarded access, and nothing more. Cloudflare only ever sees ciphertext.

## Layout

1. `SPEC.md`. The version one scope lock: what is in, what is out, the rules, pricing, and positioning.
2. `API.md`. The API design: routes, auth, the version check, errors, and where data lives.
3. `schema.sql`. The D1 schema for accounts, API keys, and projects.
4. `worker/`. The TypeScript Worker that runs at `api.rizzbase.tech`. It is the only code in this folder that runs online.

## What Paul does himself

The account steps can only be done by Paul, in his own Cloudflare account:

1. Create the Cloudflare account and sign in.
2. Install the locked Worker tooling: run `npm ci` inside `worker/`. This installs the patched Wrangler v4 dependency.
3. Authenticate Wrangler:
   - In a local terminal, run `npx wrangler login` and approve it in the browser.
   - In GitHub Codespaces, use a Cloudflare API token instead. Wrangler's OAuth callback uses `localhost` inside the Codespace, which the browser cannot reach. Create a token scoped to this Cloudflare account with Workers Scripts Edit, D1 Edit, Workers R2 Storage Edit, and Account Settings Read. Add it as a GitHub Codespaces secret named `CLOUDFLARE_API_TOKEN`, restart the Codespace, and verify it with `npx wrangler whoami`. Do not put the token in `wrangler.toml` or commit it.
4. Create the R2 bucket: run `npx wrangler r2 bucket create rizzbase-projects`.
5. Create the D1 database: run `npx wrangler d1 create rizzbase-cloud`, then set `database_id` in `worker/wrangler.toml` to the id it prints. Replace the configured id if you create a new database.
6. Apply the schema: run `npx wrangler d1 execute rizzbase-cloud --remote --file=../schema.sql` from inside `worker/`.
7. Deploy: run `npm run deploy` inside `worker/`.
8. Attach the address: in the Cloudflare dashboard, open the Worker and add the custom domain `api.rizzbase.tech` so the API answers on the Rizzbase domain.

## Week two build order

1. Finish the Worker routes in the order the API design lists them: create project, list projects, download, upload with the version check, then key create and revoke. The health route and the auth middleware already work.
2. Build cloud mode in the Python SDK: pull a project file, open it with the local engine as normal, push it back with the version the pull returned.
