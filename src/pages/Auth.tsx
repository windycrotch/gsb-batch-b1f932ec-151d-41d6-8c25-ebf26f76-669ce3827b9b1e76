import { useEffect } from "react"
import type { PageProps } from "../types"

// The old #/auth placeholder is retired. Accounts live at #/login and
// #/signup now (see pages/Login.tsx and pages/Signup.tsx, reached by direct
// link only). This component only forwards anyone who lands on the old
// route; App no longer routes here.
export default function Auth(_props: PageProps) {
  useEffect(() => {
    window.location.hash = "/login"
  }, [])
  return null
}
