"use strict";

const assert = require("node:assert/strict");
const { after, before, test } = require("node:test");
const http = require("node:http");
const fs = require("node:fs");
const os = require("node:os");
const path = require("node:path");
const { RizzbaseCloud, RizzbaseError } = require("../dist/index.js");

const SEED_KEY = "rzb_seed_test_key";

// An in memory stand in for the Mini Cloud API, faithful to the contract in
// cloud/API.md: key auth, version guarded uploads, one time keys.
function createFakeCloud() {
  const state = {
    keys: new Map([["key-seed", { user: "user-1", plain: SEED_KEY, revoked: false }]]),
    projects: new Map(),
    files: new Map(),
    counter: 0,
    lastUserAgent: null,
  };
  const nextId = (prefix) => `${prefix}-${++state.counter}`;
  const projectJson = (project) => ({
    id: project.id,
    name: project.name,
    sizeBytes: (state.files.get(project.id) || Buffer.alloc(0)).length,
    version: project.version,
    createdAt: "2026-12-02 00:00:00",
    updatedAt: "2026-12-02 00:00:00",
  });

  const server = http.createServer((req, res) => {
    const send = (status, payload, headers = {}) => {
      const body = Buffer.isBuffer(payload) ? payload : Buffer.from(JSON.stringify(payload));
      res.writeHead(status, { "content-type": Buffer.isBuffer(payload) ? "application/octet-stream" : "application/json", ...headers });
      res.end(body);
    };
    const fail = (status, code, message) => send(status, { error: { code, message } });
    const auth = () => {
      const key = req.headers["x-api-key"];
      if (!key) { fail(401, "MISSING_API_KEY", "Send your API key in the X-Api-Key header."); return null; }
      for (const record of state.keys.values()) {
        if (record.plain === key && !record.revoked) return record.user;
      }
      fail(401, "INVALID_API_KEY", "That API key is not active.");
      return null;
    };
    const readBody = () => new Promise((resolveBody) => {
      const chunks = [];
      req.on("data", (chunk) => chunks.push(chunk));
      req.on("end", () => resolveBody(Buffer.concat(chunks)));
    });
    const ownedProject = (user, id) => {
      const project = state.projects.get(id);
      return project && project.user === user ? project : null;
    };

    (async () => {
      const parts = req.url.split("/").filter(Boolean);
      if (req.method === "GET" && req.url === "/projects") {
        state.lastUserAgent = req.headers["user-agent"];
        const user = auth(); if (!user) return;
        const mine = [...state.projects.values()].filter((p) => p.user === user);
        return send(200, { projects: mine.map(projectJson) });
      }
      if (req.method === "GET" && parts.length === 3 && parts[0] === "projects" && parts[2] === "file") {
        const user = auth(); if (!user) return;
        const project = ownedProject(user, parts[1]);
        if (!project || !state.files.has(project.id)) return fail(404, "NOT_FOUND", "That project does not exist.");
        return send(200, state.files.get(project.id), { "X-Project-Version": String(project.version) });
      }
      if (req.method === "POST" && req.url === "/projects") {
        const user = auth(); if (!user) return;
        const body = JSON.parse((await readBody()).toString() || "{}");
        const project = { id: nextId("project"), user, name: body.name, version: 1 };
        state.projects.set(project.id, project);
        return send(201, { project: projectJson(project) });
      }
      if (req.method === "PUT" && parts.length === 3 && parts[0] === "projects" && parts[2] === "file") {
        const user = auth(); if (!user) return;
        const project = ownedProject(user, parts[1]);
        if (!project) return fail(404, "NOT_FOUND", "That project does not exist.");
        const expected = req.headers["x-expected-version"];
        if (expected === undefined || !/^\d+$/.test(expected)) return fail(400, "VALIDATION_FAILED", "Send the version you started from.");
        if (Number(expected) !== project.version) return fail(409, "VERSION_CONFLICT", "The project changed since you pulled it.");
        state.files.set(project.id, await readBody());
        project.version += 1;
        return send(200, { project: { id: project.id, version: project.version, sizeBytes: state.files.get(project.id).length } });
      }
      if (req.method === "POST" && req.url === "/keys") {
        const user = auth(); if (!user) return;
        const body = JSON.parse((await readBody()).toString() || "{}");
        const plain = "rzb_" + nextId("plain");
        const keyId = nextId("key");
        state.keys.set(keyId, { user, plain, revoked: false });
        return send(201, { key: { id: keyId, name: body.name || "Untitled key", apiKey: plain, createdAt: "2026-12-02 00:00:00" } });
      }
      if (req.method === "DELETE" && parts.length === 2 && parts[0] === "keys") {
        const user = auth(); if (!user) return;
        const record = state.keys.get(parts[1]);
        if (!record || record.user !== user) return fail(404, "NOT_FOUND", "That API key does not exist.");
        record.revoked = true;
        return send(200, { key: { id: parts[1], revoked: true } });
      }
      return fail(404, "NOT_FOUND", "No route matches that path.");
    })().catch(() => { try { res.writeHead(500); res.end(); } catch {} });
  });
  return { server, state };
}

let server;
let state;
let baseUrl;
let client;
let directory;

before(async () => {
  ({ server, state } = createFakeCloud());
  await new Promise((resolveListen) => server.listen(0, "127.0.0.1", resolveListen));
  baseUrl = `http://127.0.0.1:${server.address().port}`;
  client = new RizzbaseCloud({ apiKey: SEED_KEY, baseUrl });
});

after(async () => {
  await new Promise((resolveClose) => server.close(resolveClose));
});

function tempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "rizzbase-cloud-test-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

async function expectCode(promise, code) {
  await assert.rejects(promise, (error) => {
    assert.ok(error instanceof RizzbaseError, `expected RizzbaseError, got ${error}`);
    assert.equal(error.code, code);
    return true;
  });
}

test("missing key is a clean error", () => {
  const saved = process.env.RIZZBASE_CLOUD_API_KEY;
  delete process.env.RIZZBASE_CLOUD_API_KEY;
  try {
    assert.throws(() => new RizzbaseCloud({ baseUrl }), (error) => error instanceof RizzbaseError && error.code === "MISSING_API_KEY");
  } finally {
    if (saved !== undefined) process.env.RIZZBASE_CLOUD_API_KEY = saved;
  }
});

test("key can come from the environment", async () => {
  const saved = process.env.RIZZBASE_CLOUD_API_KEY;
  process.env.RIZZBASE_CLOUD_API_KEY = SEED_KEY;
  try {
    const envClient = new RizzbaseCloud({ baseUrl });
    assert.ok(Array.isArray(await envClient.listProjects()));
  } finally {
    if (saved === undefined) delete process.env.RIZZBASE_CLOUD_API_KEY; else process.env.RIZZBASE_CLOUD_API_KEY = saved;
  }
});

test("client sends an sdk user agent", async () => {
  await client.listProjects();
  assert.ok(state.lastUserAgent.startsWith("rizzbase-node"));
});

test("wrong key maps to INVALID_API_KEY", async () => {
  const bad = new RizzbaseCloud({ apiKey: "rzb_nope", baseUrl });
  await expectCode(bad.listProjects(), "INVALID_API_KEY");
});

test("unreachable cloud maps to CLOUD_UNREACHABLE", async () => {
  const dead = new RizzbaseCloud({ apiKey: SEED_KEY, baseUrl: "http://127.0.0.1:1", timeoutMs: 2000 });
  await expectCode(dead.listProjects(), "CLOUD_UNREACHABLE");
});

test("create, list, push and pull round trip", async (t) => {
  const dir = tempDir(t);
  const local = path.join(dir, "notes.rizz");
  const project = await client.createProject("Field Notes");
  assert.equal(project.version, 1);
  assert.ok((await client.listProjects()).some((p) => p.id === project.id));

  await expectCode(client.pull(project.id, local), "NOT_FOUND");

  fs.writeFileSync(local, Buffer.from("encrypted-bytes-one"));
  assert.equal(await client.push(project.id, local, 1), 2);

  const pulled = path.join(dir, "pulled.rizz");
  assert.equal(await client.pull(project.id, pulled), 2);
  assert.equal(fs.readFileSync(pulled, "utf8"), "encrypted-bytes-one");
});

test("stale push conflicts and a fresh push wins", async (t) => {
  const dir = tempDir(t);
  const local = path.join(dir, "draft.rizz");
  const project = await client.createProject("Shared Draft");
  fs.writeFileSync(local, "draft-one");
  assert.equal(await client.push(project.id, local, 1), 2);

  fs.writeFileSync(local, "draft-two-from-a-stale-copy");
  await expectCode(client.push(project.id, local, 1), "VERSION_CONFLICT");

  assert.equal(await client.pull(project.id, local), 2);
  assert.equal(fs.readFileSync(local, "utf8"), "draft-one");
  fs.writeFileSync(local, "draft-two");
  assert.equal(await client.push(project.id, local, 2), 3);
});

test("push of a missing file is FILE_NOT_FOUND", async (t) => {
  const dir = tempDir(t);
  const project = await client.createProject("Ghost");
  await expectCode(client.push(project.id, path.join(dir, "nope.rizz"), 1), "FILE_NOT_FOUND");
});

test("key create and revoke", async () => {
  const created = await client.createKey("laptop");
  assert.ok(created.apiKey.startsWith("rzb_"));
  const other = new RizzbaseCloud({ apiKey: created.apiKey, baseUrl });
  assert.ok(Array.isArray(await other.listProjects()));
  assert.equal(await client.revokeKey(created.id), true);
  await expectCode(other.listProjects(), "INVALID_API_KEY");
});
