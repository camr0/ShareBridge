import { describeSignInMethods, REMOVE_BLOCKED_HINT } from './signInMethods.js'
import { signInWithOAuth } from './oauth.js'
import { providerIcons } from './providerIcons.js'

export function initAccountMethods({ apiRequest, getJWT, getUserId, escapeHtml, closeModalById }) {
  const $ = id => document.getElementById(id)
  const container = $('sign-in-methods-container')
  const sectionError = $('sign-in-methods-error')
  let methods = []
  let passwordModalMode = 'change'

  function setSectionError(message = '') {
    sectionError.textContent = message
    sectionError.classList.toggle('hidden', !message)
  }

  function setModalError(id, message = '') {
    const el = $(id)
    el.textContent = message
    el.classList.toggle('hidden', !message)
  }

  async function loadSignInMethods() {
    if (!getJWT()) {
      window.location.href = '/login'
      return
    }
    try {
      const methodsResponse = await apiRequest('/account/sign-in-methods')
      if (!methodsResponse) return
      if (!methodsResponse.ok) throw new Error('Failed to load sign-in methods.')
      const data = await methodsResponse.json()
      methods = data.methods || []
      renderSignInMethods()
    } catch (error) {
      container.innerHTML = `<div class="empty-state"><p>Error loading sign-in methods</p><p>${escapeHtml(error.message)}</p></div>`
    }
  }

  function renderSignInMethods() {
    const rows = describeSignInMethods(methods)
    if (rows.length === 0) {
      container.innerHTML = '<div class="empty-state"><p>No sign-in methods are configured on this server.</p></div>'
      return
    }

    const list = document.createElement('ul')
    list.className = 'method-list'
    rows.forEach((row) => {
      const item = document.createElement('li')
      item.className = `method-item${row.linked ? ' linked' : ''}${row.removeBlocked ? ' row-disabled' : ''}`
      item.dataset.provider = row.provider
      item.innerHTML = `
        <div class="method-info">
          <span class="method-glyph">${providerIcons[row.provider] || ''}</span>
          <div>
            <div class="method-name">${escapeHtml(row.label)} <span class="method-badge ${row.linked ? 'on' : 'off'}">${escapeHtml(row.badge)}</span></div>
            <div class="method-meta">${escapeHtml(row.meta)}</div>
          </div>
        </div>
        <div class="method-actions"></div>
      `

      const actions = item.querySelector('.method-actions')
      if (row.linked) {
        if (row.provider === 'password') {
          const change = document.createElement('button')
          change.type = 'button'
          change.className = 'secondary'
          change.textContent = row.actionLabel
          change.addEventListener('click', () => openPasswordModal('change'))
          actions.appendChild(change)
        }
        const remove = document.createElement('button')
        remove.type = 'button'
        remove.className = row.provider === 'password' ? 'danger' : 'secondary'
        remove.textContent = row.provider === 'password' ? 'Remove' : row.actionLabel
        remove.disabled = row.removeBlocked
        if (row.removeBlocked) {
          remove.title = REMOVE_BLOCKED_HINT
          remove.setAttribute('aria-describedby', 'sign-in-methods-guard-hint')
        }
        remove.addEventListener('click', () => {
          if (row.provider === 'password') openRemovePasswordModal()
          else disconnectProvider(row.provider, remove)
        })
        actions.appendChild(remove)
      } else {
        const action = document.createElement('button')
        action.type = 'button'
        action.className = row.provider === 'password' ? '' : 'secondary'
        action.textContent = row.actionLabel
        action.addEventListener('click', () => {
          if (row.provider === 'password') openPasswordModal('set')
          else connectProvider(row.provider, action)
        })
        actions.appendChild(action)
      }
      list.appendChild(item)
    })
    container.replaceChildren(list)

    if (rows.some((row) => row.removeBlocked)) {
      const hint = document.createElement('p')
      hint.className = 'guard-hint'
      hint.id = 'sign-in-methods-guard-hint'
      hint.innerHTML = '<svg class="ic" aria-hidden="true" viewBox="0 0 24 24"><circle cx="12" cy="12" r="9"/><path d="M12 8v5m0 3v.2"/></svg><span></span>'
      hint.querySelector('span').textContent = REMOVE_BLOCKED_HINT
      container.appendChild(hint)
    }
  }

  async function connectProvider(provider, button) {
    const currentUserId = getUserId()
    if (!currentUserId) return setSectionError('Account unavailable. Reload the page and try again.')
    setSectionError()
    button.disabled = true
    try {
      const result = await signInWithOAuth({ provider, token: getJWT() })
      if (result.record.id !== currentUserId) {
        setSectionError('This sign-in account is already linked to another ShareBridge account.')
        button.disabled = false
        return
      }
      if (result.token) localStorage.setItem('pb_token', result.token)
      await loadSignInMethods()
    } catch (error) {
      setSectionError(error.message || 'Failed to connect sign-in method.')
      button.disabled = false
    }
  }

  async function disconnectProvider(provider, button) {
    setSectionError()
    button.disabled = true
    try {
      const response = await apiRequest(`/account/sign-in-methods/${provider}`, { method: 'DELETE' })
      if (!response) return
      const data = await response.json().catch(() => ({}))
      if (!response.ok) throw new Error(data.error || 'Failed to disconnect sign-in method.')
      methods = data.methods || methods
      renderSignInMethods()
    } catch (error) {
      setSectionError(error.message || 'Failed to disconnect sign-in method.')
      button.disabled = false
    }
  }

  function openPasswordModal(mode) {
    passwordModalMode = mode
    $('password-modal-title').textContent = mode === 'set' ? 'Set password' : 'Change password'
    $('password-current-field').classList.toggle('hidden', mode === 'set')
    $('password-submit-btn').textContent = mode === 'set' ? 'Set password' : 'Update password'
    $('password-current').value = ''
    $('password-new').value = ''
    $('password-confirm').value = ''
    setModalError('password-modal-error')
    $('password-modal').classList.add('visible')
    $(mode === 'set' ? 'password-new' : 'password-current').focus()
  }

  function closePasswordModal() {
    $('password-modal').classList.remove('visible')
    setModalError('password-modal-error')
  }

  async function submitPassword() {
    const mode = passwordModalMode
    const current = $('password-current').value
    const next = $('password-new').value
    const confirm = $('password-confirm').value
    setModalError('password-modal-error')

    if (mode === 'change' && !current) {
      setModalError('password-modal-error', 'Enter your current password.')
      return
    }
    if (!next) {
      setModalError('password-modal-error', 'New password is required.')
      return
    }
    if (next.length < 8) {
      setModalError('password-modal-error', 'Use at least 8 characters.')
      return
    }
    if (next !== confirm) {
      setModalError('password-modal-error', 'Passwords do not match.')
      return
    }

    await savePassword('POST', { current_password: current, new_password: next })
  }

  function openRemovePasswordModal() {
    $('remove-password-current').value = ''
    setModalError('remove-password-error')
    $('remove-password-modal').classList.add('visible')
    $('remove-password-current').focus()
  }

  function closeRemovePasswordModal() {
    $('remove-password-modal').classList.remove('visible')
    setModalError('remove-password-error')
  }

  async function confirmRemovePassword() {
    const current = $('remove-password-current').value
    setModalError('remove-password-error')
    if (!current) {
      setModalError('remove-password-error', 'Enter your current password.')
      return
    }

    await savePassword('DELETE', { current_password: current })
  }

  async function savePassword(method, body) {
    const remove = method === 'DELETE'
    const button = $(remove ? 'remove-password-confirm-btn' : 'password-submit-btn')
    if (button.disabled) return
    button.disabled = true
    try {
      const response = await apiRequest('/account/sign-in-methods/password', {
        method, body: JSON.stringify(body),
      })
      if (!response) return
      const data = await response.json()
      if (!response.ok) throw new Error(data.error || 'Failed to update password.')
      if (data.token) localStorage.setItem('pb_token', data.token)
      methods = data.methods
      if (remove) closeRemovePasswordModal()
      else closePasswordModal()
      setSectionError()
      renderSignInMethods()
    } catch (error) {
      setModalError(remove ? 'remove-password-error' : 'password-modal-error', error.message)
    } finally {
      button.disabled = false
    }
  }

  $('password-cancel-btn').addEventListener('click', closePasswordModal)
  $('password-submit-btn').addEventListener('click', submitPassword)
  $('remove-password-cancel-btn').addEventListener('click', closeRemovePasswordModal)
  $('remove-password-confirm-btn').addEventListener('click', confirmRemovePassword)

  closeModalById['password-modal'] = closePasswordModal
  closeModalById['remove-password-modal'] = closeRemovePasswordModal

  for (const id of ['password-current', 'password-new', 'password-confirm']) {
    $(id).addEventListener('keydown', (event) => {
      if (event.key === 'Enter') submitPassword()
    })
  }
  $('remove-password-current').addEventListener('keydown', (event) => {
    if (event.key === 'Enter') confirmRemovePassword()
  })

  return loadSignInMethods()
}
