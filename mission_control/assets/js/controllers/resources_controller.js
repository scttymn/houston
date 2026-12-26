import { Controller } from "@hotwired/stimulus"
import { connectStreamSource, disconnectStreamSource } from "@hotwired/turbo"

const INITIAL_DELAY = 1000
const MAX_DELAY = 30000
const SESSION_ENDED = 1008
const STALE_AFTER = 75000

export default class extends Controller {
  static values = { url: String }

  connect() {
    this.stopped = false
    this.delay = INITIAL_DELAY
    this.socket = null
    this.lastActivity = 0
    this.timer = null
    this.listeners = new AbortController()
    const { signal } = this.listeners
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") this.reconnectNow()
    }, { signal })
    window.addEventListener("online", () => this.reconnectNow(), { signal })
    this.open()
  }

  disconnect() {
    this.stopped = true
    this.clearTimer()
    if (this.listeners) {
      this.listeners.abort()
      this.listeners = null
    }
    this.closeSocket()
  }

  open() {
    if (this.stopped || !this.urlValue) return
    if (this.socket && (this.socket.readyState === WebSocket.OPEN || this.socket.readyState === WebSocket.CONNECTING)) return
    this.clearTimer()
    const socket = new WebSocket(this.urlValue)
    this.socket = socket
    this.lastActivity = Date.now()
    connectStreamSource(socket)
    socket.addEventListener("open", () => {
      if (this.socket !== socket) return
      this.delay = INITIAL_DELAY
      this.lastActivity = Date.now()
    })
    socket.addEventListener("message", () => {
      if (this.socket === socket) this.lastActivity = Date.now()
    })
    socket.addEventListener("close", (event) => {
      disconnectStreamSource(socket)
      if (this.socket !== socket) return
      this.socket = null
      this.lastActivity = 0
      if (this.stopped || event.code === SESSION_ENDED) return
      this.schedule()
    })
  }

  reconnectNow() {
    if (this.stopped) return
    if (this.socket) {
      if (this.socket.readyState === WebSocket.CONNECTING) return
      if (this.socket.readyState === WebSocket.OPEN && Date.now() - this.lastActivity < STALE_AFTER) return
      this.closeSocket()
    }
    this.delay = INITIAL_DELAY
    this.clearTimer()
    this.open()
  }

  schedule() {
    if (this.stopped || this.timer) return
    const wait = this.delay
    this.delay = Math.min(this.delay * 2, MAX_DELAY)
    this.timer = setTimeout(() => {
      this.timer = null
      this.open()
    }, wait)
  }

  closeSocket() {
    if (!this.socket) return
    const socket = this.socket
    this.socket = null
    this.lastActivity = 0
    disconnectStreamSource(socket)
    socket.close()
  }

  clearTimer() {
    if (!this.timer) return
    clearTimeout(this.timer)
    this.timer = null
  }
}
