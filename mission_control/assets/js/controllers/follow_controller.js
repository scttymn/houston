import { Controller } from "@hotwired/stimulus"

export default class extends Controller {
  static targets = [ "log", "toggle" ]

  connect() {
    this.observer = new MutationObserver(() => this.stick())
    this.observer.observe(this.logTarget, { childList: true, characterData: true, subtree: true })
    this.stick()
  }

  disconnect() {
    this.observer.disconnect()
  }

  toggle() {
    this.stick()
  }

  scrolled() {
    const log = this.logTarget
    this.toggleTarget.checked = log.scrollHeight - log.scrollTop - log.clientHeight < 24
  }

  stick() {
    if (this.toggleTarget.checked) this.logTarget.scrollTop = this.logTarget.scrollHeight
  }
}
