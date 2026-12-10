import { randomBytes } from "node:crypto";
import { mkdir, readFile, rename, rm, writeFile } from "node:fs/promises";
import { dirname, resolve } from "node:path";
import { RizzbaseError } from "./errors.js";
import type { ErrorCode } from "./errors.js";
import type { CloudKey, CloudProject, RizzbaseCloudOptions } from "./types.js";

const DEFAULT_CLOUD_URL = "https://api.rizzbase.tech";
// Cloudflare refuses unsigned script signatures at the edge, so the SDK
// always introduces itself properly.
const USER_AGENT = "rizzbase-node/1.3.0";
const SERVER_CODES = new Set<string>([
  "MISSING_API_KEY",
  "INVALID_API_KEY",
  "NOT_FOUND",
  "VERSION_CONFLICT",
  "PROJECT_LIMIT_REACHED",
  "STORAGE_LIMIT_REACHED",
  "VALIDATION_FAILED",
]);

function invalid(message: string): never {
  throw new RizzbaseError(message, "INVALID_ARGUMENT");
}

interface RawCloudProject {
  id: string;
  name: string;
  sizeBytes: number;
  version: number;
  createdAt: string;
  updatedAt: string;
}

function toCloudProject(raw: RawCloudProject): CloudProject {
  return {
    id: raw.id,
    name: raw.name,
    sizeBytes: raw.sizeBytes,
    version: raw.version,
    createdAt: raw.createdAt,
    updatedAt: raw.updatedAt,
  };
}

/**
 * Client for the Mini Cloud API. One client acts for one account, using one
 * API key. Cloud mode moves the encrypted Project file between the local
 * machine and the cloud, nothing more: pull the file down, work on it with
 * the local engine exactly as before, then push it back. The server only
 * ever holds ciphertext, and every push carries the version the writer
 * started from, so a stale copy can never overwrite fresh work.
 */
export class RizzbaseCloud {
  readonly #apiKey: string;
  readonly #baseUrl: string;
  readonly #timeoutMs: number;

  constructor(options: RizzbaseCloudOptions = {}) {
    const apiKey = options.apiKey ?? process.env.RIZZBASE_CLOUD_API_KEY;
    if (!apiKey) {
      throw new RizzbaseError(
        "No cloud API key. Pass apiKey or set the RIZZBASE_CLOUD_API_KEY environment variable.",
        "MISSING_API_KEY",
      );
    }
    const baseUrl = options.baseUrl ?? process.env.RIZZBASE_CLOUD_URL ?? DEFAULT_CLOUD_URL;
    const timeoutMs = options.timeoutMs ?? 60_000;
    if (!Number.isSafeInteger(timeoutMs) || timeoutMs <= 0) invalid("timeoutMs must be a positive integer.");
    this.#apiKey = apiKey;
    // Strip trailing slashes with a scan rather than a regular expression:
    // the base URL is caller supplied, and a slash run pattern against a
    // long crafted string backtracks. The scan is linear and matches the
    // old behaviour exactly, including a value of only slashes.
    let baseUrlEnd = baseUrl.length;
    while (baseUrlEnd > 0 && baseUrl[baseUrlEnd - 1] === "/") baseUrlEnd -= 1;
    this.#baseUrl = baseUrl.slice(0, baseUrlEnd);
    this.#timeoutMs = timeoutMs;
  }

  async #request(method: string, path: string, init: { body?: BodyInit; headers?: Record<string, string> } = {}): Promise<Response> {
    let response: Response;
    try {
      response = await fetch(this.#baseUrl + path, {
        method,
        body: init.body,
        headers: { "X-Api-Key": this.#apiKey, "User-Agent": USER_AGENT, ...init.headers },
        signal: AbortSignal.timeout(this.#timeoutMs),
      });
    } catch (error) {
      const timedOut = error instanceof Error && error.name === "TimeoutError";
      throw new RizzbaseError(
        timedOut ? "The cloud did not answer in time." : "The cloud could not be reached.",
        "CLOUD_UNREACHABLE",
        { cause: error },
      );
    }
    if (!response.ok) throw await this.#toError(response);
    return response;
  }

  async #toError(response: Response): Promise<RizzbaseError> {
    let code: ErrorCode = "CLOUD_HTTP_ERROR";
    let message = `The cloud answered with status ${response.status}.`;
    try {
      const payload = (await response.json()) as { error?: { code?: string; message?: string } };
      if (payload.error?.code && SERVER_CODES.has(payload.error.code)) code = payload.error.code as ErrorCode;
      if (payload.error?.message) message = payload.error.message;
    } catch {
      // A non JSON error body keeps the generic code and message.
    }
    return new RizzbaseError(message, code, undefined, { status: response.status });
  }

  async #json<T>(method: string, path: string, init: { body?: BodyInit; headers?: Record<string, string> } = {}): Promise<T> {
    const response = await this.#request(method, path, init);
    return (await response.json()) as T;
  }

  async listProjects(): Promise<CloudProject[]> {
    const payload = await this.#json<{ projects: RawCloudProject[] }>("GET", "/projects");
    return payload.projects.map(toCloudProject);
  }

  async createProject(name: string): Promise<CloudProject> {
    if (typeof name !== "string" || !name.trim()) invalid("A project name must be a non empty string.");
    const payload = await this.#json<{ project: RawCloudProject }>("POST", "/projects", {
      body: JSON.stringify({ name }),
      headers: { "content-type": "application/json" },
    });
    return toCloudProject(payload.project);
  }

  /**
   * Download the encrypted project file to destination and return the
   * version pulled. The write lands through a temp file in the same folder,
   * so a failed pull never truncates a good local copy.
   */
  async pull(projectId: string, destination: string): Promise<number> {
    const response = await this.#request("GET", `/projects/${projectId}/file`);
    const versionHeader = response.headers.get("X-Project-Version");
    if (versionHeader === null) {
      throw new RizzbaseError("The cloud answered without a project version.", "CLOUD_HTTP_ERROR");
    }
    const bytes = Buffer.from(await response.arrayBuffer());
    const target = resolve(destination);
    await mkdir(dirname(target), { recursive: true });
    const temporary = `${target}.${randomBytes(6).toString("hex")}.part`;
    try {
      await writeFile(temporary, bytes);
      await rename(temporary, target);
    } catch (error) {
      await rm(temporary, { force: true }).catch(() => {});
      throw error;
    }
    return Number.parseInt(versionHeader, 10);
  }

  /**
   * Upload the encrypted project file from source. expectedVersion is the
   * version the work started from, normally the one pull returned. Returns
   * the new version. A stale start throws VERSION_CONFLICT and nothing is
   * written on the server.
   */
  async push(projectId: string, source: string, expectedVersion: number): Promise<number> {
    if (!Number.isSafeInteger(expectedVersion) || expectedVersion < 1) {
      invalid("expectedVersion must be the integer version the work started from.");
    }
    let bytes: Buffer;
    try {
      bytes = await readFile(resolve(source));
    } catch (error) {
      if (error instanceof Error && "code" in error && error.code === "ENOENT") {
        throw new RizzbaseError(`There is no file to push at ${source}.`, "FILE_NOT_FOUND", { cause: error });
      }
      throw error;
    }
    const payload = await this.#json<{ project: { version: number } }>("PUT", `/projects/${projectId}/file`, {
      body: new Uint8Array(bytes),
      headers: { "X-Expected-Version": String(expectedVersion) },
    });
    return payload.project.version;
  }

  async createKey(name?: string): Promise<CloudKey> {
    const payload = await this.#json<{ key: { id: string; name: string; apiKey: string; createdAt: string } }>(
      "POST",
      "/keys",
      {
        body: JSON.stringify(name === undefined ? {} : { name }),
        headers: { "content-type": "application/json" },
      },
    );
    return {
      id: payload.key.id,
      name: payload.key.name,
      createdAt: payload.key.createdAt,
      apiKey: payload.key.apiKey,
    };
  }

  async revokeKey(keyId: string): Promise<true> {
    await this.#json("DELETE", `/keys/${keyId}`);
    return true;
  }
}
