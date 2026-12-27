// Passkey forms: data-passkey-login="<page to open>" and
// data-passkey-add="<path>" (its /begin and /finish).
async function post(path, body) {
  const r = await fetch(path, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: body && JSON.stringify(body) })
  const answer = await r.json().catch(() => ({}))
  if (!r.ok) throw new Error(answer.error || 'Zyphron did not answer. Try again in a moment.')
  return answer
}

const reasons = {
  NotAllowedError: 'Nothing was chosen, or it took too long. Try again.',
  InvalidStateError: 'This device already has a passkey here.',
  SecurityError: 'This address is not the one the dashboard is set up for. Open it at its own address.',
}

async function login(next) {
  const o = await post('/login/begin')
  const credential = await navigator.credentials.get({ publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(o.publicKey) })
  return post('/login/finish?next=' + encodeURIComponent(next), credential.toJSON())
}

async function add(path, name) {
  const o = await post(path + '/begin')
  const credential = await navigator.credentials.create({ publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(o.publicKey) })
  return post(path + '/finish?name=' + encodeURIComponent(name), credential.toJSON())
}

document.addEventListener('submit', async (e) => {
  const form = e.target
  const { passkeyLogin, passkeyAdd } = form.dataset
  if (passkeyLogin === undefined && passkeyAdd === undefined) return
  e.preventDefault()
  const button = form.querySelector('[type=submit]')
  const error = form.querySelector('.form-error')
  error.hidden = true
  button.disabled = true
  try {
    if (!window.PublicKeyCredential?.parseRequestOptionsFromJSON) throw new Error('This browser is too old for passkeys. Update it, or use another one.')
    const { next } = passkeyLogin !== undefined ? await login(passkeyLogin) : await add(passkeyAdd, form.elements.name.value)
    location.assign(next)
  } catch (err) {
    error.textContent = reasons[err.name] || err.message
    error.hidden = false
    button.disabled = false
  }
})
