import { Controller } from "@hotwired/stimulus"

export default class extends Controller {
  static TOP = 120

  connect() {
    this.links = [ ...this.element.querySelectorAll("a[href*='#']") ]
    this.sections = this.links.map((link) => document.getElementById(link.hash.slice(1))).filter(Boolean)
    if (this.sections.length === 0) return

    this.chosen = this.sections.some((section) => `#${section.id}` === location.hash) ? location.hash.slice(1) : null
    this.onScroll = () => this.update()
    this.release = () => { this.chosen = null }
    this.onMorph = () => this.update()
    document.addEventListener("turbo:morph", this.onMorph)
    window.addEventListener("scroll", this.onScroll, { passive: true })
    for (const event of [ "wheel", "touchmove", "keydown" ]) window.addEventListener(event, this.release, { passive: true })
    this.update()
  }

  disconnect() {
    document.removeEventListener("turbo:morph", this.onMorph)
    window.removeEventListener("scroll", this.onScroll)
    for (const event of [ "wheel", "touchmove", "keydown" ]) window.removeEventListener(event, this.release)
  }

  choose(event) {
    this.chosen = event.currentTarget.hash.slice(1)
    this.mark(this.chosen)
  }

  update() {
    if (this.chosen) return this.mark(this.chosen)

    const root = document.documentElement
    const atBottom = window.innerHeight + window.scrollY >= root.scrollHeight - 2
    const current = atBottom
      ? this.sections[this.sections.length - 1]
      : [ ...this.sections ].reverse().find((section) => section.getBoundingClientRect().top <= this.constructor.TOP) || this.sections[0]
    this.mark(current.id)
  }

  mark(id) {
    this.links.forEach((link) => link.classList.toggle("is-current", link.hash === `#${id}`))
    this.reveal(this.links.find((link) => link.hash === `#${id}`))
  }

  reveal(link) {
    const nav = this.element
    if (!link || nav.scrollWidth <= nav.clientWidth) return
    const left = link.offsetLeft - nav.offsetLeft
    if (left < nav.scrollLeft || left + link.offsetWidth > nav.scrollLeft + nav.clientWidth) {
      nav.scrollLeft = Math.max(0, left - 16)
    }
  }
}
