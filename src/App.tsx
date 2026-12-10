import { useEffect, useRef, useState } from "react"
import type { Page, Theme } from "./types"
import { docs as docEntries } from "./docs"
import Landing from "./pages/Landing"
import { Dashboard, Editor, Events, Lobby } from "./pages/Preview"
import Login from "./pages/Login"
import Signup from "./pages/Signup"
import Cloud from "./pages/Cloud"
import CloudKeys from "./pages/CloudKeys"
import GlassSite from "./pages/GlassSite"
import Studio from "./Studio"

export default function App() {
  if (import.meta.env.MODE === "studio") return <Studio />

  const getPage = (): Page => {
    const hash = window.location.hash.replace("#/", "")
    const root = hash.split("/")[0] as Page
    return [
      "home",
      "dashboard",
      "lobby",
      "editor",
      "events",
      "login",
      "signup",
      "cloud",
      "pricing",
      "docs",
      "studio",
      "privacy",
    ].includes(root)
      ? root
      : "home"
  }
  const getDocSlug = (): string => {
    const parts = window.location.hash.replace("#/", "").split("/")
    const slug = parts[1] ?? ""
    return docEntries.some((d) => d.slug === slug) ? slug : "overview"
  }
  const getCloudView = (): string => {
    const parts = window.location.hash.replace("#/", "").split("/")
    return parts[0] === "cloud" && parts[1] === "keys" ? "keys" : "main"
  }
  const [page, setPage] = useState<Page>(getPage)
  const [online, setOnline] = useState<boolean>(() => navigator.onLine)
  const [routeLoading, setRouteLoading] = useState(false)
  const routeTimer = useRef<number | undefined>(undefined)
  const lastHash = useRef(window.location.hash)
  const [, setDocSlug] = useState<string>(getDocSlug)
  const [cloudView, setCloudView] = useState<string>(getCloudView)
  const [theme, setTheme] = useState<Theme>(() => {
    const pref = localStorage.getItem("rizzbase-theme")
    if (pref === "light" || pref === "dark") return pref
    if (pref === "system")
      return window.matchMedia("(prefers-color-scheme: dark)").matches
        ? "dark"
        : "light"
    return (localStorage.getItem("rizz-theme") as Theme) || "light"
  })

  useEffect(() => {
    const sync = () => {
      if (window.location.hash !== lastHash.current) {
        lastHash.current = window.location.hash
        setRouteLoading(true)
        window.clearTimeout(routeTimer.current)
        routeTimer.current = window.setTimeout(
          () => setRouteLoading(false),
          320,
        )
      }
      setPage(getPage())
      setDocSlug(getDocSlug())
      setCloudView(getCloudView())
    }
    window.addEventListener("hashchange", sync)
    const goOnline = () => setOnline(true)
    const goOffline = () => setOnline(false)
    window.addEventListener("online", goOnline)
    window.addEventListener("offline", goOffline)
    return () => {
      window.removeEventListener("hashchange", sync)
      window.removeEventListener("online", goOnline)
      window.removeEventListener("offline", goOffline)
      window.clearTimeout(routeTimer.current)
    }
  }, [])

  useEffect(() => {
    document.documentElement.dataset.theme = theme
    localStorage.setItem("rizz-theme", theme)
  }, [theme])

  // Public pages run the glass theme system, which owns data-theme and
  // the rizzbase-theme preference while it is mounted.
  const isPublic = ["home", "studio", "docs", "pricing", "privacy"].includes(
    page,
  )
  useEffect(() => {
    if (!isPublic) {
      const pref = localStorage.getItem("rizzbase-theme")
      if (pref === "light" || pref === "dark") setTheme(pref)
      else if (pref === "system")
        setTheme(
          window.matchMedia("(prefers-color-scheme: dark)").matches
            ? "dark"
            : "light",
        )
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [isPublic])

  const go = (next: Page) => {
    window.location.hash = next === "docs" ? "/docs/overview" : `/${next}`
    setPage(next)
    if (next === "docs") setDocSlug("overview")
    if (next === "cloud") setCloudView("main")
    window.scrollTo({ top: 0, behavior: "smooth" })
  }
  const toggle = () => {
    const next = theme === "light" ? "dark" : "light"
    localStorage.setItem("rizzbase-theme", next)
    setTheme(next)
  }

  let content
  if (page === "dashboard")
    content = <Dashboard theme={theme} toggle={toggle} go={go} />
  else if (page === "lobby")
    content = <Lobby theme={theme} toggle={toggle} go={go} />
  else if (page === "editor")
    content = <Editor theme={theme} toggle={toggle} go={go} />
  else if (page === "events")
    content = <Events theme={theme} toggle={toggle} go={go} />
  else if (page === "login")
    content = <Login theme={theme} toggle={toggle} go={go} />
  else if (page === "signup")
    content = <Signup theme={theme} toggle={toggle} go={go} />
  else if (page === "cloud")
    content =
      cloudView === "keys" ? (
        <CloudKeys theme={theme} toggle={toggle} go={go} />
      ) : (
        <Cloud theme={theme} toggle={toggle} go={go} />
      )
  else if (isPublic) content = <GlassSite />
  else content = <Landing theme={theme} toggle={toggle} go={go} />

  return (
    <>
      {routeLoading && (
        <div className="route-skeleton" aria-hidden="true">
          <div className="route-skeleton-card">
            <div className="sk sk-title" />
            <div className="sk w95" />
            <div className="sk w85" />
            <div className="sk w60" />
          </div>
        </div>
      )}
      {!online && (
        <div className="offline-banner" role="status">
          <span>You are offline. Local .rizz files are unaffected.</span>
          <a href="/offline.html">Offline page</a>
        </div>
      )}
      {content}
    </>
  )
}
