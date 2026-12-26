import { Controller } from "@hotwired/stimulus"
import { renderStreamMessage } from "@hotwired/turbo"

export default class extends Controller {
  static values = { url: String, every: Number }

  connect() {
    this.whenVisible = () => { if (document.visibilityState === "visible") this.read() }
    document.addEventListener("visibilitychange", this.whenVisible)
    this.timer = setInterval(this.whenVisible, this.everyValue)
    this.whenVisible()
  }

  disconnect() {
    clearInterval(this.timer)
    document.removeEventListener("visibilitychange", this.whenVisible)
  }

  async read() {
    if (this.reading) return
    this.reading = true
    try {
      const response = await fetch(this.urlValue, { headers: { Accept: "text/vnd.turbo-stream.html" }, cache: "no-store" })
      if (response.ok && !response.redirected) renderStreamMessage(await response.text())
    } catch {
    } finally {
      this.reading = false
    }
  }
}
