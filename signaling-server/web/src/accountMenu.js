// Shows who is signed in on share pages. Stays hidden for signed-out visitors.
export async function initAccountMenu({ fetchImpl = fetch, reload = () => location.reload() } = {}) {
  const $ = id => document.getElementById(id)
  const menu = $('account-menu')
  let email
  try {
    const token = localStorage.getItem('pb_token')
    if (!token) return
    const response = await fetchImpl('/api/account', { headers: { Authorization: 'Bearer ' + token } })
    if (!response.ok) return
    email = (await response.json()).email
  } catch {
    return
  }
  if (!email) return

  $('account-initial').textContent = email[0].toUpperCase()
  $('account-label').textContent = email
  $('account-email').textContent = email
  $('account-toggle').setAttribute('aria-label', 'Signed in as ' + email)
  $('account-sign-out').addEventListener('click', () => {
    localStorage.removeItem('pb_token')
    reload()
  })
  document.addEventListener('click', event => { if (!menu.contains(event.target)) menu.open = false })
  document.addEventListener('keydown', event => { if (event.key === 'Escape') menu.open = false })
  menu.hidden = false
}
