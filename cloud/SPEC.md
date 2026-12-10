# Rizzbase Mini Cloud: Version One Spec

## The idea

Rizzbase keeps every Project as one encrypted file on the machine of the person who owns it, and the SDKs do all the data work right there. The Mini Cloud gives that same file a home online. A project can be pushed to the cloud, pulled down on another machine, and worked on exactly as before. Nothing about the file changes. It stays encrypted at every step, and the cloud only ever holds ciphertext it cannot open.

Launch date: 1 January 2027. Hosting: Cloudflare, on free tiers, so the running cost at launch scale is zero.

## In scope for version one

1. Accounts, with sign in by email and password.
2. API keys that a user can create and revoke, so SDKs and scripts can act for the account.
3. Project create and project list.
4. Pull: download the encrypted project file.
5. Push: upload the encrypted project file, guarded by a version check.
6. Cloud mode in the Python SDK first. The other SDKs follow once the shape is proven.

## Out of scope for version one

1. Queries running on the server. All data work stays in the local engine.
2. Several writers working on one project at the same time.
3. A large web dashboard. The web face stays small: sign in, projects, keys, usage.

## The rules

1. One active writer per project. A project is written from one place at a time.
2. Every push carries the version the writer started from. If the cloud copy has moved on, the push is refused with a conflict error, so a stale copy can never overwrite fresh work.
3. Transfers move the whole file. Version one suits small to medium projects, and smarter transfer comes later.

## Pricing

Local Rizzbase stays free forever. That never changes.

Cloud Free: 3 projects and 100 MB of storage.
Cloud Pro, at 5 dollars a month: 25 projects and 5 GB of storage.

Storage leads the pricing because storage is the first real cost as users grow. The free allowance stays small on purpose, and Pro carries the weight.

## Positioning

Your database, encrypted at every step, reachable from anywhere, and the server can never read your data.

The big clouds hold user data in plain form on their servers. Rizzbase Cloud holds only ciphertext. Local first stays the hero; the cloud is the convenience layer on top of it, never a replacement for it.
