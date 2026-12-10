import { useEffect, useRef, useState } from "react"
import type { FormEvent } from "react"
import type { PageProps } from "../types"
import { Icon, Logo, ThemeToggle } from "../components/ui"
import { CloudApiError, signup, storeCloudSession } from "../cloud-api"

// Paul: paste the Cloudflare Turnstile site key here after creating the
// widget for rizzbase.tech in the Cloudflare dashboard. While this stays
// empty the form renders no widget and submits without a token, and the
// Worker skips verification until its TURNSTILE_SECRET is set. Once both
// sides are set, sign up is gated by Turnstile.
const TURNSTILE_SITE_KEY = "0x4AAAAAAGe1Q5qe0hkYZoNO"

declare global {
  interface Window {
    turnstile?: {
      render: (
        element: HTMLElement,
        options: {
          sitekey: string
          callback: (token: string) => void
          "expired-callback"?: () => void
        },
      ) => string
    }
  }
}

// Rizzbase Cloud sign up. Reached by direct link only (/#/signup): nothing
// on the public site links here. On success the returned Default key is
// stored and the browser lands on the cloud dashboard.
export default function Signup({ theme, toggle, go }: PageProps) {
  const [email, setEmail] = useState("")
  const [password, setPassword] = useState("")
  const [error, setError] = useState("")
  const [busy, setBusy] = useState(false)
  const [turnstileToken, setTurnstileToken] = useState("")
  const turnstileRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (!TURNSTILE_SITE_KEY || !turnstileRef.current) return
    const render = () => {
      if (window.turnstile && turnstileRef.current) {
        window.turnstile.render(turnstileRef.current, {
          sitekey: TURNSTILE_SITE_KEY,
          callback: (token: string) => setTurnstileToken(token),
          "expired-callback": () => setTurnstileToken(""),
        })
      }
    }
    if (window.turnstile) {
      render()
      return
    }
    const script = document.createElement("script")
    script.src = "https://challenges.cloudflare.com/turnstile/v0/api.js"
    script.async = true
    script.onload = render
    document.head.appendChild(script)
  }, [])

  const submit = async (event: FormEvent) => {
    event.preventDefault()
    if (busy) return
    setError("")
    if (TURNSTILE_SITE_KEY && !turnstileToken) {
      setError("Complete the verification check above and try again.")
      return
    }
    setBusy(true)
    try {
      const result = await signup(
        email,
        password,
        TURNSTILE_SITE_KEY ? turnstileToken : undefined,
      )
      storeCloudSession(result.user.email, result.key.apiKey)
      window.location.hash = "/cloud"
    } catch (err) {
      setError(
        err instanceof CloudApiError
          ? err.message
          : "Sign up failed. Check your connection and try again.",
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
          CREATE YOUR
          <br />
          <span>CLOUD ACCOUNT.</span>
        </h1>
        <p>Free tier: 3 Projects and 100 MB of encrypted storage. Your files stay encrypted end to end; the server only moves ciphertext.</p>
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
              autoComplete="new-password"
              required
              minLength={10}
              maxLength={128}
              value={password}
              onChange={(event) => setPassword(event.target.value)}
              placeholder="10 to 128 characters"
            />
          </label>
          {TURNSTILE_SITE_KEY ? (
            <div className="cloud-turnstile" ref={turnstileRef} />
          ) : null}
          {error ? (
            <p className="cloud-error" role="alert">
              {error}
            </p>
          ) : null}
          <button className="btn" type="submit" disabled={busy}>
            {busy ? "CREATING ACCOUNT…" : "SIGN UP"} <Icon name="arrow" />
          </button>
        </form>
        <small>Signing up creates your account and your first API key, named Default, in one step.</small>
      </section>
      <div className="auth-quote">
        “local files. encrypted. cloud in sync.”
        <b>— Rizzbase Cloud</b>
      </div>
    </main>
  )
}
