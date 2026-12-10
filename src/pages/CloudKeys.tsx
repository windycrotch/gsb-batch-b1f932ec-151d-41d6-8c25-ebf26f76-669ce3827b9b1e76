import { useCallback, useEffect, useState } from "react"
import type { FormEvent } from "react"
import type { PageProps } from "../types"
import { Icon, Logo, ThemeToggle } from "../components/ui"
import {
  CloudApiError,
  createKey,
  getStoredCloudEmail,
  getStoredCloudKey,
  listKeys,
  logout,
  revokeKey,
} from "../cloud-api"
import type { CloudKey, IssuedCloudKey } from "../cloud-api"
import { formatApiDate } from "./Cloud"

function errorText(err: unknown, fallback: string): string {
  return err instanceof CloudApiError ? err.message : fallback
}

// Rizzbase Cloud API keys (/#/cloud/keys). Reached from inside the cloud
// dashboard only; nothing on the public site links here.
export default function CloudKeys({ theme, toggle, go }: PageProps) {
  const [keys, setKeys] = useState<CloudKey[]>([])
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState("")
  const [notice, setNotice] = useState("")
  const [newName, setNewName] = useState("")
  const [creating, setCreating] = useState(false)
  const [createdKey, setCreatedKey] = useState<IssuedCloudKey | null>(null)
  const [copied, setCopied] = useState(false)
  const [confirmingId, setConfirmingId] = useState("")
  const [busyId, setBusyId] = useState("")

  const load = useCallback(async () => {
    try {
      setKeys(await listKeys())
      setError("")
    } catch (err) {
      setError(errorText(err, "The key list could not load. Try again."))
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
    setError("")
    setNotice("")
    setCreating(true)
    try {
      const issued = await createKey(name)
      setCreatedKey(issued)
      setCopied(false)
      setNewName("")
      await load()
    } catch (err) {
      setError(errorText(err, "The key could not be created."))
    } finally {
      setCreating(false)
    }
  }

  const handleCopy = async () => {
    if (!createdKey) return
    try {
      await navigator.clipboard.writeText(createdKey.apiKey)
      setCopied(true)
    } catch {
      setCopied(false)
    }
  }

  const handleRevoke = async (key: CloudKey) => {
    setError("")
    setNotice("")
    setBusyId(key.id)
    try {
      await revokeKey(key.id)
      setConfirmingId("")
      setNotice(`Key “${key.name}” revoked. It stops working at once.`)
      await load()
    } catch (err) {
      setError(errorText(err, "The key could not be revoked."))
    } finally {
      setBusyId("")
    }
  }

  if (!getStoredCloudKey()) return null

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
              window.location.hash = "/cloud"
            }}
          >
            PROJECTS
          </button>
          <button
            className="cloud-nav-btn"
            type="button"
            onClick={() => void logout()}
          >
            LOG OUT
          </button>
          <ThemeToggle theme={theme} toggle={toggle} />
        </div>
      </header>

      <div className="cloud-wrap">
        <div className="cloud-heading">
          <span className="cloud-kicker">RIZZBASE CLOUD</span>
          <h1>
            API <span>KEYS.</span>
          </h1>
          <p>Keys authenticate the SDKs and this dashboard. A plain key is shown once, at creation, and never again.</p>
        </div>

        <p className="cloud-warning" role="note">
          Warning: the key named <b>Dashboard</b> is the credential this browser is
          signed in with. Revoking it logs this browser out on its next call.
        </p>

        <section className="cloud-panel">
          <div className="card-title">
            <span>NEW KEY</span>
            <b>SHOWN ONCE</b>
          </div>
          <form className="cloud-create" onSubmit={handleCreate}>
            <input
              type="text"
              value={newName}
              onChange={(event) => setNewName(event.target.value)}
              placeholder="Key name, e.g. Laptop SDK"
              maxLength={80}
              aria-label="Key name"
            />
            <button className="btn" type="submit" disabled={creating}>
              <Icon name="plus" /> {creating ? "CREATING…" : "CREATE KEY"}
            </button>
          </form>
          {createdKey ? (
            <div className="cloud-key-box">
              <span>
                YOUR NEW KEY — COPY IT NOW, IT IS NEVER SHOWN AGAIN
              </span>
              <code>{createdKey.apiKey}</code>
              <button className="cloud-btn accent" type="button" onClick={handleCopy}>
                {copied ? "COPIED" : "COPY KEY"}
              </button>
            </div>
          ) : null}
        </section>

        {error ? (
          <p className="cloud-error" role="alert">
            {error}
          </p>
        ) : null}
        {notice ? (
          <p className="cloud-notice" role="status">
            {notice}
          </p>
        ) : null}

        <section className="cloud-panel">
          <div className="card-title">
            <span>YOUR KEYS</span>
            <b>{keys.length}</b>
          </div>
          {loading ? (
            <p className="cloud-empty">Loading your keys…</p>
          ) : keys.length === 0 ? (
            <p className="cloud-empty">No keys yet.</p>
          ) : (
            <div className="cloud-keys">
              {keys.map((key) => {
                const active = !key.revokedAt
                return (
                  <article className="cloud-key-row" key={key.id}>
                    <div className="cloud-project-main">
                      <b>{key.name}</b>
                      <span>
                        created {formatApiDate(key.createdAt)} · last used{" "}
                        {formatApiDate(key.lastUsedAt)}
                      </span>
                    </div>
                    <span className={`cloud-status${active ? "" : " revoked"}`}>
                      {active ? "ACTIVE" : "REVOKED"}
                    </span>
                    {active ? (
                      confirmingId === key.id ? (
                        <div className="cloud-project-actions">
                          <span className="cloud-confirm-text">Revoke this key?</span>
                          <button
                            className="cloud-btn danger"
                            type="button"
                            disabled={busyId === key.id}
                            onClick={() => void handleRevoke(key)}
                          >
                            CONFIRM REVOKE
                          </button>
                          <button
                            className="cloud-btn"
                            type="button"
                            onClick={() => setConfirmingId("")}
                          >
                            CANCEL
                          </button>
                        </div>
                      ) : (
                        <button
                          className="cloud-btn"
                          type="button"
                          onClick={() => setConfirmingId(key.id)}
                        >
                          REVOKE
                        </button>
                      )
                    ) : null}
                  </article>
                )
              })}
            </div>
          )}
        </section>
      </div>
    </main>
  )
}
