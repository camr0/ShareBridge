// Brings a recipient back to their share after signing in. Session storage keeps
// the link, including any password in its fragment, out of URLs and server logs.
const RETURN_KEY = 'sharebridge.returnTo'
const SHARE_PATH = /^\/(?:i|s|share)\/[^/]/

export function rememberShare(code, password = '', pathname = location.pathname) {
  const path = SHARE_PATH.test(pathname) ? pathname : '/share/' + encodeURIComponent(code)
  try {
    sessionStorage.setItem(RETURN_KEY, path + (password ? '#' + encodeURIComponent(password) : ''))
  } catch {
    // Sign-in still works without storage; the recipient reopens the link.
  }
}

// Only a sign-in started from a share carries ?share, so an abandoned one can't redirect a later login.
export function pendingShare() {
  if (!new URLSearchParams(location.search).has('share')) return ''
  try {
    const path = sessionStorage.getItem(RETURN_KEY) || ''
    return SHARE_PATH.test(path) ? path : ''
  } catch {
    return ''
  }
}

export function takeSignInDestination() {
  const path = pendingShare()
  if (path) sessionStorage.removeItem(RETURN_KEY)
  return path || '/account'
}
