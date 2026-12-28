import './globals.js'
import 'basecoat-css/basecoat.min'
import 'basecoat-css/toast.min'
import { Idiomorph } from 'idiomorph/dist/idiomorph.esm.js'
import './passkey.js'

const { htmx } = window
Object.assign(htmx.config, { allowEval: false, includeIndicatorStyles: false, selfRequestsOnly: true, historyEnabled: false })

const $ = (s, root = document) => root.querySelector(s)
const say = (category, title) => $('#toaster').toast?.({ category, title })

// ---- the page keeps itself current ----

// A refresh leaves alone what the owner is in the middle of: an open dialog,
// a form with changes, an opened section, a run's output.
htmx.defineExtension('morph', {
  isInlineSwap: (style) => style === 'morph',
  handleSwap: (style, target, fragment) => {
    if (style !== 'morph') return false
    return Idiomorph.morph(target, fragment.firstElementChild ?? fragment, {
      morphStyle: 'outerHTML',
      callbacks: {
        beforeNodeMorphed: (old) => !(old.matches?.('dialog[open], form[data-dirty], [data-keep]')),
        beforeAttributeUpdated: (name, el) => !(name === 'open' && el.matches('details')),
      },
    })
  },
})
document.body.setAttribute('hx-ext', 'morph')

const refresh = () => htmx.ajax('GET', location.pathname + location.search, { target: '#page', select: '#page', swap: 'morph' })

const updates = new EventSource('/app/stream')
let lost = false
updates.addEventListener('changed', refresh)
updates.addEventListener('ready', () => {
  $('#offline').hidden = true
  if (lost) refresh()
  lost = false
})
updates.addEventListener('error', () => {
  lost = true
  setTimeout(() => { $('#offline').hidden = !lost }, 3000)
})
addEventListener('pagehide', () => updates.close())
addEventListener('pageshow', (e) => { if (e.persisted) location.reload() })

const units = [[86400, 'day'], [3600, 'hour'], [60, 'minute']]
function ago(date) {
  const s = (Date.now() - date) / 1000
  if (s >= 30 * 86400) return new Intl.DateTimeFormat('en-GB', { dateStyle: 'medium' }).format(date)
  for (const [size, unit] of units) {
    const n = Math.floor(s / size)
    if (n >= 1) return `${n} ${unit}${n === 1 ? '' : 's'} ago`
  }
  return 'just now'
}
function clocks() {
  for (const t of document.querySelectorAll('time[data-ago]')) {
    const date = new Date(t.dateTime)
    t.textContent = ago(date)
    t.title = date.toLocaleString()
  }
}
clocks()
setInterval(clocks, 30000)
document.addEventListener('htmx:afterSettle', clocks)

// ---- dialogs and forms ----

document.addEventListener('click', (e) => {
  const open = e.target.closest('[data-open]')
  if (open) {
    const dialog = document.getElementById(open.dataset.open)
    const form = $('form', dialog)
    form.reset()
    delete form.dataset.dirty
    $('.form-error', form).hidden = true
    const name = form.elements.name
    if (open.dataset.open === 'env') {
      name.value = open.dataset.fillName ?? ''
      name.readOnly = !!open.dataset.fillName
    }
    dialog.showModal()
    ;[...form.elements].find((el) => el.matches('input, select, textarea') && !el.readOnly)?.focus()
  }
  if (e.target.closest('[data-close]')) e.target.closest('dialog').close()
  if (e.target.matches('dialog.dialog')) e.target.close() // the backdrop
  const copy = e.target.closest('[data-copy]')
  if (copy) navigator.clipboard?.writeText(copy.dataset.copy).then(() => say('success', 'Copied'))
})

document.addEventListener('input', (e) => { if (e.target.form && !e.target.closest('dialog, .switch-row')) e.target.form.dataset.dirty = '' })
addEventListener('beforeunload', (e) => { if ($('form[data-dirty]')) e.preventDefault() })

// Anything that takes something away asks first, in the page's own dialog.
document.addEventListener('htmx:confirm', (e) => {
  if (!e.detail.question) return
  e.preventDefault()
  const { title, yes, tone } = e.target.dataset
  const dialog = $('#confirm')
  $('#confirm-title').textContent = title
  $('#confirm-text').textContent = e.detail.question
  $('#confirm-yes').textContent = yes
  $('#confirm-yes').dataset.variant = tone || 'destructive'
  dialog.returnValue = ''
  dialog.addEventListener('close', () => { if (dialog.returnValue === 'yes') e.detail.issueRequest(true) }, { once: true })
  dialog.showModal()
})

const button = (el) => (el.matches('form') ? $('[type=submit]', el) : el.matches('button') ? el : null)
document.addEventListener('htmx:beforeRequest', (e) => { const b = button(e.target); if (b) b.disabled = true })
document.addEventListener('htmx:afterRequest', (e) => { const b = button(e.target); if (b) b.disabled = false })
document.addEventListener('htmx:sendError', (e) => { if (e.target !== document.body) refused(e.target, 'Zyphron did not answer. Check your connection and try again.') })

document.addEventListener('zy:done', (e) => {
  const form = e.target.closest('form')
  if (form) delete form.dataset.dirty
  if (e.detail.go) {
    location.assign(e.detail.go)
    return
  }
  form?.closest('dialog')?.close()
  const error = form && $('.form-error', form)
  if (error) error.hidden = true
  say('success', e.detail.message)
  refresh()
})

function refused(el, message) {
  const error = el.closest('form')?.querySelector('.form-error')
  if (!error) return say('error', message)
  error.textContent = message
  error.hidden = false
}
document.addEventListener('zy:refused', (e) => refused(e.target, e.detail.message))

// ---- addresses ----

// The address follows what it is made from until the owner types one, and says
// while typing whether it is free.
let asking = 0
async function ask(form, query) {
  const input = form.elements.subdomain, help = $('[data-address-help]', form), take = $('[data-take]', form)
  const mine = ++asking
  const res = await fetch(`/app/address?${new URLSearchParams(query)}`).catch(() => null)
  if (mine !== asking || !res?.ok) return
  const a = await res.json()
  if (query.for) input.value = a.subdomain
  help.textContent = a.free ? `${a.host} is free` : a.why
  help.dataset.mode = a.free ? 'go' : 'stop'
  take.hidden = a.free || !/outside Zyphron|perhaps/.test(a.why)
  if (take.hidden) form.elements.take.checked = false
}
let typing
document.addEventListener('input', (e) => {
  const form = e.target.form
  if (!form?.elements.subdomain) return
  const from = form.dataset.addressFrom, name = e.target.name
  if (name !== 'subdomain' && name !== from) return
  if (name === 'subdomain') form.dataset.named = e.target.value ? 'yes' : ''
  clearTimeout(typing)
  typing = setTimeout(() => {
    const value = e.target.value.trim()
    if (!value) return
    if (name === 'subdomain') ask(form, { name: value.toLowerCase(), project: form.dataset.addressProject ?? '' })
    else if (!form.dataset.named) ask(form, { for: value })
  }, 300)
})
document.addEventListener('click', async (e) => {
  const opened = e.target.closest('[data-open]')
  if (!opened) return
  const dialog = document.getElementById(opened.dataset.open), form = $('form', dialog)
  delete form.dataset.named
  const list = $('datalist[data-src]', dialog)
  if (!list || list.options.length) return
  const res = await fetch(list.dataset.src).catch(() => null)
  if (!res?.ok) return
  list.replaceChildren(...(await res.json()).map((r) => new Option(r.full_name)))
})

// ---- a run's output ----

const log = $('[data-logs]')
if (log) {
  const source = new EventSource(log.dataset.logs)
  let step = '', block, rest = ''
  source.addEventListener('log', (e) => {
    const chunk = JSON.parse(e.data)
    $('.log-empty', log)?.remove()
    if (chunk.step !== step) {
      step = chunk.step
      const h = document.createElement('h3')
      h.textContent = step[0].toUpperCase() + step.slice(1)
      block = document.createElement('pre')
      log.append(h, block)
      rest = ''
    }
    // Colours are for terminals; a sequence may be cut between two chunks.
    let text = rest + chunk.text
    const cut = text.match(/\x1b(\[[\d;?]*)?$/)
    rest = cut ? cut[0] : ''
    if (cut) text = text.slice(0, cut.index)
    block.append(text.replace(/\x1b\[[\d;?]*[A-Za-z]/g, '').replace(/\r\n/g, '\n'))
    if ($('#follow').checked) log.scrollTop = log.scrollHeight
  })
  source.addEventListener('end', () => {
    source.close()
    const empty = $('.log-empty', log)
    if (empty) empty.textContent = 'This run ended without any output.'
  })
  addEventListener('pagehide', () => source.close())
}
