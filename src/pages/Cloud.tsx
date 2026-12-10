import { useCallback, useEffect, useRef, useState } from "react"
import type { ChangeEvent, FormEvent } from "react"
import type { PageProps } from "../types"
import { Icon, Logo, ThemeToggle } from "../components/ui"
import {
  CloudApiError,
  createProject,
  downloadFile,
  getStoredCloudEmail,
  getStoredCloudKey,
  getUsage,
  listProjects,
  logout,
  pushFile,
} from "../cloud-api"
import type { CloudProject, CloudUsage } from "../cloud-api"

export function formatBytes(bytes: number): string {
  if (bytes < 1024) return `${bytes} B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`
  return `${(bytes / (1024 * 1024)).toFixed(2)} MB`
}

export function formatApiDate(value: string | null): string {
  if (!value) return "Never"
  const iso = value.includes("T") ? value : `${value.replace(" ", "T")}Z`
  const date = new Date(iso)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString()
}

function errorText(err: unknown, fallback: string): string {
  return err instanceof CloudApiError ? err.message : fallback
}

// Rizzbase Cloud dashboard (/#/cloud). Reached by direct link or right
// after log in and sign up; nothing on the public site links here. A
// browser with no stored key is sent to log in.
export default function Cloud({ theme, toggle, go }: PageProps) {
  const [usage, setUsage] = useState<CloudUsage | null>(null)
  const [projects, setProjects] = useState<CloudProject[]>([])
  const [loading, setLoading] = useState(true)
  const [loadError, setLoadError] = useState("")
  const [actionError, setActionError] = useState("")
  const [notice, setNotice] = useState("")
  const [newName, setNewName] = useState("")
  const [creating, setCreating] = useState(false)
  const [busyId, setBusyId] = useState("")
  const fileInputRef = useRef<HTMLInputElement>(null)
  const pushTargetRef = useRef<CloudProject | null>(null)

  const load = useCallback(async () => {
    try {
      const [usageResult, projectResult] = await Promise.all([
        getUsage(),
        listProjects(),
      ])
      setUsage(usageResult)
      setProjects(projectResult)
      setLoadError("")
    } catch (err) {
      setLoadError(errorText(err, "The dashboard could not load. Try again."))
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    if (!getStoredCloudKey()) {
      window.location.hash = "/login"
      return
    }
    void load()
  }, [load])

  const handleCreate = async (event: FormEvent) => {
    event.preventDefault()
    const name = newName.trim()
    if (!name || creating) return
    setActionError("")
    setNotice("")
    setCreating(true)
    try {
      await createProject(name)
      setNewName("")
      setNotice(`Project “${name}” created. Push its .rizz file to sync it.`)
      await load()
    } catch (err) {
      setActionError(errorText(err, "The project could not be created."))
    } finally {
      setCreating(false)
    }
  }

  const handleDownload = async (project: CloudProject) => {
    setActionError("")
    setNotice("")
    setBusyId(project.id)
    try {
      const { blob, version } = await downloadFile(project.id)
      const url = URL.createObjectURL(blob)
      const anchor = document.createElement("a")
      const safeName = project.name.replace(/[^\w.-]+/g, "_") || "project"
      anchor.href = url
      anchor.download = safeName.endsWith(".rizz") ? safeName : `${safeName}.rizz`
      document.body.appendChild(anchor)
      anchor.click()
      anchor.remove()
      URL.revokeObjectURL(url)
      setNotice(
        version === null
          ? `Downloaded “${project.name}”.`
          : `Downloaded “${project.name}” at version ${version}.`,
      )
    } catch (err) {
      setActionError(errorText(err, "The file could not be downloaded."))
    } finally {
      setBusyId("")
    }
  }

  const startPush = (project: CloudProject) => {
    pushTargetRef.current = project
    fileInputRef.current?.click()
  }

  const handlePushFile = async (event: ChangeEvent<HTMLInputElement>) => {
    const file = event.target.files?.[0]
    const project = pushTargetRef.current
    event.target.value = ""
    if (!file || !project) return
    setActionError("")
    setNotice("")
    setBusyId(project.id)
    try {
      const result = await pushFile(project.id, file, project.version)
      setNotice(
        `Pushed “${project.name}”: now at version ${result.version}, ${formatBytes(result.sizeBytes)}.`,
      )
      await load()
    } catch (err) {
      setActionError(errorText(err, "The push failed."))
    } finally {
      setBusyId("")
    }
  }

  const handleLogout = async () => {
    await logout()
  }

  if (!getStoredCloudKey()) return null

  const projectPct = usage
    ? Math.min(100, (usage.projectCount / Math.max(1, usage.projectLimit)) * 100)
    : 0
  const storagePct = usage
    ? Math.min(100, (usage.storageBytes / Math.max(1, usage.storageLimitBytes)) * 100)
    : 0

  return (
    <main className="cloud-page">
      <header className="cloud-topbar">
        <Logo onClick={() => go("home")} onDark={theme === "dark"} />
        <div className="cloud-topbar-actions">
          <span className="cloud-email">{getStoredCloudEmail() ?? ""}</span>
          <button
            className="cloud-nav-btn"
            type="button"
            onClick={() => {
              window.location.hash = "/cloud/keys"
            }}
          >
            API KEYS
          </button>
          <button className="cloud-nav-btn" type="button" onClick={handleLogout}>
            LOG OUT
          </button>
          <ThemeToggle theme={theme} toggle={toggle} />
        </div>
      </header>

      <div className="cloud-wrap">
        <div className="cloud-heading">
          <span className="cloud-kicker">RIZZBASE CLOUD</span>
          <h1>
            YOUR <span>PROJECTS.</span>
          </h1>
          <p>Encrypted .rizz files, synced through the mini cloud. The server only ever stores ciphertext.</p>
        </div>

        {usage ? (
          <section className="cloud-usage" aria-label="Free tier usage">
            <div className="cloud-meter">
              <div className="cloud-meter-head">
                <span>PROJECTS</span>
                <b>
                  {usage.projectCount} of {usage.projectLimit}
                </b>
              </div>
              <div className="cloud-meter-track">
                <i style={{ width: `${projectPct}%` }} />
              </div>
            </div>
            <div className="cloud-meter">
              <div className="cloud-meter-head">
                <span>STORAGE</span>
                <b>
                  {formatBytes(usage.storageBytes)} of {formatBytes(usage.storageLimitBytes)}
                </b>
              </div>
              <div className="cloud-meter-track">
                <i style={{ width: `${storagePct}%` }} />
              </div>
            </div>
          </section>
        ) : null}

        <section className="cloud-panel">
          <div className="card-title">
            <span>NEW PROJECT</span>
            <b>FREE TIER</b>
          </div>
          <form className="cloud-create" onSubmit={handleCreate}>
            <input
              type="text"
              value={newName}
              onChange={(event) => setNewName(event.target.value)}
              placeholder="Project name"
              maxLength={120}
              aria-label="Project name"
            />
            <button className="btn" type="submit" disabled={creating}>
              <Icon name="plus" /> {creating ? "CREATING…" : "CREATE PROJECT"}
            </button>
          </form>
        </section>

        {loadError ? (
          <p className="cloud-error" role="alert">
            {loadError}
          </p>
        ) : null}
        {actionError ? (
          <p className="cloud-error" role="alert">
            {actionError}
          </p>
        ) : null}
        {notice ? (
          <p className="cloud-notice" role="status">
            {notice}
          </p>
        ) : null}

        <section className="cloud-panel">
          <div className="card-title">
            <span>PROJECTS</span>
            <b>{projects.length}</b>
          </div>
          {loading ? (
            <p className="cloud-empty">Loading your Projects…</p>
          ) : projects.length === 0 ? (
            <p className="cloud-empty">
              No Projects yet. Create one above, then push its .rizz file from Studio or an SDK.
            </p>
          ) : (
            <div className="cloud-projects">
              {projects.map((project) => (
                <article className="cloud-project" key={project.id}>
                  <div className="cloud-project-main">
                    <b>{project.name}</b>
                    <span>
                      {formatBytes(project.sizeBytes)} · version {project.version} · updated{" "}
                      {formatApiDate(project.updatedAt)}
                    </span>
                  </div>
                  <div className="cloud-project-actions">
                    <button
                      className="cloud-btn"
                      type="button"
                      disabled={busyId === project.id || project.sizeBytes === 0}
                      onClick={() => void handleDownload(project)}
                    >
                      DOWNLOAD
                    </button>
                    <button
                      className="cloud-btn accent"
                      type="button"
                      disabled={busyId === project.id}
                      onClick={() => startPush(project)}
                    >
                      PUSH FILE
                    </button>
                  </div>
                </article>
              ))}
            </div>
          )}
        </section>
        <input
          ref={fileInputRef}
          type="file"
          accept=".rizz"
          hidden
          onChange={(event) => void handlePushFile(event)}
        />
      </div>
    </main>
  )
}
