import { useEffect, useRef, useState } from "react"
import { createPortal } from "react-dom"
import { glassMarkup, glassScript } from "../glass-content"
import Peak from "../peak"
import "../peak.css"

export default function GlassSite() {
  const ref = useRef<HTMLDivElement>(null)
  const [mount, setMount] = useState<HTMLElement | null>(null)

  useEffect(() => {
    const cleanups: Array<() => void> = []
    const on = (
      target: Window | Document,
      type: string,
      handler: EventListener,
      options?: boolean | AddEventListenerOptions,
    ) => {
      target.addEventListener(type, handler, options)
      cleanups.push(() => target.removeEventListener(type, handler, options))
    }
    type On = (
      target: Window | Document,
      type: string,
      handler: EventListener,
      options?: boolean | AddEventListenerOptions,
    ) => void
    const run = new Function("__glassOn", glassScript) as (on: On) => void
    run(on)
    const why = ref.current?.querySelector("#why")
    if (why && why.parentElement) {
      const host = document.createElement("div")
      host.id = "peak-host"
      why.parentElement.insertBefore(host, why)
      setMount(host)
    }
    return () => cleanups.forEach((fn) => fn())
  }, [])

  return (
    <>
      <div
        ref={ref}
        className="glass-site"
        dangerouslySetInnerHTML={{ __html: glassMarkup }}
      />
      {mount && createPortal(<Peak />, mount)}
    </>
  )
}
