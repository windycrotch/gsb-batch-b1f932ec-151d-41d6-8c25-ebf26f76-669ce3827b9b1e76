// Typed client for the Rizzbase mini cloud API (api.rizzbase.tech).
// Shaped like src/studio-api.ts: one module, plain functions, typed results.
// The browser holds the account API key (never the password) in
// localStorage; sign up and log in each answer with a fresh key and every
// later call sends it in the X-Api-Key header, exactly like the SDKs.

export interface CloudUser {
  id: string
  email: string
  createdAt: string
}

export interface CloudProject {
  id: string
  name: string
  sizeBytes: number
  version: number
  createdAt: string
  updatedAt: string
}

export interface CloudKey {
  id: string
  name: string
  createdAt: string
  lastUsedAt: string | null
  revokedAt: string | null
}

export interface IssuedCloudKey {
  id: string
  name: string
  apiKey: string
  createdAt?: string
}

export interface CloudUsage {
  projectCount: number
  projectLimit: number
  storageBytes: number
  storageLimitBytes: number
}

export interface CloudAuthResult {
  user: CloudUser
  key: IssuedCloudKey
}

export class CloudApiError extends Error {
  code: string
  status: number

  constructor(code: string, message: string, status: number) {
    super(message)
    this.name = "CloudApiError"
    this.code = code
    this.status = status
  }
}

const DEFAULT_API_BASE = "https://api.rizzbase.tech"
const API_BASE_STORAGE = "rizzbase-cloud-api-base"
const KEY_STORAGE = "rizzbase-cloud-key"
const EMAIL_STORAGE = "rizzbase-cloud-email"

export function cloudApiBase(): string {
  const override = localStorage.getItem(API_BASE_STORAGE)
  return (override || DEFAULT_API_BASE).replace(/\/+$/, "")
}

export function getStoredCloudKey(): string | null {
  return localStorage.getItem(KEY_STORAGE)
}

export function getStoredCloudEmail(): string | null {
  return localStorage.getItem(EMAIL_STORAGE)
}

export function storeCloudSession(email: string, apiKey: string): void {
  localStorage.setItem(KEY_STORAGE, apiKey)
  localStorage.setItem(EMAIL_STORAGE, email)
}

export function clearCloudSession(): void {
  localStorage.removeItem(KEY_STORAGE)
  localStorage.removeItem(EMAIL_STORAGE)
}

function goToLogin(): void {
  if (window.location.hash !== "#/login") {
    window.location.hash = "/login"
  }
}

// Shared failure path: a 401 on an authed call means the stored key stopped
// working, so the session is cleared and the browser lands on log in.
function handleUnauthorized(auth: boolean): void {
  if (!auth) return
  clearCloudSession()
  goToLogin()
}

async function readError(response: Response): Promise<CloudApiError> {
  let code = "REQUEST_FAILED"
  let message = `The cloud API answered with status ${response.status}.`
  try {
    const body = (await response.json()) as {
      error?: { code?: string; message?: string }
    }
    if (body.error?.code) code = body.error.code
    if (body.error?.message) message = body.error.message
  } catch {
    // Non JSON error body: keep the generic message.
  }
  return new CloudApiError(code, message, response.status)
}

interface RequestOptions {
  method?: string
  body?: unknown
  auth?: boolean
  headers?: Record<string, string>
}

async function request<T>(path: string, options: RequestOptions = {}): Promise<T> {
  const auth = options.auth !== false
  const headers: Record<string, string> = { ...(options.headers ?? {}) }
  if (options.body !== undefined) headers["Content-Type"] = "application/json"
  if (auth) {
    const key = getStoredCloudKey()
    if (key) headers["X-Api-Key"] = key
  }
  const response = await fetch(`${cloudApiBase()}${path}`, {
    method: options.method ?? "GET",
    headers,
    body: options.body !== undefined ? JSON.stringify(options.body) : undefined,
  })
  if (!response.ok) {
    if (response.status === 401) handleUnauthorized(auth)
    throw await readError(response)
  }
  return (await response.json()) as T
}

export async function signup(
  email: string,
  password: string,
  turnstileToken?: string,
): Promise<CloudAuthResult> {
  const body: Record<string, unknown> = { email, password }
  if (turnstileToken) body.turnstileToken = turnstileToken
  return request<CloudAuthResult>("/auth/signup", {
    method: "POST",
    body,
    auth: false,
  })
}

export async function login(
  email: string,
  password: string,
): Promise<CloudAuthResult> {
  return request<CloudAuthResult>("/auth/login", {
    method: "POST",
    body: { email, password },
    auth: false,
  })
}

// Log out revokes the live Dashboard key on the server first (best effort:
// log in keeps exactly one live Dashboard key per account, so revoking the
// active Dashboard rows retires the credential this browser holds), then
// clears local storage and routes to log in.
export async function logout(): Promise<void> {
  try {
    const keys = await listKeys()
    for (const key of keys) {
      if (key.name === "Dashboard" && !key.revokedAt) {
        await revokeKey(key.id)
      }
    }
  } catch {
    // Best effort: a dead key or an offline API must not block log out.
  }
  clearCloudSession()
  goToLogin()
}

export async function listProjects(): Promise<CloudProject[]> {
  const body = await request<{ projects: CloudProject[] }>("/projects")
  return body.projects
}

export async function createProject(name: string): Promise<CloudProject> {
  const body = await request<{ project: CloudProject }>("/projects", {
    method: "POST",
    body: { name },
  })
  return body.project
}

export interface DownloadedProjectFile {
  blob: Blob
  version: number | null
}

export async function downloadFile(
  projectId: string,
): Promise<DownloadedProjectFile> {
  const key = getStoredCloudKey()
  const headers: Record<string, string> = {}
  if (key) headers["X-Api-Key"] = key
  const response = await fetch(
    `${cloudApiBase()}/projects/${encodeURIComponent(projectId)}/file`,
    { headers },
  )
  if (!response.ok) {
    if (response.status === 401) handleUnauthorized(true)
    throw await readError(response)
  }
  const versionHeader = response.headers.get("X-Project-Version")
  const version = versionHeader === null ? null : Number.parseInt(versionHeader, 10)
  return { blob: await response.blob(), version: Number.isNaN(version) ? null : version }
}

export interface PushResult {
  id: string
  version: number
  sizeBytes: number
}

export async function pushFile(
  projectId: string,
  file: Blob,
  expectedVersion: number,
): Promise<PushResult> {
  const key = getStoredCloudKey()
  const headers: Record<string, string> = {
    "X-Expected-Version": String(expectedVersion),
  }
  if (key) headers["X-Api-Key"] = key
  const response = await fetch(
    `${cloudApiBase()}/projects/${encodeURIComponent(projectId)}/file`,
    { method: "PUT", headers, body: file },
  )
  if (!response.ok) {
    if (response.status === 401) handleUnauthorized(true)
    throw await readError(response)
  }
  const body = (await response.json()) as { project: PushResult }
  return body.project
}

export async function listKeys(): Promise<CloudKey[]> {
  const body = await request<{ keys: CloudKey[] }>("/keys")
  return body.keys
}

export async function createKey(name: string): Promise<IssuedCloudKey> {
  const body = await request<{ key: IssuedCloudKey }>("/keys", {
    method: "POST",
    body: { name },
  })
  return body.key
}

export async function revokeKey(id: string): Promise<void> {
  await request<{ key: { id: string; revoked: boolean } }>(
    `/keys/${encodeURIComponent(id)}`,
    { method: "DELETE" },
  )
}

export async function getUsage(): Promise<CloudUsage> {
  return request<CloudUsage>("/usage")
}
