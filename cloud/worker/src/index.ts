// Rizzbase Mini Cloud API
//
// A thin gate in front of R2 and D1. Project files pass through as the same
// encrypted bytes the SDK wrote, so this Worker never sees plain data.

export interface Env {
  PROJECTS: R2Bucket;
  DB: D1Database;
  ENVIRONMENT: string;
  // Optional. When set, POST /auth/signup requires a Turnstile token in the
  // request body and verifies it with Cloudflare before creating the
  // account. When unset, sign up skips the check, so local development and
  // the current deploy keep working. Set it with: wrangler secret put
  // TURNSTILE_SECRET
  TURNSTILE_SECRET?: string;
}

interface AuthContext {
  userId: string;
  keyId: string;
}

type Handler = (
  request: Request,
  env: Env,
  params: Record<string, string>,
  auth: AuthContext | null
) => Promise<Response>;

interface Route {
  method: string;
  segments: string[];
  requiresAuth: boolean;
  handler: Handler;
}

// Version one applies the Free allowance from the SPEC to every account,
// because the schema carries no plan field yet. When plans land, these two
// numbers become a lookup instead of a constant.
const FREE_PROJECT_LIMIT = 3;
const FREE_STORAGE_LIMIT_BYTES = 100 * 1024 * 1024;

// Password hashing for account sign up and log in: PBKDF2 with HMAC SHA 256
// through WebCrypto, the same KDF and cost the Rizzbase engine uses for
// project files. The iteration count is a named constant so it can be
// lowered toward the plan floor of 100,000 if the Worker CPU budget on the
// free tier ever demands it. The count travels inside each stored string,
// so rows written at different costs all keep verifying.
// 100,000 is the ceiling of the production Workers runtime: WebCrypto
// there refuses PBKDF2 iteration counts above 100,000 outright
// (NotSupportedError), while local runtimes accept more. Stored hashes
// carry their own iteration count, so this can be raised for new hashes
// if the platform ceiling ever moves, and older hashes keep verifying.
const PASSWORD_PBKDF2_ITERATIONS = 100000;
const PASSWORD_SALT_BYTES = 16;
const PASSWORD_HASH_BYTES = 32;
const PASSWORD_MIN_LENGTH = 10;
const PASSWORD_MAX_LENGTH = 128;

// Browser pages on rizzbase.tech call this API cross origin, so the Worker
// answers CORS preflights and stamps CORS headers on every response. Only
// these origins are allowed: the production site and the local dev servers.
const ALLOWED_ORIGINS = [
  "https://rizzbase.tech",
  // The apex domain redirects every visitor to www, so real browsers
  // call the API from the www origin; both must be allowed or the
  // browser blocks the call before it reaches the Worker.
  "https://www.rizzbase.tech",
  "http://localhost:5173",
  "http://127.0.0.1:5173",
];
const CORS_ALLOW_METHODS = "GET, POST, PUT, DELETE, OPTIONS";
const CORS_ALLOW_HEADERS = "Content-Type, X-Api-Key, X-Expected-Version";
const CORS_EXPOSE_HEADERS = "X-Project-Version";

interface ProjectRow {
  id: string;
  user_id: string;
  name: string;
  r2_key: string;
  size_bytes: number;
  version: number;
  created_at: string;
  updated_at: string;
}

function json(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json" },
  });
}

function jsonError(status: number, code: string, message: string): Response {
  return json({ error: { code, message } }, status);
}

function projectJson(row: ProjectRow): Record<string, unknown> {
  return {
    id: row.id,
    name: row.name,
    sizeBytes: row.size_bytes,
    version: row.version,
    createdAt: row.created_at,
    updatedAt: row.updated_at,
  };
}

async function readJsonBody(
  request: Request
): Promise<Record<string, unknown> | null> {
  try {
    const body = (await request.json()) as unknown;
    if (typeof body !== "object" || body === null || Array.isArray(body)) {
      return null;
    }
    return body as Record<string, unknown>;
  } catch {
    return null;
  }
}

function cleanName(value: unknown, maxLength: number): string | null {
  if (typeof value !== "string") return null;
  const name = value.trim();
  if (name.length === 0 || name.length > maxLength) return null;
  return name;
}

async function loadProject(
  env: Env,
  userId: string,
  projectId: string
): Promise<ProjectRow | null> {
  const row = await env.DB.prepare(
    "SELECT id, user_id, name, r2_key, size_bytes, version, created_at, updated_at FROM projects WHERE id = ? AND user_id = ?"
  )
    .bind(projectId, userId)
    .first<ProjectRow>();
  return row ?? null;
}

// --- Auth -----------------------------------------------------------------
// The caller sends a plain API key. Only its SHA 256 hash is stored in D1,
// so a database leak never hands out a working key.

async function hashApiKey(rawKey: string): Promise<string> {
  const digest = await crypto.subtle.digest(
    "SHA-256",
    new TextEncoder().encode(rawKey)
  );
  return [...new Uint8Array(digest)]
    .map((byte) => byte.toString(16).padStart(2, "0"))
    .join("");
}

async function authenticate(
  request: Request,
  env: Env
): Promise<AuthContext | Response> {
  const rawKey = request.headers.get("X-Api-Key");
  if (!rawKey) {
    return jsonError(
      401,
      "MISSING_API_KEY",
      "Send your API key in the X-Api-Key header."
    );
  }

  const keyHash = await hashApiKey(rawKey);
  const row = await env.DB.prepare(
    "SELECT id, user_id FROM api_keys WHERE key_hash = ? AND revoked_at IS NULL"
  )
    .bind(keyHash)
    .first<{ id: string; user_id: string }>();

  if (!row) {
    return jsonError(401, "INVALID_API_KEY", "That API key is not active.");
  }

  await env.DB.prepare(
    "UPDATE api_keys SET last_used_at = datetime('now') WHERE id = ?"
  )
    .bind(row.id)
    .run();

  return { userId: row.user_id, keyId: row.id };
}

// --- Passwords ------------------------------------------------------------
// Sign up stores one self describing string in the existing
// users.password_hash column: pbkdf2-sha256$<iterations>$<salt hex>$<hash
// hex>. Because the iteration count travels with the row, the cost can be
// raised later and older rows still verify (and can be rehashed at the
// current cost on the next successful log in).

function bytesToHex(bytes: Uint8Array): string {
  return [...bytes].map((byte) => byte.toString(16).padStart(2, "0")).join("");
}

function hexToBytes(hex: string): Uint8Array | null {
  if (hex.length % 2 !== 0 || /[^0-9a-f]/i.test(hex)) return null;
  const bytes = new Uint8Array(hex.length / 2);
  for (let i = 0; i < bytes.length; i++) {
    bytes[i] = Number.parseInt(hex.slice(i * 2, i * 2 + 2), 16);
  }
  return bytes;
}

function constantTimeEqual(a: Uint8Array, b: Uint8Array): boolean {
  if (a.length !== b.length) return false;
  let diff = 0;
  for (let i = 0; i < a.length; i++) {
    diff |= a[i] ^ b[i];
  }
  return diff === 0;
}

async function derivePasswordBits(
  password: string,
  salt: Uint8Array,
  iterations: number
): Promise<Uint8Array> {
  const keyMaterial = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(password),
    "PBKDF2",
    false,
    ["deriveBits"]
  );
  const bits = await crypto.subtle.deriveBits(
    { name: "PBKDF2", hash: "SHA-256", salt, iterations },
    keyMaterial,
    PASSWORD_HASH_BYTES * 8
  );
  return new Uint8Array(bits);
}

async function hashPassword(password: string): Promise<string> {
  const salt = new Uint8Array(PASSWORD_SALT_BYTES);
  crypto.getRandomValues(salt);
  const hash = await derivePasswordBits(
    password,
    salt,
    PASSWORD_PBKDF2_ITERATIONS
  );
  return `pbkdf2-sha256$${PASSWORD_PBKDF2_ITERATIONS}$${bytesToHex(salt)}$${bytesToHex(hash)}`;
}

async function verifyPassword(
  password: string,
  stored: string
): Promise<boolean> {
  const parts = stored.split("$");
  if (parts.length !== 4 || parts[0] !== "pbkdf2-sha256") return false;
  const iterations = Number.parseInt(parts[1], 10);
  const salt = hexToBytes(parts[2]);
  const expected = hexToBytes(parts[3]);
  if (!Number.isInteger(iterations) || iterations <= 0 || !salt || !expected) {
    return false;
  }
  const actual = await derivePasswordBits(password, salt, iterations);
  return constantTimeEqual(actual, expected);
}

// Fixed dummy material so the unknown email path in log in pays the same
// PBKDF2 cost as a real verification, and response timing does not reveal
// which emails hold accounts.
const DUMMY_PASSWORD_HASH = `pbkdf2-sha256$${PASSWORD_PBKDF2_ITERATIONS}$${"00".repeat(
  PASSWORD_SALT_BYTES
)}$${"00".repeat(PASSWORD_HASH_BYTES)}`;

// --- Routes ---------------------------------------------------------------

async function health(): Promise<Response> {
  return json({
    ok: true,
    service: "rizzbase-cloud-api",
    time: new Date().toISOString(),
  });
}

async function createProject(
  request: Request,
  env: Env,
  _params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const body = await readJsonBody(request);
  const name = body ? cleanName(body.name, 120) : null;
  if (!name) {
    return jsonError(
      400,
      "VALIDATION_FAILED",
      "Send a project name of 1 to 120 characters."
    );
  }

  const countRow = await env.DB.prepare(
    "SELECT COUNT(*) AS n FROM projects WHERE user_id = ?"
  )
    .bind(userId)
    .first<{ n: number }>();
  if ((countRow?.n ?? 0) >= FREE_PROJECT_LIMIT) {
    return jsonError(
      403,
      "PROJECT_LIMIT_REACHED",
      "This account already holds the most projects its plan allows."
    );
  }

  const id = crypto.randomUUID();
  const fileName = `${id}.rizz`;
  const r2Key = `${userId}/${id}/${fileName}`;

  await env.DB.prepare(
    "INSERT INTO projects (id, user_id, name, r2_key) VALUES (?, ?, ?, ?)"
  )
    .bind(id, userId, name, r2Key)
    .run();

  const row = await loadProject(env, userId, id);
  return json({ project: projectJson(row!) }, 201);
}

async function listProjects(
  _request: Request,
  env: Env,
  _params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const result = await env.DB.prepare(
    "SELECT id, user_id, name, r2_key, size_bytes, version, created_at, updated_at FROM projects WHERE user_id = ? ORDER BY updated_at DESC"
  )
    .bind(userId)
    .all<ProjectRow>();
  return json({ projects: result.results.map(projectJson) });
}

async function downloadProjectFile(
  _request: Request,
  env: Env,
  params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const row = await loadProject(env, userId, params.id);
  if (!row) {
    return jsonError(404, "NOT_FOUND", "That project does not exist.");
  }
  if (row.size_bytes === 0) {
    return jsonError(
      404,
      "NOT_FOUND",
      "No file has been pushed for this project yet."
    );
  }

  const object = await env.PROJECTS.get(row.r2_key);
  if (!object) {
    return jsonError(
      404,
      "NOT_FOUND",
      "The project file is missing from storage."
    );
  }

  return new Response(object.body, {
    status: 200,
    headers: {
      "content-type": "application/octet-stream",
      "content-length": String(object.size),
      "X-Project-Version": String(row.version),
    },
  });
}

async function uploadProjectFile(
  request: Request,
  env: Env,
  params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const row = await loadProject(env, userId, params.id);
  if (!row) {
    return jsonError(404, "NOT_FOUND", "That project does not exist.");
  }

  const expectedHeader = request.headers.get("X-Expected-Version");
  const expected =
    expectedHeader === null ? NaN : Number.parseInt(expectedHeader, 10);
  if (!Number.isInteger(expected) || String(expected) !== expectedHeader?.trim()) {
    return jsonError(
      400,
      "VALIDATION_FAILED",
      "Send the version you started from in the X-Expected-Version header."
    );
  }
  if (expected !== row.version) {
    return jsonError(
      409,
      "VERSION_CONFLICT",
      "The project changed since you pulled it. Pull the fresh copy and push again."
    );
  }

  // Version one moves whole files, and the Free cap keeps them small, so the
  // bytes are read in one pass. Streaming lands when larger projects do.
  const bytes = await request.arrayBuffer();
  if (bytes.byteLength === 0) {
    return jsonError(
      400,
      "VALIDATION_FAILED",
      "The uploaded file is empty."
    );
  }

  const totalRow = await env.DB.prepare(
    "SELECT COALESCE(SUM(size_bytes), 0) AS total FROM projects WHERE user_id = ?"
  )
    .bind(userId)
    .first<{ total: number }>();
  const projectedTotal =
    (totalRow?.total ?? 0) - row.size_bytes + bytes.byteLength;
  if (projectedTotal > FREE_STORAGE_LIMIT_BYTES) {
    return jsonError(
      403,
      "STORAGE_LIMIT_REACHED",
      "This push would take the account past its storage allowance."
    );
  }

  // Claim the version bump first, guarded by the version just read. If a
  // second writer won the race, this update touches no row and nothing is
  // written to storage, so a stale copy can never overwrite fresh work.
  const claim = await env.DB.prepare(
    "UPDATE projects SET version = version + 1, updated_at = datetime('now') WHERE id = ? AND user_id = ? AND version = ?"
  )
    .bind(row.id, userId, row.version)
    .run();
  if ((claim.meta.changes ?? 0) === 0) {
    return jsonError(
      409,
      "VERSION_CONFLICT",
      "The project changed since you pulled it. Pull the fresh copy and push again."
    );
  }

  await env.PROJECTS.put(row.r2_key, bytes);
  await env.DB.prepare(
    "UPDATE projects SET size_bytes = ? WHERE id = ? AND user_id = ?"
  )
    .bind(bytes.byteLength, row.id, userId)
    .run();

  return json({
    project: {
      id: row.id,
      version: row.version + 1,
      sizeBytes: bytes.byteLength,
    },
  });
}

interface IssuedKey {
  id: string;
  name: string;
  apiKey: string;
  createdAt: string | undefined;
}

// Creates one API key row for the user and returns the plain key. The plain
// key exists only in this return value and in the response built from it;
// D1 stores only its SHA 256 hash. Shared by POST /keys, sign up and log in.
async function issueApiKey(
  env: Env,
  userId: string,
  name: string
): Promise<IssuedKey> {
  const rawBytes = new Uint8Array(32);
  crypto.getRandomValues(rawBytes);
  const plainKey = "rzb_" + bytesToHex(rawBytes);
  const keyHash = await hashApiKey(plainKey);
  const id = crypto.randomUUID();

  await env.DB.prepare(
    "INSERT INTO api_keys (id, user_id, key_hash, name) VALUES (?, ?, ?, ?)"
  )
    .bind(id, userId, keyHash, name)
    .run();

  const row = await env.DB.prepare(
    "SELECT created_at FROM api_keys WHERE id = ?"
  )
    .bind(id)
    .first<{ created_at: string }>();

  return { id, name, apiKey: plainKey, createdAt: row?.created_at };
}

async function createApiKey(
  request: Request,
  env: Env,
  _params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const body = await readJsonBody(request);
  let name = "Untitled key";
  if (body && body.name !== undefined) {
    const cleaned = cleanName(body.name, 80);
    if (!cleaned) {
      return jsonError(
        400,
        "VALIDATION_FAILED",
        "A key name must be 1 to 80 characters."
      );
    }
    name = cleaned;
  }

  const issued = await issueApiKey(env, userId, name);

  // The plain key is shown in this response only. It is never stored and can
  // never be shown again.
  return json({ key: issued }, 201);
}

async function listApiKeys(
  _request: Request,
  env: Env,
  _params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const result = await env.DB.prepare(
    "SELECT id, name, created_at, last_used_at, revoked_at FROM api_keys WHERE user_id = ? ORDER BY created_at DESC"
  )
    .bind(userId)
    .all<{
      id: string;
      name: string;
      created_at: string;
      last_used_at: string | null;
      revoked_at: string | null;
    }>();
  // Hash material is never returned; the plain key exists only at creation.
  return json({
    keys: result.results.map((row) => ({
      id: row.id,
      name: row.name,
      createdAt: row.created_at,
      lastUsedAt: row.last_used_at,
      revokedAt: row.revoked_at,
    })),
  });
}

async function getUsage(
  _request: Request,
  env: Env,
  _params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const countRow = await env.DB.prepare(
    "SELECT COUNT(*) AS n FROM projects WHERE user_id = ?"
  )
    .bind(userId)
    .first<{ n: number }>();
  const totalRow = await env.DB.prepare(
    "SELECT COALESCE(SUM(size_bytes), 0) AS total FROM projects WHERE user_id = ?"
  )
    .bind(userId)
    .first<{ total: number }>();
  // Same Free constants the create and upload routes enforce. When plans
  // land, this route reads the plan instead and callers do not change.
  return json({
    projectCount: countRow?.n ?? 0,
    projectLimit: FREE_PROJECT_LIMIT,
    storageBytes: totalRow?.total ?? 0,
    storageLimitBytes: FREE_STORAGE_LIMIT_BYTES,
  });
}

async function revokeApiKey(
  _request: Request,
  env: Env,
  params: Record<string, string>,
  auth: AuthContext | null
): Promise<Response> {
  const { userId } = auth!;
  const existing = await env.DB.prepare(
    "SELECT id FROM api_keys WHERE id = ? AND user_id = ?"
  )
    .bind(params.id, userId)
    .first<{ id: string }>();
  if (!existing) {
    return jsonError(404, "NOT_FOUND", "That API key does not exist.");
  }

  await env.DB.prepare(
    "UPDATE api_keys SET revoked_at = datetime('now') WHERE id = ? AND user_id = ? AND revoked_at IS NULL"
  )
    .bind(params.id, userId)
    .run();

  return json({ key: { id: params.id, revoked: true } });
}

// --- Account sign up and log in -------------------------------------------
// The Worker keeps no session machinery in version one. The dashboard is
// one more API client: sign up and log in each answer with a fresh API key,
// and every later call goes through the key auth above.

interface UserRow {
  id: string;
  email: string;
  password_hash: string;
  created_at: string;
}

function userJson(row: {
  id: string;
  email: string;
  created_at: string;
}): Record<string, unknown> {
  return { id: row.id, email: row.email, createdAt: row.created_at };
}

function cleanEmail(value: unknown): string | null {
  if (typeof value !== "string") return null;
  const email = value.trim().toLowerCase();
  if (email.length === 0 || email.length > 254) return null;
  // Plausible shape only: one @, no spaces, a dot in the domain part. Proof
  // of ownership arrives with email verification, which is out of version
  // one by decision.
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) return null;
  return email;
}

function cleanPassword(value: unknown): string | null {
  if (typeof value !== "string") return null;
  // Length only, no composition rules.
  if (value.length < PASSWORD_MIN_LENGTH || value.length > PASSWORD_MAX_LENGTH) {
    return null;
  }
  return value;
}

function isUniqueViolation(error: unknown): boolean {
  return error instanceof Error && /UNIQUE constraint failed/i.test(error.message);
}

async function verifyTurnstile(
  env: Env,
  token: unknown,
  request: Request
): Promise<boolean> {
  if (typeof token !== "string" || token.length === 0) return false;
  const form = new FormData();
  form.append("secret", env.TURNSTILE_SECRET!);
  form.append("response", token);
  const remoteIp = request.headers.get("CF-Connecting-IP");
  if (remoteIp) form.append("remoteip", remoteIp);
  try {
    const response = await fetch(
      "https://challenges.cloudflare.com/turnstile/v0/siteverify",
      { method: "POST", body: form }
    );
    if (!response.ok) return false;
    const result = (await response.json()) as { success?: boolean };
    return result.success === true;
  } catch {
    return false;
  }
}

async function signup(
  request: Request,
  env: Env,
  _params: Record<string, string>,
  _auth: AuthContext | null
): Promise<Response> {
  const body = await readJsonBody(request);
  const email = body ? cleanEmail(body.email) : null;
  const password = body ? cleanPassword(body.password) : null;
  if (!email || !password) {
    return jsonError(
      400,
      "VALIDATION_FAILED",
      "Send an email address and a password of 10 to 128 characters."
    );
  }

  // Turnstile gates sign up only when the secret is configured. Without it
  // the check is skipped, so local development and the current deploy keep
  // working; see the deploy steps in cloud/API.md.
  if (env.TURNSTILE_SECRET) {
    const passed = await verifyTurnstile(env, body?.turnstileToken, request);
    if (!passed) {
      return jsonError(
        400,
        "VALIDATION_FAILED",
        "The Turnstile check did not pass. Reload the form and try again."
      );
    }
  }

  const existing = await env.DB.prepare(
    "SELECT id FROM users WHERE email = ?"
  )
    .bind(email)
    .first<{ id: string }>();
  if (existing) {
    return jsonError(
      409,
      "EMAIL_ALREADY_REGISTERED",
      "An account with that email address already exists."
    );
  }

  const id = crypto.randomUUID();
  const passwordHash = await hashPassword(password);
  try {
    await env.DB.prepare(
      "INSERT INTO users (id, email, password_hash) VALUES (?, ?, ?)"
    )
      .bind(id, email, passwordHash)
      .run();
  } catch (error) {
    // The pre check above covers the friendly path; this catch covers the
    // race where two sign ups for one address land together. Uniqueness
    // rests on the UNIQUE constraint either way.
    if (isUniqueViolation(error)) {
      return jsonError(
        409,
        "EMAIL_ALREADY_REGISTERED",
        "An account with that email address already exists."
      );
    }
    throw error;
  }

  const row = await env.DB.prepare(
    "SELECT id, email, created_at FROM users WHERE id = ?"
  )
    .bind(id)
    .first<{ id: string; email: string; created_at: string }>();

  const key = await issueApiKey(env, id, "Default");
  return json({ user: userJson(row!), key }, 201);
}

async function login(
  request: Request,
  env: Env,
  _params: Record<string, string>,
  _auth: AuthContext | null
): Promise<Response> {
  const body = await readJsonBody(request);
  const email = body ? cleanEmail(body.email) : null;
  const password =
    body && typeof body.password === "string" ? body.password : null;
  // Every failure on this route answers the same way, so a response never
  // reveals whether the email holds an account.
  const invalid = () =>
    jsonError(
      401,
      "INVALID_CREDENTIALS",
      "That email and password do not match an account."
    );
  if (!email || password === null) {
    return invalid();
  }

  const row = await env.DB.prepare(
    "SELECT id, email, password_hash, created_at FROM users WHERE email = ?"
  )
    .bind(email)
    .first<UserRow>();

  if (!row) {
    // Pay the same PBKDF2 cost as a real verification, against fixed dummy
    // material, so timing stays flat.
    await verifyPassword(password, DUMMY_PASSWORD_HASH);
    return invalid();
  }
  const matches = await verifyPassword(password, row.password_hash);
  if (!matches) {
    return invalid();
  }

  // One live dashboard credential per account: earlier keys named Dashboard
  // stop working the moment a new log in succeeds. Keys with other names
  // (SDK keys, the Default key from sign up) are untouched.
  await env.DB.prepare(
    "UPDATE api_keys SET revoked_at = datetime('now') WHERE user_id = ? AND name = 'Dashboard' AND revoked_at IS NULL"
  )
    .bind(row.id)
    .run();

  const key = await issueApiKey(env, row.id, "Dashboard");
  return json({ user: userJson(row), key });
}

const routes: Route[] = [
  { method: "GET", segments: ["health"], requiresAuth: false, handler: health },
  { method: "POST", segments: ["projects"], requiresAuth: true, handler: createProject },
  { method: "GET", segments: ["projects"], requiresAuth: true, handler: listProjects },
  { method: "GET", segments: ["projects", ":id", "file"], requiresAuth: true, handler: downloadProjectFile },
  { method: "PUT", segments: ["projects", ":id", "file"], requiresAuth: true, handler: uploadProjectFile },
  { method: "POST", segments: ["keys"], requiresAuth: true, handler: createApiKey },
  { method: "GET", segments: ["keys"], requiresAuth: true, handler: listApiKeys },
  { method: "DELETE", segments: ["keys", ":id"], requiresAuth: true, handler: revokeApiKey },
  { method: "POST", segments: ["auth", "signup"], requiresAuth: false, handler: signup },
  { method: "POST", segments: ["auth", "login"], requiresAuth: false, handler: login },
  { method: "GET", segments: ["usage"], requiresAuth: true, handler: getUsage },
];

function matchSegments(
  pattern: string[],
  actual: string[]
): Record<string, string> | null {
  if (pattern.length !== actual.length) return null;
  const params: Record<string, string> = {};
  for (let i = 0; i < pattern.length; i++) {
    const part = pattern[i];
    if (part.startsWith(":")) {
      params[part.slice(1)] = decodeURIComponent(actual[i]);
    } else if (part !== actual[i]) {
      return null;
    }
  }
  return params;
}

// --- CORS -----------------------------------------------------------------
// Headers are stamped centrally here, after the handler runs, so every
// response carries them, errors included, and no route can forget. Requests
// from origins outside the allowlist get no CORS headers at all, which is
// what makes the browser block them.

function corsHeaders(request: Request): Record<string, string> {
  const origin = request.headers.get("Origin");
  if (!origin || !ALLOWED_ORIGINS.includes(origin)) return {};
  return {
    "Access-Control-Allow-Origin": origin,
    "Access-Control-Allow-Methods": CORS_ALLOW_METHODS,
    "Access-Control-Allow-Headers": CORS_ALLOW_HEADERS,
    "Access-Control-Expose-Headers": CORS_EXPOSE_HEADERS,
    Vary: "Origin",
  };
}

function withCors(
  response: Response,
  headers: Record<string, string>
): Response {
  if (Object.keys(headers).length === 0) return response;
  const stamped = new Response(response.body, response);
  for (const [name, value] of Object.entries(headers)) {
    stamped.headers.set(name, value);
  }
  return stamped;
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const cors = corsHeaders(request);

    // Preflight requests are answered before route matching and never reach
    // auth or a handler.
    if (request.method === "OPTIONS") {
      return withCors(new Response(null, { status: 204 }), cors);
    }

    const url = new URL(request.url);
    const segments = url.pathname.split("/").filter(Boolean);

    for (const route of routes) {
      if (route.method !== request.method) continue;
      const params = matchSegments(route.segments, segments);
      if (!params) continue;

      let auth: AuthContext | null = null;
      if (route.requiresAuth) {
        const result = await authenticate(request, env);
        if (result instanceof Response) return withCors(result, cors);
        auth = result;
      }
      return withCors(await route.handler(request, env, params, auth), cors);
    }

    return withCors(
      jsonError(404, "NOT_FOUND", "No route matches that path."),
      cors
    );
  },
};
