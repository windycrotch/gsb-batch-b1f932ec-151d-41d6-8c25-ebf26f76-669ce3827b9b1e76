// Rizzbase Mini Cloud API smoke test.
//
// Runs the sign up and log in round trip against a Worker base URL and
// checks the answers the dashboard depends on. Dependency free: plain node
// with the global fetch.
//
// Usage:
//   node smoke.mjs
//   SMOKE_BASE_URL=https://api.rizzbase.tech node smoke.mjs
//
// The base URL defaults to the wrangler dev address. Against the live API,
// note that the hand seeded test account keeps working through its existing
// keys, but its placeholder password hash means log in for that account
// fails by design. This script always creates its own fresh account, so it
// never touches that account.

const BASE = (process.env.SMOKE_BASE_URL ?? "http://127.0.0.1:8787").replace(
  /\/$/,
  ""
);

let failures = 0;

// Failure details are built only from safe fields: HTTP status codes,
// server error codes, key names and static labels. Response bodies, the
// test email, the test password and issued API keys never enter a detail
// string, so nothing this script prints can carry a credential. There is
// deliberately no masking helper: a value that must not be printed is
// kept out of the output path entirely instead of being rewritten on
// its way to the log.
function check(label, condition, detail = "") {
  if (condition) {
    console.log(`PASS  ${label}`);
  } else {
    failures += 1;
    console.log(`FAIL  ${label}${detail ? ` — ${detail}` : ""}`);
  }
}

// The one detail shape for a failed call: status plus the server error
// code, both safe to print.
function errDetail(result) {
  return `status ${result.status}, error code ${result.body?.error?.code ?? "none"}`;
}

async function call(method, path, { key, body, headers } = {}) {
  const response = await fetch(`${BASE}${path}`, {
    method,
    headers: {
      ...(body !== undefined ? { "content-type": "application/json" } : {}),
      ...(key ? { "X-Api-Key": key } : {}),
      ...(headers ?? {}),
    },
    body: body !== undefined ? JSON.stringify(body) : undefined,
  });
  const text = await response.text();
  let parsed = null;
  try {
    parsed = JSON.parse(text);
  } catch {
    // File routes and preflights answer without JSON; callers here do not.
  }
  return { status: response.status, headers: response.headers, body: parsed, text };
}

const email = `smoke-${Date.now()}@example.com`;
const password = "smoke-test-password-1";

// --- Sign up ---------------------------------------------------------------
// The sign up call runs one PBKDF2 hash at the production iteration count,
// so its wall clock time is the timing check for the KDF on this runtime.
const signupStart = performance.now();
const signup = await call("POST", "/auth/signup", {
  // The dummy token only passes when the Worker holds Cloudflare official
  // test secret, which always accepts. Against a real secret this sign up
  // is refused at the Turnstile check, by design.
  body: { email, password, turnstileToken: "XXXX.DUMMY.TOKEN.XXXX" },
});
const signupMs = performance.now() - signupStart;
console.log(
  `INFO  sign up (one PBKDF2 hash at production cost) took ${signupMs.toFixed(0)} ms`
);
check("sign up answers 201", signup.status === 201, `got ${signup.status}`);
check(
  "sign up returns the user",
  signup.body?.user?.email === email,
  errDetail(signup)
);
const defaultKey = signup.body?.key?.apiKey;
check(
  "sign up returns a first key named Default",
  signup.body?.key?.name === "Default" &&
    typeof defaultKey === "string" &&
    defaultKey.startsWith("rzb_"),
  `key name: ${signup.body?.key?.name}, key issued: ${typeof defaultKey === "string"}`
);

// --- The returned key works -------------------------------------------------
const projects = await call("GET", "/projects", { key: defaultKey });
check(
  "sign up key lists projects",
  projects.status === 200 && Array.isArray(projects.body?.projects),
  `got ${projects.status}`
);

const created = await call("POST", "/projects", {
  key: defaultKey,
  body: { name: "Smoke Project" },
});
check("key creates a project", created.status === 201, `got ${created.status}`);

// --- Duplicate sign up -------------------------------------------------------
const duplicate = await call("POST", "/auth/signup", {
  body: { email, password, turnstileToken: "XXXX.DUMMY.TOKEN.XXXX" },
});
check(
  "duplicate sign up answers 409 EMAIL_ALREADY_REGISTERED",
  duplicate.status === 409 &&
    duplicate.body?.error?.code === "EMAIL_ALREADY_REGISTERED",
  `got ${errDetail(duplicate)}`
);

// --- Bad input ----------------------------------------------------------------
const badSignup = await call("POST", "/auth/signup", {
  body: { email: "not-an-email", password: "short" },
});
check(
  "bad sign up input answers 400 VALIDATION_FAILED",
  badSignup.status === 400 && badSignup.body?.error?.code === "VALIDATION_FAILED",
  `got ${errDetail(badSignup)}`
);

// --- Log in rotates the Dashboard key -----------------------------------------
const login1 = await call("POST", "/auth/login", { body: { email, password } });
check("log in answers 200", login1.status === 200, `got ${login1.status}`);
const dashKey1 = login1.body?.key?.apiKey;
check(
  "log in returns a key named Dashboard",
  login1.body?.key?.name === "Dashboard" && typeof dashKey1 === "string",
  `key name: ${login1.body?.key?.name}, key issued: ${typeof dashKey1 === "string"}`
);

const login2 = await call("POST", "/auth/login", { body: { email, password } });
const dashKey2 = login2.body?.key?.apiKey;
check("second log in answers 200", login2.status === 200, `got ${login2.status}`);

const oldDash = await call("GET", "/projects", { key: dashKey1 });
check(
  "first Dashboard key is revoked by the second log in",
  oldDash.status === 401,
  `got ${oldDash.status}`
);
const newDash = await call("GET", "/projects", { key: dashKey2 });
check(
  "second Dashboard key works",
  newDash.status === 200,
  `got ${newDash.status}`
);
const defaultStill = await call("GET", "/projects", { key: defaultKey });
check(
  "Default key from sign up still works after log ins",
  defaultStill.status === 200,
  `got ${defaultStill.status}`
);

// --- Credential failures are indistinguishable ---------------------------------
const wrongPassword = await call("POST", "/auth/login", {
  body: { email, password: "wrong-password-1" },
});
const unknownEmail = await call("POST", "/auth/login", {
  body: { email: `nobody-${Date.now()}@example.com`, password },
});
check(
  "wrong password answers 401 INVALID_CREDENTIALS",
  wrongPassword.status === 401 &&
    wrongPassword.body?.error?.code === "INVALID_CREDENTIALS",
  `got ${errDetail(wrongPassword)}`
);
check(
  "unknown email answers the identical 401 body",
  unknownEmail.status === 401 &&
    JSON.stringify(unknownEmail.body) === JSON.stringify(wrongPassword.body),
  `got ${errDetail(unknownEmail)}`
);

// --- Key list carries no hash material ------------------------------------------
const keyList = await call("GET", "/keys", { key: dashKey2 });
const keyNames = (keyList.body?.keys ?? []).map((k) => k.name).sort();
check(
  "GET /keys lists Default and Dashboard keys",
  keyList.status === 200 &&
    keyNames.includes("Default") &&
    keyNames.includes("Dashboard"),
  `got ${keyList.status}, keys listed: ${keyNames.join(", ") || "none"}`
);
check(
  "GET /keys returns no hash or plain key material",
  keyList.status === 200 &&
    !keyList.text.includes("key_hash") &&
    !keyList.text.includes("keyHash") &&
    !keyList.text.includes("rzb_"),
  `got ${keyList.status}`
);

// --- Usage matches the projects ---------------------------------------------------
const usage = await call("GET", "/usage", { key: dashKey2 });
check(
  "GET /usage matches created projects and Free limits",
  usage.status === 200 &&
    usage.body?.projectCount === 1 &&
    usage.body?.projectLimit === 3 &&
    usage.body?.storageBytes === 0 &&
    usage.body?.storageLimitBytes === 100 * 1024 * 1024,
  `got ${usage.status}, projects ${usage.body?.projectCount ?? "unknown"}, storage bytes ${usage.body?.storageBytes ?? "unknown"}`
);

// --- CORS ----------------------------------------------------------------------------
const preflight = await fetch(`${BASE}/projects`, {
  method: "OPTIONS",
  headers: {
    Origin: "https://rizzbase.tech",
    "Access-Control-Request-Method": "GET",
    "Access-Control-Request-Headers": "X-Api-Key",
  },
});
check(
  "preflight from rizzbase.tech answers 204 with allow headers",
  preflight.status === 204 &&
    preflight.headers.get("access-control-allow-origin") ===
      "https://rizzbase.tech" &&
    (preflight.headers.get("access-control-allow-headers") ?? "").includes(
      "X-Api-Key"
    ),
  `got ${preflight.status}`
);

const healthCors = await call("GET", "/health", {
  headers: { Origin: "https://rizzbase.tech" },
});
check(
  "normal responses carry CORS headers for an allowed origin",
  healthCors.headers.get("access-control-allow-origin") ===
    "https://rizzbase.tech" &&
    healthCors.headers.get("access-control-expose-headers") ===
      "X-Project-Version",
  `allow-origin: ${healthCors.headers.get("access-control-allow-origin")}`
);

const healthBlocked = await call("GET", "/health", {
  headers: { Origin: "https://evil.example.com" },
});
check(
  "a disallowed origin gets no CORS headers",
  healthBlocked.headers.get("access-control-allow-origin") === null,
  `allow-origin: ${healthBlocked.headers.get("access-control-allow-origin")}`
);

console.log(
  failures === 0
    ? `\nAll smoke checks passed against ${BASE}.`
    : `\n${failures} smoke check(s) failed against ${BASE}.`
);
process.exit(failures === 0 ? 0 : 1);
