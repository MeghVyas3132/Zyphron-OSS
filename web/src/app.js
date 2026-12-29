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
    if ($('dialog[open]')) { // what the owner is about to confirm must not change under them
      waiting = true
      return [target]
    }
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

let waiting = false // a refresh for when the open dialog closes
function refresh() {
  waiting = !!$('dialog[open]')
  if (!waiting) htmx.ajax('GET', location.pathname + location.search, { target: '#page', select: '#page', swap: 'morph' })
}
document.addEventListener('close', (e) => { if (waiting || e.target.id === 'new-token') setTimeout(refresh) }, true)

// listen follows an event stream for as long as the page is open. A browser
// gives up on a stream that was answered with an error, as during a restart of
// Zyphron, so it is asked for again, from the last event that came.
function listen(url, on) {
  let source, last = '', wait = 1000, over = false
  const open = () => {
    if (over) return
    source = new EventSource(last ? `${url}${url.includes('?') ? '&' : '?'}after=${encodeURIComponent(last)}` : url)
    for (const [name, then] of Object.entries(on)) {
      if (name !== 'error') source.addEventListener(name, (e) => { last = e.lastEventId || last; wait = 1000; then(e) })
    }
    source.addEventListener('error', () => {
      if (over) return
      on.error?.()
      if (source.readyState !== EventSource.CLOSED) return // it tries again by itself
      setTimeout(open, wait)
      wait = Math.min(wait * 2, 30000)
      fetch(location.href, { method: 'HEAD' }).then((r) => { if (r.redirected) location.reload() }, () => {}) // logged out
    })
  }
  const close = () => { over = true; source.close() }
  open()
  addEventListener('pagehide', close)
  return close
}

let lost = false
listen('/app/stream', {
  changed: refresh,
  ready: () => {
    $('#offline').hidden = true
    if (lost) refresh()
    lost = false
  },
  beat: () => {},
  error: () => {
    lost = true
    setTimeout(() => { $('#offline').hidden = !lost }, 3000)
  },
})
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

let pressed // where the click began: text selected out of a dialog does not close it
document.addEventListener('pointerdown', (e) => { pressed = e.target })
document.addEventListener('click', (e) => {
  const open = e.target.closest('[data-open]')
  if (open) {
    const dialog = document.getElementById(open.dataset.open)
    const form = $('form', dialog)
    form.reset()
    delete form.dataset.dirty
    $('.form-error', form).hidden = true
    if (open.dataset.open === 'new-token') $('#token-made').replaceChildren()
    const name = form.elements.name
    if (open.dataset.open === 'env') {
      name.value = open.dataset.fillName ?? ''
      name.readOnly = !!open.dataset.fillName
    }
    dialog.showModal()
    ;[...form.elements].find((el) => el.matches('input, select, textarea') && !el.readOnly)?.focus()
  }
  if (e.target.closest('[data-close]')) e.target.closest('dialog').close()
  if (e.target.matches('dialog.dialog') && pressed === e.target) e.target.close() // the backdrop
  const copy = e.target.closest('[data-copy]')
  if (copy) navigator.clipboard?.writeText(copy.dataset.copy).then(() => say('success', 'Copied'))
})

document.addEventListener('input', (e) => { if (e.target.form?.matches('[hx-post]') && !e.target.closest('dialog, .switch-row')) e.target.form.dataset.dirty = '' })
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

// Asking: a suggestion is asked at once, and a question leaves the box when it
// was answered.
document.addEventListener('click', (e) => {
  const s = e.target.closest('[data-suggest]')
  if (!s) return
  $('#question').value = s.dataset.suggest
  $('form[data-ask]').requestSubmit()
})
document.addEventListener('htmx:afterRequest', (e) => {
  if (!e.target.matches('form[data-ask]') || !e.detail.successful) return
  e.target.elements.question.value = ''
  $('.form-error', e.target).hidden = true
  delete e.target.dataset.dirty
})

// The server reads times in UTC; the owner types them in their own time zone.
document.addEventListener('htmx:configRequest', (e) => {
  const form = e.target.closest('form')
  for (const input of form?.querySelectorAll('input[type=datetime-local]') ?? []) {
    if (input.value) e.detail.parameters[input.name] = new Date(input.value).toISOString().replace(/\.\d+/, '')
  }
})

const button = (el) => (el.matches('form') ? $('[type=submit]', el) : el.matches('button') ? el : null)
document.addEventListener('htmx:beforeRequest', (e) => { const b = button(e.target); if (b) b.disabled = true })
document.addEventListener('htmx:afterRequest', (e) => { const b = button(e.target); if (b) b.disabled = false })
document.addEventListener('htmx:sendError', (e) => { if (e.target !== document.body) refused(e.target, 'Zyphron did not answer. Check your connection and try again.') })

document.addEventListener('htmx:responseError', (e) => {
  const { xhr } = e.detail
  if (e.target !== document.body && !xhr.getResponseHeader('HX-Trigger') && !xhr.getResponseHeader('HX-Redirect')) refused(e.target, `Zyphron could not do that just now (${xhr.status}). Try again in a minute.`)
})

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
  let step = '', block, rest = ''
  const close = listen(log.dataset.logs, { log: (e) => {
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
  },
  end: () => {
    close()
    const empty = $('.log-empty', log)
    if (empty) empty.textContent = 'This build ended without any output.'
  } })
}

// ---- charts ----

const short = new Intl.DateTimeFormat('en-GB', { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' })
function localTimes() {
  for (const t of document.querySelectorAll('time[data-clock]')) t.textContent = short.format(new Date(t.dateTime))
}
const hour = new Intl.DateTimeFormat('en-GB', { hour: '2-digit', minute: '2-digit' })
function localHours() {
  for (const t of document.querySelectorAll('time[data-hour]')) t.textContent = hour.format(new Date(t.dateTime))
}
localTimes()
localHours()
document.addEventListener('htmx:afterSettle', localHours)
// A time of day needs to say whose; saved forms get the reader's zone.
function ownZone() {
  for (const i of document.querySelectorAll('input[data-zone]')) i.value = Intl.DateTimeFormat().resolvedOptions().timeZone || i.value || 'UTC'
}
ownZone()
document.addEventListener('htmx:afterSettle', ownZone)
document.addEventListener('htmx:afterSettle', localTimes)

// The reading nearest to the pointer, or stepped through with the arrow keys.
function read(fig, i) {
  const points = JSON.parse(fig.dataset.points), out = $('.chart-read', fig), cross = $('.cross', fig)
  if (i === null) {
    out.textContent = out.dataset.rest
    delete out.dataset.at
    cross.setAttribute('d', '')
    return
  }
  i = Math.max(0, Math.min(points.length - 1, i))
  const [x, at, value] = points[i]
  out.dataset.at = i
  out.textContent = `${value} at ${short.format(at)}`
  cross.setAttribute('d', `M${x * 600} 0V96`)
}
document.addEventListener('pointermove', (e) => {
  const fig = e.target.closest?.('.chart[data-points]')
  for (const other of document.querySelectorAll('.chart-read[data-at]')) if (!fig?.contains(other)) read(other.closest('.chart'), null)
  if (!fig) return
  const box = $('svg', fig).getBoundingClientRect(), x = (e.clientX - box.left) / box.width
  const points = JSON.parse(fig.dataset.points)
  let best = 0
  points.forEach((p, i) => { if (Math.abs(p[0] - x) < Math.abs(points[best][0] - x)) best = i })
  read(fig, best)
})
document.addEventListener('keydown', (e) => {
  const step = { ArrowLeft: -1, ArrowRight: 1 }[e.key]
  if (!step || !e.target.matches?.('.chart[data-points]')) return
  e.preventDefault()
  const at = $('.chart-read', e.target).dataset.at
  read(e.target, at === undefined ? (step < 0 ? Infinity : 0) : +at + step)
})
document.addEventListener('focusout', (e) => { if (e.target.matches?.('.chart[data-points]')) read(e.target, null) })
// ---- the last 24 hours ----

// One line across every app of a board: what each served at that time.
const number = new Intl.NumberFormat('en', { notation: 'compact', maximumSignificantDigits: 3 })
function readDay(board, x) {
  for (const line of board.querySelectorAll('.line[data-points]')) {
    const [b, span] = $('.reading', line).children
    if (!b) continue
    b.dataset.rest ??= b.textContent
    span.dataset.rest ??= span.textContent
    if (x === null) {
      b.textContent = b.dataset.rest
      span.textContent = span.dataset.rest
      delete b.dataset.rest
      delete span.dataset.rest
      continue
    }
    const points = line.points ??= JSON.parse(line.dataset.points)
    const p = points[Math.min(points.length - 1, Math.floor(x * points.length))]
    b.textContent = p ? number.format(p[1]) : '–'
    span.textContent = !p ? 'not measured' : p[2] ? `${number.format(p[2])} failed` : 'none failed'
  }
}
function overDay(e) {
  const on = e.target.closest?.('[data-board]'), day = on?.querySelector('.day')
  for (const board of document.querySelectorAll('[data-board][data-at]')) {
    if (board === on) continue
    readDay(board, null)
    delete board.dataset.at
  }
  if (!day) return
  const box = day.getBoundingClientRect(), x = (e.clientX - box.left) / box.width
  if (x < 0 || x > 1) {
    if ('at' in on.dataset) readDay(on, null)
    delete on.dataset.at
    return
  }
  const time = $('.hours-at', on) ?? $('.hours', on).appendChild(Object.assign(document.createElement('time'), { className: 'hours-at' }))
  const start = +new Date($('.hours time', on).dateTime), step = 15 * 60000
  time.textContent = hour.format(start + Math.floor(x * 96) * step)
  on.style.setProperty('--at', `${e.clientX - on.getBoundingClientRect().left}px`)
  on.dataset.at = ''
  readDay(on, x)
}
document.addEventListener('pointermove', overDay)
document.addEventListener('pointerout', (e) => { if (!e.relatedTarget) overDay({ target: document.body }) })

// A new point comes every minute; nobody looking, nothing asked.
setInterval(() => { if ($('.chart, .day') && !$('[data-board][data-at]') && !document.hidden && !$('.chart-read[data-at]')) refresh() }, 60000)

// ---- an app's output ----

const out = $('[data-app-logs]')
if (out) {
  const note = $('#log-note'), clock = new Intl.DateTimeFormat('en-GB', { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit', second: '2-digit' })
  const most = 5000
  listen(out.dataset.appLogs, { lines: (e) => {
    const { lines, more, unread } = JSON.parse(e.data)
    const empty = $('.log-empty', out)
    if (empty) {
      note.textContent = unread ? 'The log is long: only its latest 50,000 lines were searched.' : more ? 'Only the latest lines are shown. Search, or choose a shorter time, to see others.' : ''
      if (lines.length) empty.remove()
      else empty.textContent = 'Nothing in this time. New lines appear here.'
    } else if (note.dataset.trouble) note.textContent = ''
    delete note.dataset.trouble
    out.append(...lines.map((l) => {
      const p = document.createElement('p'), t = document.createElement('time'), s = document.createElement('span')
      p.className = 'line-out'
      t.dateTime = l.at
      t.textContent = clock.format(new Date(l.at))
      t.title = l.container
      s.textContent = l.text
      p.append(t, s)
      return p
    }))
    while (out.childElementCount > most) out.firstElementChild.remove()
    if ($('#follow').checked) out.scrollTop = out.scrollHeight
  },
  beat: () => {},
  trouble: (e) => {
    note.dataset.trouble = 'yes'
    note.textContent = `The logs could not be read: ${JSON.parse(e.data)}`
    const empty = $('.log-empty', out)
    if (empty) empty.textContent = 'Trying again…'
  } })
}
