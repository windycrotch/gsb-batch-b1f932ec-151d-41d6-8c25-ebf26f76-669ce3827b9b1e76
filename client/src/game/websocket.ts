import type { GameEvent } from "./types"

export type EventHandler = (event: GameEvent) => void
export type SocketStatus = "connecting" | "connected" | "reconnecting" | "closed"

const INITIAL_BACKOFF_MS = 500
const MAX_BACKOFF_MS = 5000

export class GameSocket {
  private ws: WebSocket | null = null
  private handlers = new Map<string, EventHandler>()

  private host = ""
  private roomId = ""
  private playerId = ""
  private nickname = ""

  private manualClose = false
  private reconnectAttempt = 0
  private reconnectTimer: ReturnType<typeof setTimeout> | null = null
  private statusHandlers = new Set<(status: SocketStatus) => void>()

  connect(host: string, roomId: string, playerId: string, nickname: string) {
    this.host = host
    this.roomId = roomId
    this.playerId = playerId
    this.nickname = nickname
    this.manualClose = false
    this.reconnectAttempt = 0
    this.open()
  }

  onStatus(handler: (status: SocketStatus) => void) {
    this.statusHandlers.add(handler)
    return () => this.statusHandlers.delete(handler)
  }

  private setStatus(status: SocketStatus) {
    this.statusHandlers.forEach((h) => h(status))
  }

  private open() {
    if (!this.roomId || !this.playerId) return

    const url = `ws://${this.host}/ws?roomId=${this.roomId}&playerId=${this.playerId}&nickname=${encodeURIComponent(this.nickname)}`
    const ws = new WebSocket(url)
    this.ws = ws
    this.setStatus(this.reconnectAttempt > 0 ? "reconnecting" : "connecting")

    ws.onopen = () => {
      this.reconnectAttempt = 0
      this.setStatus("connected")
      console.log("WS connected")
    }

    ws.onmessage = (e) => {
      try {
        const event: GameEvent = JSON.parse(e.data)
        const handler = this.handlers.get(event.type)
        if (handler) handler(event)
      } catch (err) {
        console.error("WS parse error:", err)
      }
    }

    ws.onclose = () => {
      console.log("WS disconnected")
      this.ws = null
      if (this.manualClose) {
        this.setStatus("closed")
        return
      }
      this.scheduleReconnect()
    }

    ws.onerror = (err) => {
      console.error("WS error:", err)
      // The close event follows; scheduleReconnect runs there.
    }
  }

  private scheduleReconnect() {
    if (this.manualClose) return

    const delay = Math.min(
      MAX_BACKOFF_MS,
      INITIAL_BACKOFF_MS * Math.pow(2, this.reconnectAttempt),
    )
    this.reconnectAttempt += 1
    this.setStatus("reconnecting")
    console.log(`WS reconnecting in ${delay}ms (attempt ${this.reconnectAttempt})`)

    this.reconnectTimer = setTimeout(() => {
      this.reconnectTimer = null
      if (!this.manualClose) this.open()
    }, delay)
  }

  /** Explicitly close and stop reconnecting (e.g. leaving the room). */
  disconnect() {
    this.manualClose = true
    if (this.reconnectTimer) {
      clearTimeout(this.reconnectTimer)
      this.reconnectTimer = null
    }
    if (this.ws) {
      // Detach handlers so the close event cannot trigger a reconnect.
      this.ws.onclose = null
      this.ws.onerror = null
      this.ws.onmessage = null
      this.ws.onopen = null
      this.ws.close()
      this.ws = null
    }
    this.setStatus("closed")
  }

  sendMove(x: number, y: number) {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type: "move", x, y }))
    }
  }

  sendCollect(coinId: string) {
    if (this.ws?.readyState === WebSocket.OPEN) {
      this.ws.send(JSON.stringify({ type: "collect", coinId }))
    }
  }

  on(type: string, handler: EventHandler) {
    this.handlers.set(type, handler)
  }
}
