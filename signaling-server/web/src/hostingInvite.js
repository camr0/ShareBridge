const INVITE_KEY = 'sharebridge.invite'

// localStorage, because the email verification link usually opens in a new tab.
export function rememberInvite(search = location.search) {
  const code = new URLSearchParams(search).get('invite')?.trim()
  if (!code) return false
  try { localStorage.setItem(INVITE_KEY, code) } catch {}
  return true
}

export function initHostingInvite({ apiRequest }) {
  const $ = id => document.getElementById(id)
  const form = $('invite-form')
  const input = $('invite-code')
  const submit = $('invite-submit-btn')
  const error = $('invite-error')

  function showError(message = '') {
    error.textContent = message
    error.classList.toggle('hidden', !message)
  }

  function render(canHost) {
    form.classList.toggle('hidden', canHost)
    $('create-key-btn').classList.toggle('hidden', !canHost)
    try {
      if (canHost) localStorage.removeItem(INVITE_KEY)
      else if (!input.value) input.value = localStorage.getItem(INVITE_KEY) || ''
    } catch {}
  }

  form.addEventListener('submit', async event => {
    event.preventDefault()
    const code = input.value.trim()
    if (!code) return showError('Enter your invite code.')
    showError()
    submit.disabled = true
    try {
      const response = await apiRequest('/account/invite', { method: 'POST', body: JSON.stringify({ code }) })
      if (!response) return
      const data = await response.json().catch(() => ({}))
      if (!response.ok) throw new Error(data.error || 'Could not redeem the invite. Please try again.')
      render(true)
    } catch (err) {
      showError(err.message)
    } finally {
      submit.disabled = false
    }
  })

  return render
}
