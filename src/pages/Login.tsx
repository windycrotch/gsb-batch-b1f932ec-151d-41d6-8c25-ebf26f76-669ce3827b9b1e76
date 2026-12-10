import { useState } from "react"
import type { FormEvent } from "react"
import type { PageProps } from "../types"
import { Icon, Logo, ThemeToggle } from "../components/ui"
import { CloudApiError, login, storeCloudSession } from "../cloud-api"

// Rizzbase Cloud log in. Reached by direct link only (/#/login): nothing on
// the public site links here. On success the returned Dashboard key is
// stored and the browser lands on the cloud dashboard.
export default function Login({ theme, toggle, go }: PageProps) {
  const [email, setEmail] = useState("")
  const [password, setPassword] = useState("")
  const [error, setError] = useState("")
  const [busy, setBusy] = useState(false)

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (busy) return
    setError("")
    setBusy(true)
    try {
      const result = await login(email, password)
      storeCloudSession(result.user.email, result.key.apiKey)
      window.location.hash = "/cloud"
    } catch (err) {
      setError(
        err instanceof CloudApiError
          ? err.message
          : "Log in failed. Check your connection and try again.",
      )
    } finally {
      setBusy(false)
    }
  }

  return (
    <main className="auth-page">
      <div className="auth-top">
        <Logo onClick={() => go("home")} onDark={theme === "dark"} />
        <ThemeToggle theme={theme} toggle={toggle} />
      </div>
      <div className="auth-scribble one">✦</div>
      <div className="auth-scribble two">↗</div>
      <section className="auth-card">
        <div className="auth-badge">RIZZBASE CLOUD</div>
        <h1>
          LOG IN TO
          <br />
          <span>YOUR CLOUD.</span>
        </h1>
        <p>Your encrypted Projects, synced through the mini cloud. The server only ever sees ciphertext.</p>
        <form onSubmit={submit}>
          <label>
            <span>EMAIL</span>
            <input
              type="email"
              autoComplete="email"
              required
              value={email}
              onChange={(event) => setEmail(event.target.value)}
              placeholder="you@example.com"
            />
          </label>
          <label>
            <span>PASSWORD</span>
            <input
              type="password"
              autoComplete="current-password"
              required
              value={password}
              onChange={(event) => setPassword(event.target.value)}
              placeholder="Your account password"
            />
          </label>
          {error ? (
            <p className="cloud-error" role="alert">
              {error}
            </p>
          ) : null}
          <button className="btn" type="submit" disabled={busy}>
            {busy ? "LOGGING IN…" : "LOG IN"} <Icon name="arrow" />
          </button>
        </form>
        <small>Log in issues a fresh Dashboard key for this browser and revokes the previous one.</small>
      </section>
      <div className="auth-quote">
        “local files. encrypted. cloud in sync.”
        <b>— Rizzbase Cloud</b>
      </div>
    </main>
  )
}
