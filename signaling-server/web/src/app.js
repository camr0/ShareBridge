import { AgentError } from './channelSet.js'
import { DirectLink } from './directLink.js'
import { connectRelay } from './relayLink.js'
import { connectTransferChannel, buildDirectIceServers, decodeRelayPolicyToken } from './connectTransferChannel.js'
import { detectDownloadSupport } from './downloadCapabilities.js'
import {
  createBlobSink,
  createBrowserStreamWriter,
  createIncrementalSha1,
  createPreferredSha1,
  createSafariBrowserStreamWriter,
  createStreamingSink,
  createStreamingSinkFixed,
} from './downloadSinks.js'
import { createDownloads } from './downloads.js'
import { mediaWorkerReady } from './mediaWorker.js'
import { createPreviews } from './previews.js'
import { createGalleryController } from './gallery.js'
import { rememberShare } from './shareReturn.js'
import { initAccountMenu } from './accountMenu.js'

// Module state
let pc, ws
let session = null // { channels, send, downloads, previews } while connected to the agent
let directIceServers = []
let pendingCandidates = []
let remoteDescSet = false
let relayQuotaExceeded = false
let quotaPeriodEnd = null
let connectRelayImpl = connectRelay
let requestSequence = 0
const directAttemptCancels = new WeakMap()

const $ = (id) => document.getElementById(id)
const nextRequestId = () => `request-${++requestSequence}`

function quotaExceededMessage() {
  const periodEnd = quotaPeriodEnd ? new Date(quotaPeriodEnd).toLocaleDateString() : 'soon'
  return `Connection failed: Direct unavailable, relay blocked (quota exceeded). Resets ${periodEnd}.`
}

const DEBUG = typeof location !== 'undefined' && (
  location.search.includes('debug=1') ||
  (typeof localStorage !== 'undefined' && localStorage.getItem('sharebridge_debug'))
)

function debugLog(...args) {
  if (DEBUG) console.log('[secure-relay]', ...args)
}

// Service Workers have a separate console. Route media control messages in
// every build, while surfacing telemetry only in the existing debug console.
if (typeof navigator !== 'undefined' && navigator.serviceWorker) {
  navigator.serviceWorker.addEventListener('message', (event) => {
    if (DEBUG && event.data?.type === 'media_debug') {
      debugLog('media worker', JSON.stringify(event.data))
    }
    if (event.data?.type === 'media_range_request') session?.previews.seek(event.data)
  })
}

// Direct connection promise handling
let directChannelResolve = null
let directChannelReject = null
let directChannelPromise = new Promise((resolve, reject) => {
  directChannelResolve = resolve
  directChannelReject = reject
})

let downloadStartedAt = 0
// Per-chunk DOM writes force style/layout/paint work on the receive thread; repaint progress at most this often.
const PROGRESS_PAINT_INTERVAL_MS = 250
let lastProgressPaintAt = 0

// Navigation state
let currentPath = []
let sessionCode = ''
let galleryMode = false
let galleryController = null
let galleryItems = [] // the parts of the list that have arrived
let sessionPassword = '' // Optional per-file password from the link fragment.

// HMAC pre-challenge state
let challenge = null
let immichPasswordRequired = false
let accountVerified = false
let challengeAwaitingAccount = null
// The last agent-password attempt, kept until the agent accepts or rejects it.
let lastAgentAttempt = null // { salt, key, remembered, needShare }

export function detectPathMode(pathname = window.location.pathname) {
  const [, prefix, ...rest] = pathname.split('/')
  const code = decodeURIComponent(rest.join('/'))
  if (prefix === 'i' && code) return { mode: 'gallery', code }
  if (prefix === 's' && code) return { mode: 'files', code }
  return { mode: 'files', code: '' }
}

export function assertJoinNotActive(socket, log = debugLog) {
  if (!socket || socket.readyState === 3) return
  const err = new Error(`join() re-entered while browser signaling socket is still active (readyState=${socket.readyState})`)
  log('FATAL', err.message)
  throw err
}

export function isTransferChannelActive(channels) {
  return Boolean(channels && !channels.closed)
}

export function detachBrowserSignalingSocket(socket, log = debugLog) {
  if (!socket) return null
  log('detaching browser signaling WebSocket', { readyState: socket.readyState })
  socket.onmessage = null
  socket.onerror = (event) => log('ignoring browser signaling WebSocket error after transfer channel open', event)
  socket.onclose = (event) => log('ignoring browser signaling WebSocket close after transfer channel open', {
    code: event?.code, reason: event?.reason, wasClean: event?.wasClean,
  })
  if (socket.readyState === 0 || socket.readyState === 1) socket.close(1000, 'transfer channel active')
  return null
}

export function handleBrowserSignalingClose({ event, transferChannel, pc, resetUI, log = debugLog }) {
  if (isTransferChannelActive(transferChannel)) {
    log('ignoring browser signaling WebSocket close after transfer channel became active', {
      code: event?.code, reason: event?.reason, wasClean: event?.wasClean,
    })
    return false
  }
  log('browser signaling WebSocket close', { code: event.code, reason: event.reason, wasClean: event.wasClean })
  pc?.close()
  resetUI()
  return true
}

export function applyConnectionBadge({ statusContainer, badge, mode }) {
  const isDirect = mode === 'direct'
  statusContainer.classList.remove('hidden')
  badge.classList.remove('connection-direct', 'connection-relay')
  badge.textContent = isDirect ? 'Direct' : 'Relay'
  badge.classList.add(isDirect ? 'connection-direct' : 'connection-relay')
}

export function initializeIceConfigTransport({
  msg,
  ws,
  createPeerConnection = (config) => new RTCPeerConnection(config),
  onDirectChannel,
  onDirectFailure,
}) {
  if (msg.relay_only) {
    debugLog('ice_config indicates relay_only; skipping RTCPeerConnection setup')
    return null
  }

  directIceServers = buildDirectIceServers(msg.ice_servers ?? [])
  const peer = createPeerConnection({ iceServers: directIceServers })
  const link = new DirectLink({ iceServers: directIceServers, onClose: () => peer.close() })
  let directAttemptActive = true
  directAttemptCancels.set(peer, (reason) => {
    if (!directAttemptActive) return
    directAttemptActive = false
    debugLog('cancelling direct attempt', { reason })
    link.channels.close()
  })
  link.channels.ready.then(onDirectChannel, (error) => {
    if (directAttemptActive) onDirectFailure(error)
  })

  peer.onicecandidate = (e) => {
    if (e.candidate) ws.send(JSON.stringify({ type: 'ice_candidate', candidate: e.candidate.toJSON() }))
  }
  peer.ondatachannel = (e) => link.accept(e.channel)
  peer.onconnectionstatechange = () => {
    debugLog('RTCPeerConnection state change', peer.connectionState)
    if (peer.connectionState === 'failed' || peer.connectionState === 'closed') {
      link.channels.fail(new Error(`PeerConnection ${peer.connectionState}`))
    }
  }

  ws.send(JSON.stringify({ type: 'knock' }))
  return peer
}

export function cancelDirectTransport(peer, reason = 'direct attempt cancelled') {
  if (!peer) return
  const cancel = directAttemptCancels.get(peer)
  if (cancel) cancel(reason)
  else peer.close?.()
}

const CONNECT_STATUS_MESSAGES = {
  'connecting-direct': 'Connecting directly...',
  'connecting-relay': 'Connecting via relay...',
  'falling-back-to-relay': 'Direct failed, using relay...',
  'connected-direct': 'Connected directly',
  'connected-relay': 'Connected via relay',
  failed: 'Connection failed',
}

export function installSessionMessageHandler({
  updateStatus,
  connectTransferChannel: connectTransfer,
  applyConnectionBadge: applyBadge,
  decodeRelayPolicyToken: decodeToken,
  hideSection,
  showSection = () => {},
  isGalleryMode = () => galleryMode,
  onCancelDirect = () => {},
  onPhase = () => {},
  isExpired = () => false,
}) {
  return {
    async handleMessage(msg) {
      switch (msg.type) {
        case 'relay_policy': {
          rememberAcceptedAgentKey()
          updateStatus('Connecting to agent...')
          const relayPolicy = decodeToken(msg.token)
          // Use server's authoritative relay_only / relay_allowed values, not token defaults.
          relayPolicy.relayOnly = msg.relay_only
          relayPolicy.relayAllowed = msg.relay_allowed

          const directConnect = () => directChannelPromise
          const relayConnect = async () => {
            const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
            const channels = await connectRelayImpl({
              relayURL: `${protocol}//${location.host}/ws/relay`,
              relayToken: msg.token,
              expectedStaticPub: hexToBytes(relayPolicy.expectedStaticPubHex),
            })
            if (isExpired()) {
              channels.close()
              throw new Error('Share expired')
            }
            return channels
          }

          if (relayPolicy.relayOnly && !relayPolicy.relayAllowed) onPhase('connecting-relay')
          let result
          try {
            result = await connectTransfer({
              relayPolicy,
              directConnect,
              relayConnect,
              onStatusChange: (s) => {
                // Throwing stops the attempt before it can fall back to relay.
                if (isExpired()) throw new Error('Share expired')
                debugLog('connectTransferChannel status', { status: s })
                if (s === 'falling-back-to-relay') onCancelDirect('falling back to relay')
                else if (s === 'failed') onCancelDirect('direct connection failed')
                if (linkPhases[s]) {
                  onPhase(s === 'connected-relay' && !relayPolicy.relayOnly ? 'connected-fallback' : s)
                }
                if (CONNECT_STATUS_MESSAGES[s]) updateStatus(CONNECT_STATUS_MESSAGES[s])
              },
            })
          } catch (err) {
            if (isExpired()) return
            updateStatus(err.message)
            throw err
          }

          if (result.mode === 'relay') onCancelDirect('relay selected')
          openSession({
            channels: result.channel,
            mode: result.mode,
            updateStatus,
            hideSection,
            showSection,
            applyConnectionBadge: applyBadge,
            isGalleryMode,
          })
          break
        }
      }
    },
  }
}

function hexToBytes(hex) {
  const bytes = new Uint8Array(hex.length / 2)
  for (let i = 0; i < bytes.length; i++) bytes[i] = parseInt(hex.substr(i * 2, 2), 16)
  return bytes
}

// Everything from here on is the same for direct and relay. The mode is only shown.
function openSession({ channels, mode, updateStatus, hideSection, showSection, applyConnectionBadge, isGalleryMode }) {
  const gallery = isGalleryMode() ? ensureGalleryController() : null
  const send = (message) => { if (!channels.closed) channels.control.send(JSON.stringify(message)) }
  const current = {
    channels,
    send,
    downloads: createDownloads({ send, nextRequestId, getSupport: getDownloadSupport, createSink: buildDownloadSink, view: downloadView }),
    previews: createPreviews({
      send,
      nextRequestId,
      gallery,
      workerReady: mediaWorkerReady,
      postToWorker: (message) => navigator.serviceWorker?.controller?.postMessage(DEBUG ? { ...message, debug: true } : message),
      onError: (message) => updateStatus('Error: ' + message),
      showWarning: showVideoBufferWarning,
      hideWarning: hideVideoBufferWarning,
    }),
  }
  session = current
  galleryItems = []
  channels.onclose = (error) => { if (session === current) closeSession(error) }
  if (channels.closed) return closeSession(new Error('Connection closed'))

  debugLog('transfer session open', { mode })
  updateStatus('Transfer channel open!')
  hideSection('join-section')
  hideSection('password-section')
  applyConnectionBadge({ mode })
  if (isGalleryMode()) {
    showSection('gallery-section')
    updateStatus('Loading gallery...')
  } else {
    current.downloads.list('')
  }
  ws = detachBrowserSignalingSocket(ws)

  channels.control.onmessage = handleControlMessage
  channels.media.onmessage = current.previews.handleMessage
  channels.thumbs.onmessage = (data) => gallery?.handleThumbnailMessage(data)
  channels.bulk.onmessage = current.downloads.handleMessage
}

function closeSession(error) {
  const { downloads, previews } = session
  const wasDownloading = downloads.busy
  session = null
  debugLog('transfer session closed', error)
  downloads.stop()
  previews.stop()
  const reason = error instanceof AgentError ? error.message : 'Connection closed'
  updateStatus(reason)
  // The list stays to show what became of the download.
  if (wasDownloading) showDisconnected(reason)
  else resetUI(reason)
}

function handleControlMessage(data) {
  const message = JSON.parse(data)
  switch (message.type) {
    case 'thumbnail_list':
      galleryItems.push(...message.items)
      if (message.more) break
      galleryController?.handleThumbnailList({ ...message, items: galleryItems })
      updateStatus('')
      break
    case 'error':
      updateStatus(message.message)
      break
  }
}

const updateStatus = (msg) => { $('status').textContent = msg }
const showSection = (id) => $(id).classList.remove('hidden')
const hideSection = (id) => $(id).classList.add('hidden')

const linkPhases = {
  contact: { sender: 'active', negotiation: 'waiting', connection: 'waiting' },
  negotiating: { sender: 'done', negotiation: 'active', connection: 'waiting' },
  'connecting-direct': { sender: 'done', negotiation: 'done', direct: 'active' },
  'connecting-relay': { sender: 'done', negotiation: 'done', relay: 'active' },
  'falling-back-to-relay': { sender: 'done', negotiation: 'done', direct: 'miss', relay: 'active' },
  'connected-direct': { sender: 'done', negotiation: 'done', direct: 'done' },
  'connected-relay': { sender: 'done', negotiation: 'done', relay: 'done' },
  'connected-fallback': { sender: 'done', negotiation: 'done', direct: 'miss', relay: 'done' },
}

const linkLabels = {
  sender: { active: 'Contacting sender…', done: 'Sender reached', miss: 'Couldn’t reach sender' },
  negotiation: { waiting: 'Negotiate connection', active: 'Negotiating…', done: 'Connection negotiated', miss: 'Negotiation failed' },
  connection: { waiting: 'Establish connection' },
  direct: { active: 'Connecting directly…', done: 'Connected directly', miss: 'Direct connection failed' },
  relay: { active: 'Connecting via relay…', done: 'Connected via relay', miss: 'Relay unavailable' },
}

function showLinkPhase(phase, failed = false) {
  const section = $('join-section')
  if (!section.dataset?.view || section.dataset.view === 'manual') return
  const states = linkPhases[phase]
  const connected = !Object.values(states).includes('active')
  section.dataset.view = failed ? (connected ? 'link-lost' : 'link-error') : 'link-loading'
  section.dataset.phase = phase
  $('link-title').textContent = failed
    ? connected ? 'Connection lost' : 'Couldn’t connect'
    : connected ? 'Share connected' : 'Opening share'
  const steps = Object.entries(states)
  for (let index = 0; index < 4; index++) {
    let [step, state] = steps[index] ?? [null, 'hidden']
    if (failed && state === 'active') state = 'miss'
    const row = $('step-' + index)
    $('deck-' + index).dataset.phase = row.dataset.phase = state
    if (state === 'hidden') continue
    row.firstElementChild.textContent = { active: '', done: '✓', miss: '!' }[state] ?? index + 1
    row.lastElementChild.textContent = linkLabels[step][state]
  }
  hideSection('password-section')
  showSection('join-section')
}

function joinError(message) {
  if ($('join-section').dataset?.view === 'link-expired') return
  updateStatus(message)
  showLinkPhase($('join-section').dataset?.phase || 'contact', true)
}

// One bad candidate does not rule out the others.
async function addCandidate(peer, candidate) {
  try {
    await peer.addIceCandidate(candidate)
  } catch (err) {
    console.warn('[secure-relay] ignoring ICE candidate:', err)
  }
}

function join() {
  assertJoinNotActive(ws)

  const code = $('code').value.trim()
  if (!code) {
    if ($('code').disabled) joinError('Invalid share link')
    return
  }
  showLinkPhase('contact')
  sessionCode = code
  debugLog('join invoked', { code })
  updateStatus('Connecting...')

  accountVerified = false
  challengeAwaitingAccount = null
  accountNotices.forEach(hideSection)
  relayQuotaExceeded = false
  quotaPeriodEnd = null
  directChannelPromise = new Promise((resolve, reject) => {
    directChannelResolve = resolve
    directChannelReject = reject
  })
  // It can reject before relay_policy starts waiting on it.
  directChannelPromise.catch(() => {})

  const sessionHandler = installSessionMessageHandler({
    updateStatus,
    connectTransferChannel,
    applyConnectionBadge: ({ mode }) => applyConnectionBadge({
      statusContainer: $('connection-status'),
      badge: $('connection-type'),
      mode,
    }),
    decodeRelayPolicyToken,
    hideSection,
    showSection,
    isGalleryMode: () => galleryMode,
    onPhase: showLinkPhase,
    isExpired: () => $('join-section').dataset?.view === 'link-expired',
    onCancelDirect: (reason) => cancelDirectTransport(pc, reason),
  })

  const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
  ws = new WebSocket(`${protocol}//${location.host}/ws/client?session=${code}`)
  ws.onopen = () => debugLog('browser signaling WebSocket open')

  ws.onmessage = async (event) => {
    let msg
    const peer = pc
    try {
      msg = JSON.parse(event.data)
      if (msg.type === 'nonce' || msg.type === 'offer') {
        const link = $('join-section').dataset
        if (link?.view === 'link-loading' && link.phase === 'contact') showLinkPhase('negotiating')
      }
      switch (msg.type) {
        case 'ice_config':
          if (msg.relay_quota_exceeded) {
            relayQuotaExceeded = true
            quotaPeriodEnd = msg.quota_period_end
          }
          immichPasswordRequired = msg.immich_password === true
          pc = initializeIceConfigTransport({
            msg,
            ws,
            onDirectChannel: (directChannel) => directChannelResolve(directChannel),
            onDirectFailure: () => {
              joinError(relayQuotaExceeded ? quotaExceededMessage() : 'Connection closed')
              directChannelReject(new Error('PeerConnection failed'))
              resetUI()
            },
          })
          break

        case 'nonce':
        case 'auth_failed':
        case 'auth_fail':
        case 'account_ok':
        case 'account_rejected':
          await handleAccessMessage(msg)
          break
        case 'relay_policy':
          await sessionHandler.handleMessage(msg)
          break

        case 'offer':
          if (!peer || peer.signalingState === 'closed') return
          await peer.setRemoteDescription({ type: 'offer', sdp: msg.sdp })
          if (peer !== pc || peer.signalingState === 'closed') return
          remoteDescSet = true
          for (const c of pendingCandidates) await addCandidate(peer, c)
          pendingCandidates = []
          const answer = await peer.createAnswer()
          await peer.setLocalDescription(answer)
          if (peer !== pc || peer.signalingState === 'closed') return
          ws.send(JSON.stringify({ type: 'answer', sdp: answer.sdp }))
          if ($('join-section').dataset?.view === 'manual') updateStatus('Negotiating...')
          break

        case 'ice_candidate':
          if (!peer || peer.signalingState === 'closed') return
          if (!remoteDescSet) pendingCandidates.push(msg.candidate)
          else await addCandidate(peer, msg.candidate)
          break

        case 'error':
          if ($('join-section').dataset?.view === 'link-loading' &&
              /^(?:this )?(?:immich )?(?:share|link) (?:has )?expired(?:[.!]|$)/i.test(msg.message)) {
            $('join-section').dataset.view = 'link-expired'
            $('link-title').textContent = 'Share Expired'
            updateStatus('Ask the sender for a new link.')
            hideSection('password-section')
            showSection('join-section')
            cancelDirectTransport(pc, 'share expired')
            break
          }
          $('password-error').textContent = msg.message
          joinError('Error: ' + msg.message)
          break
      }
    } catch (err) {
      console.error('[secure-relay] signaling message handler error:', err)
      if (msg?.type === 'offer') {
        directChannelReject(err)
        return
      }
      if (!isTransferChannelActive(session?.channels)) {
        joinError(relayQuotaExceeded ? quotaExceededMessage() : err.message || 'Connection failed')
      }
    }
  }

  ws.onerror = (event) => {
    if (isTransferChannelActive(session?.channels)) return
    debugLog('browser signaling WebSocket error', event)
    joinError(relayQuotaExceeded ? quotaExceededMessage() : 'WebSocket error')
  }
  ws.onclose = (event) => handleBrowserSignalingClose({ event, transferChannel: session?.channels, pc, resetUI, log: debugLog })
}

async function computeHMAC(password, nonce) {
  const encoder = new TextEncoder()
  const key = await crypto.subtle.importKey('raw', typeof password === 'string' ? encoder.encode(password) : password, { name: 'HMAC', hash: 'SHA-256' }, false, ['sign'])
  const sig = await crypto.subtle.sign('HMAC', key, encoder.encode(nonce))
  return Array.from(new Uint8Array(sig), (b) => b.toString(16).padStart(2, '0')).join('')
}

const AGENT_KEY_STORAGE = 'sharebridge.agentKeys.v1'
const AGENT_KEY_LIMIT = 8

function readRememberedAgentKeys() {
  try {
    if (typeof localStorage === 'undefined') return {}
    const parsed = JSON.parse(localStorage.getItem(AGENT_KEY_STORAGE) || '{}')
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed : {}
  } catch {
    return {}
  }
}

function writeRememberedAgentKeys(keys) {
  try {
    if (typeof localStorage === 'undefined') return
    localStorage.setItem(AGENT_KEY_STORAGE, JSON.stringify(keys))
  } catch {
    // Storage can be unavailable (private mode); unlocking still works without memory.
  }
}

function rememberedAgentKey(salt) {
  if (!/^[0-9a-f]{32}$/i.test(salt || '')) return ''
  const key = readRememberedAgentKeys()[salt.toLowerCase()]
  return /^[0-9a-f]{64}$/i.test(key || '') ? key : ''
}

function rememberAgentKey(salt, key) {
  if (!/^[0-9a-f]{32}$/i.test(salt || '') || !/^[0-9a-f]{64}$/i.test(key || '')) return
  const keys = readRememberedAgentKeys()
  const id = salt.toLowerCase()
  delete keys[id]
  keys[id] = key.toLowerCase()
  while (Object.keys(keys).length > AGENT_KEY_LIMIT) delete keys[Object.keys(keys)[0]]
  writeRememberedAgentKeys(keys)
}

function forgetAgentKey(salt) {
  if (!salt) return
  const keys = readRememberedAgentKeys()
  const id = salt.toLowerCase()
  if (id in keys) {
    delete keys[id]
    writeRememberedAgentKeys(keys)
  }
}

// Store a derived key only after the agent accepts it, never a rejected one.
function rememberAcceptedAgentKey() {
  const attempt = lastAgentAttempt
  lastAgentAttempt = null
  if (attempt && !attempt.remembered && attempt.key) rememberAgentKey(attempt.salt, attempt.key)
}

async function deriveAgentKey(password, salt) {
  if (!/^[0-9a-f]{32}$/i.test(salt)) throw new Error('Invalid password challenge')
  const key = await crypto.subtle.importKey('raw', new TextEncoder().encode(password), 'PBKDF2', false, ['deriveBits'])
  const bits = await crypto.subtle.deriveBits({
    name: 'PBKDF2', hash: 'SHA-256', iterations: 600000,
    salt: Uint8Array.from(salt.match(/../g), pair => parseInt(pair, 16)),
  }, key, 256)
  return Array.from(new Uint8Array(bits), (b) => b.toString(16).padStart(2, '0')).join('')
}

async function agentProofFromKey(keyHex, nonce) {
  return computeHMAC(Uint8Array.from(keyHex.match(/../g), pair => parseInt(pair, 16)), 'ShareBridge:agent:v1:' + nonce)
}

function disconnectForAccount() {
  if (ws) {
    ws.onmessage = ws.onclose = ws.onerror = null
    ws.close()
    ws = null
  }
  cancelDirectTransport(pc, 'account required')
  challenge = null
  hideSection('password-section')
}

function requestSignIn() {
  disconnectForAccount()
  rememberShare(sessionCode, sessionPassword)
  location.replace('/login?share=1')
}

function showVerifyEmail(email) {
  // The signaling socket can idle out while the recipient checks their inbox.
  disconnectForAccount()
  hideSection('join-section')
  updateStatus('')
  $('verify-email').textContent = email
  $('verify-result').textContent = ''
  showSection('verify-section')
}

function recheckAccount() {
  hideSection('verify-section')
  join()
}

async function resendVerification() {
  const button = $('verify-resend')
  button.disabled = true
  try {
    const response = await fetch('/api/collections/users/request-verification', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ email: $('verify-email').textContent }),
    })
    if (!response.ok) throw new Error('request failed')
    $('verify-result').textContent = 'Check your inbox and spam folder. If nothing arrives in a few minutes, try again.'
  } catch {
    $('verify-result').textContent = 'Could not send the email. Please try again.'
  } finally {
    button.disabled = false
  }
}

function useAnotherAccount() {
  localStorage.removeItem('pb_token')
  requestSignIn()
}

// The password form covers the header, so it repeats the notice with the email.
const accountNotices = ['account-notice', 'password-account-notice']

function showAccountNotice(email) {
  $('password-account-notice').textContent = 'The sender will see your email: ' + email
  accountNotices.forEach(showSection)
}

async function handleAccessMessage(msg) {
  if (msg.type === 'account_rejected') {
    return msg.reason === 'unverified' ? showVerifyEmail(msg.email) : useAnotherAccount()
  }
  if (msg.type === 'account_ok') {
    accountVerified = true
    showAccountNotice(msg.email)
    msg = challengeAwaitingAccount
    challengeAwaitingAccount = null
    if (!msg) return
  }
  if (msg.type === 'auth_failed' || msg.type === 'auth_fail') {
    const attempt = lastAgentAttempt
    lastAgentAttempt = null
    // Blame a remembered key only when it was the sole credential tried.
    if (attempt?.remembered && !attempt.needShare) forgetAgentKey(attempt.salt)
    sessionPassword = ''
    $('password-error').textContent = `Could not open this share. ${msg.attempts_remaining} attempts remaining.`
    ws.send(JSON.stringify({ type: 'knock' }))
    return
  }

  // Check the account before asking for passwords.
  if (msg.account_required && !accountVerified) {
    let token
    try {
      token = localStorage.getItem('pb_token')
    } catch {
      disconnectForAccount()
      joinError('This share needs you to sign in. Allow site storage for this page, then reload.')
      return
    }
    if (!token) return requestSignIn()
    challengeAwaitingAccount = msg
    ws.send(JSON.stringify({ type: 'account', token }))
    return
  }

  const needShare = immichPasswordRequired || (msg.has_password && !sessionPassword)
  const salt = msg.agent_salt || ''
  const savedKey = salt ? rememberedAgentKey(salt) : ''
  challenge = { nonce: msg.value, salt, needShare, savedKey }
  if (!needShare && (!salt || savedKey)) return submitPassword()

  hideSection('join-section')
  showSection('password-section')
  const needAgent = Boolean(salt) && !savedKey
  const both = needShare && needAgent
  const source = immichPasswordRequired ? 'Immich' : 'file share'
  $('access-title').textContent = both ? 'Two passwords required' : 'Password required'
  $('access-help').textContent = both
    ? `Enter the ShareBridge password and the separate ${source} password.`
    : `Enter the ${needAgent ? 'ShareBridge' : source} password the sender gave you.`
  updateStatus('')
  $('agent-password-label').hidden = !needAgent
  $('agent-password').required = needAgent
  $('share-password-label').hidden = !needShare
  $('password-input').required = needShare
  $('share-password-title').textContent = immichPasswordRequired ? 'Immich password' : 'Share password'
  $('unlock').disabled = false
  $(needAgent ? 'agent-password' : 'password-input').focus()
}

const FOLDER_ICON = '<svg class="ic file-icon" aria-hidden="true" viewBox="0 0 24 24"><path d="M3.5 7.5A2.5 2.5 0 0 1 6 5h4l2 2.5h6A2.5 2.5 0 0 1 20.5 10v6.5A2.5 2.5 0 0 1 18 19H6a2.5 2.5 0 0 1-2.5-2.5Z"/></svg>'
const FILE_ICON = '<svg class="ic file-icon" aria-hidden="true" viewBox="0 0 24 24"><path d="M7 3.5h6l4.5 4.5v11.5a1.5 1.5 0 0 1-1.5 1.5H7A1.5 1.5 0 0 1 5.5 19.5v-14A2 2 0 0 1 7 3.5Z"/><path d="M13 3.5V8h4.5"/></svg>'

function renderFileList(files) {
  hideSection('password-section')
  showSection('file-list')
  renderBreadcrumb()

  const container = $('file-list')
  const heading = 'Shared files'
  const count = `${files.length} item${files.length === 1 ? '' : 's'}`
  container.innerHTML = `
    <header class="file-header">
      <div class="gallery-eyebrow">File share</div>
      <div class="file-title-row">
        <h2>${escapeHtml(heading)}</h2>
        <span class="file-count">${count}</span>
      </div>
    </header>`

  if (files.length === 0) {
    const emptyMsg = currentPath.length === 0 ? 'No files in share' : 'No files in this folder'
    container.insertAdjacentHTML('beforeend', `<p class="file-empty">${emptyMsg}</p>`)
    return
  }

  const sorted = [...files].sort((a, b) => (a.isDir !== b.isDir ? (a.isDir ? -1 : 1) : a.name.localeCompare(b.name)))
  for (const file of sorted) {
    const div = document.createElement('div')
    div.className = 'file-item'
    div.dataset.name = file.name
    if (file.isDir) {
      div.innerHTML = `<div class="file-main">${FOLDER_ICON}<div class="file-name">${escapeHtml(file.name)}</div></div>`
      div.onclick = () => openFolder(file.name)
    } else {
      div.innerHTML = `
        <div class="file-main">
          ${FILE_ICON}
          <div class="file-name">${escapeHtml(file.name)}</div>
          <div class="file-status"></div>
        </div>
        <div class="file-meta">
          <span class="file-size">${formatBytes(file.size)}</span>
          <span class="file-hash"></span>
        </div>
        <div class="file-progress hidden">
          <div class="file-progress-track"><div class="file-progress-fill"></div></div>
          <div class="file-progress-text"></div>
        </div>`
      div.onclick = () => requestFile(file.name)
    }
    container.appendChild(div)
  }
}

function getFileItem(name) {
  const escapedName = globalThis.CSS?.escape ? globalThis.CSS.escape(name) : String(name).replace(/["\\]/g, '\\$&')
  return document.querySelector(`.file-item[data-name="${escapedName}"]`)
}

function requestDownload(message, options) {
  if (!session) {
    updateStatus('Connection closed')
    return false
  }
  if (session.downloads.request(message, options)) return true
  if (session) updateStatus('Download in progress, please wait')
  return false
}

const requestFile = (name) => requestDownload({ type: 'file_request', path: [...currentPath, name].join('/') })

function getDownloadSupport(header) {
  return detectDownloadSupport({
    fileSize: header.estimated_size ?? header.size,
    userAgent: typeof navigator !== 'undefined' ? navigator.userAgent : '',
    registerServiceWorker: () => navigator.serviceWorker.register('/src/vendor/streamsaver-sw.js'),
    registerExperimentalServiceWorker: () => navigator.serviceWorker.register('/src/vendor/streamsaver-safari-sw.js'),
  })
}

// What the recipient sees of a download. File shares show it on the file's row, an
// album on its button. A single photo only has the status line.
const downloadView = {
  list: renderFileList,
  error: (message) => updateStatus('Error: ' + message),
  warn: renderDownloadWarning,
  started(header) {
    downloadStartedAt = Date.now()
    lastProgressPaintAt = 0
    updateStatus('')
    if (header.part_index) {
      galleryController?.setAlbumDownloadState({ phase: 'downloading', partIndex: header.part_index, partCount: header.part_count })
    }
    const fileItem = getFileItem(header.name)
    if (!fileItem) return
    fileItem.classList.add('downloading')
    fileItem.onclick = null
    fileItem.querySelector('.file-progress').classList.remove('hidden')
    fileItem.querySelector('.file-progress-text').textContent = '0%'
    fileItem.querySelector('.file-progress-fill').style.width = '0%'
    fileItem.querySelector('.file-hash').textContent = ''
  },
  progress: updateDownloadUI,
  ended(header, result, { isAlbum, isLast }) {
    if (isAlbum) {
      galleryController?.setAlbumDownloadState(result.ok
        ? isLast ? { phase: 'complete' } : { phase: 'downloading', partIndex: header.part_index, partCount: header.part_count, progress: 1 }
        : { phase: 'failed' })
    }
    if (result.ok) updateStatus('')
    else if (result.code !== 'disconnected') updateStatus(header ? 'Transfer failed' : 'Error: ' + result.message)
    const fileItem = header && getFileItem(header.name)
    if (!fileItem) return
    applyFinalDownloadState(fileItem, header, result)
    if (!result.ok) fileItem.onclick = () => requestFile(header.name)
  },
}

function buildDownloadSink(header, support) {
  const expectedSize = header.part_index ? null : header.size // an album's size is an estimate
  if (support.mode === 'experimental-streaming' || support.mode === 'streaming') {
    const isExperimental = support.mode === 'experimental-streaming'
    return (isExperimental ? createStreamingSink : createStreamingSinkFixed)({
      fileName: header.name,
      mimeType: header.mimeType,
      tailBytes: 1024 * 1024,
      expectedSize,
      createWriter: isExperimental ? createSafariBrowserStreamWriter : createBrowserStreamWriter,
      createHasher: isExperimental ? createIncrementalSha1 : () => createPreferredSha1(),
    })
  }
  return createBlobSink({
    fileName: header.name,
    mimeType: header.mimeType,
    expectedSize,
    subtleDigest: (algorithm, bytes) => crypto.subtle.digest(algorithm, bytes),
    triggerBrowserSave: saveBlobToDisk,
  })
}

function renderDownloadWarning(warning) {
  const el = $('download-warning')
  if (!el) return
  el.textContent = warning ? warning.message : ''
  el.className = warning
    ? `download-warning${warning.level === 'strong' ? ' download-warning-strong' : ''}`
    : 'download-warning hidden'
}

function saveBlobToDisk(blob, fileName = 'download') {
  const objectUrl = URL.createObjectURL(blob)
  const anchor = document.createElement('a')
  anchor.href = objectUrl
  anchor.download = fileName
  document.body.appendChild(anchor)
  anchor.click()
  document.body.removeChild(anchor)
  URL.revokeObjectURL(objectUrl)
}

function updateDownloadUI(file, state) {
  const size = file.estimated_size ?? file.size
  const now = Date.now()
  if (state.phase === 'downloading' && state.receivedBytes !== size &&
    state.receivedChunkCount > 1 && now - lastProgressPaintAt < PROGRESS_PAINT_INTERVAL_MS) return
  lastProgressPaintAt = now
  const elapsed = (now - downloadStartedAt) / 1000
  const speedBps = elapsed > 0 ? state.receivedBytes / elapsed : 0

  if (file.part_index && state.phase === 'downloading') {
    galleryController?.setAlbumDownloadState({
      phase: 'downloading',
      partIndex: file.part_index,
      partCount: file.part_count,
      // The size is an estimate, so only a saved part may show 100%.
      progress: size > 0 ? Math.min(state.receivedBytes / size, 0.99) : undefined,
      detail: formatBytes(state.receivedBytes) +
        (size > 0 ? ` of ~${formatBytes(size)}` : '') +
        (speedBps > 0 ? ` · ${formatSpeed(speedBps)}` : ''),
    })
  }

  const fileItem = getFileItem(file.name)
  if (!fileItem) return
  const statusEl = fileItem.querySelector('.file-status')
  if (state.phase === 'verifying') {
    statusEl.textContent = '… verifying'
    statusEl.className = 'file-status speed'
    return
  }

  const pct = file.size > 0 ? Math.round((state.receivedBytes / file.size) * 100) : 0
  fileItem.querySelector('.file-progress-fill').style.width = pct + '%'
  fileItem.querySelector('.file-progress-text').textContent = `${pct}% — ${formatBytes(state.receivedBytes)} of ${formatBytes(file.size)}`
  statusEl.textContent = '↓ ' + formatSpeed(speedBps)
  statusEl.className = 'file-status speed'
}

function applyFinalDownloadState(fileItem, file, result) {
  if (!fileItem) return
  fileItem.classList.remove('downloading', 'verified', 'corrupted', 'done', 'failed')
  fileItem.classList.add(result.statusClass)
  fileItem.querySelector('.file-progress').classList.add('hidden')
  const statusEl = fileItem.querySelector('.file-status')
  statusEl.textContent = result.statusText
  statusEl.className = 'file-status ' + (result.ok ? 'ok' : 'fail')
  fileItem.querySelector('.file-size').textContent = `${formatBytes(file.size)} · avg ${formatSpeed(result.avgBytesPerSecond || 0)}`

  const hashEl = fileItem.querySelector('.file-hash')
  if (file.sha1 && result.ok) {
    hashEl.textContent = 'SHA-1: ' + file.sha1.toLowerCase()
  } else if (file.sha1 && result.computedSha1) {
    hashEl.textContent = `expected ${file.sha1.slice(0, 8).toLowerCase()}… got ${result.computedSha1.slice(0, 8).toLowerCase()}…`
  } else {
    hashEl.textContent = ''
  }
}

function renderBreadcrumb() {
  const breadcrumb = $('breadcrumb')
  if (currentPath.length === 0) {
    breadcrumb.classList.add('hidden')
    return
  }
  breadcrumb.classList.remove('hidden')
  const parts = [{ label: 'Share root', index: -1 }, ...currentPath.map((seg, i) => ({ label: seg, index: i }))]
  breadcrumb.innerHTML = parts
    .map((part, i) => i === parts.length - 1
      ? `<span class="breadcrumb-current">${escapeHtml(part.label)}</span>`
      : `<span class="breadcrumb-link" onclick="navigateTo(${part.index})">${escapeHtml(part.label)}</span>`)
    .join('<span class="breadcrumb-sep"> › </span>')
}

function navigateTo(index) {
  currentPath = index === -1 ? [] : currentPath.slice(0, index + 1)
  session?.downloads.list(currentPath.join('/'))
}

function openFolder(name) {
  if (!session) {
    updateStatus('Connection closed')
    return
  }
  if (session.downloads.busy) {
    updateStatus('Download in progress, please wait')
    return
  }
  currentPath.push(name)
  session?.downloads.list(currentPath.join('/'))
}

async function submitPassword() {
  if (!challenge) return
  const pending = challenge
  const socket = ws
  const password = pending.needShare ? $('password-input').value : sessionPassword
  const button = $('unlock')
  button.disabled = true
  $('password-error').textContent = ''
  try {
    let agentKey = pending.savedKey || ''
    if (pending.salt && !agentKey) agentKey = await deriveAgentKey($('agent-password').value, pending.salt)
    const message = immichPasswordRequired
      ? { type: 'password_submit', code: sessionCode, password }
      : { type: 'join', hmac: password ? await computeHMAC(password, pending.nonce) : '' }
    if (pending.salt) message.agent_proof = await agentProofFromKey(agentKey, pending.nonce)
    if (socket !== ws || challenge !== pending) return
    lastAgentAttempt = pending.salt
      ? { salt: pending.salt, key: agentKey, remembered: Boolean(pending.savedKey), needShare: pending.needShare }
      : null
    socket.send(JSON.stringify(message))
    challenge = null
    sessionPassword = ''
    $('password-input').value = ''
    $('agent-password').value = ''
    for (const button of document.querySelectorAll('.access-field button')) {
      $(button.getAttribute('aria-controls')).type = 'password'
      button.setAttribute('aria-pressed', 'false')
    }
  } catch {
    if (socket !== ws || challenge !== pending) return
    button.disabled = false
    const message = 'Could not unlock this share. Reload and try again over HTTPS.'
    $('password-error').textContent = message
    if ($('password-section').classList.contains('hidden')) joinError(message)
  }
}

const VIDEO_BUFFER_WARNING_CLASS = 'sharebridge-video-buffer-warning'
const VIDEO_BUFFER_WARNING_TEXT = 'This video is buffering on the current connection. A lower-bitrate Immich transcode may improve playback.'
const getVideoBufferWarningContainer = (video) => video?.closest?.('.lg-img-wrap') || video?.parentElement || null

function showVideoBufferWarning(video) {
  const container = getVideoBufferWarningContainer(video)
  if (!container || container.querySelector?.(`.${VIDEO_BUFFER_WARNING_CLASS}`) || !globalThis.document?.createElement) return
  const warning = globalThis.document.createElement('div')
  warning.className = VIDEO_BUFFER_WARNING_CLASS
  warning.setAttribute('role', 'status')
  warning.textContent = VIDEO_BUFFER_WARNING_TEXT
  container.appendChild(warning)
}

function hideVideoBufferWarning(video) {
  getVideoBufferWarningContainer(video)?.querySelector?.(`.${VIDEO_BUFFER_WARNING_CLASS}`)?.remove?.()
}

function showDisconnected(reason = 'Connection closed') {
  $('connection-status').classList.add('hidden')
  $('connection-type').className = 'connection-badge'
  if ($('join-section').dataset?.view === 'link-loading') joinError(reason)
  showSection('join-section')
}

function resetUI(reason) {
  hideSection('password-section')
  hideSection('file-list')
  hideSection('gallery-section')
  $('breadcrumb').classList.add('hidden')
  $('file-list').innerHTML = ''
  $('password-error').textContent = ''
  const passwordInput = $('password-input')
  passwordInput.value = ''
  passwordInput.disabled = false
  $('unlock').disabled = false
  renderDownloadWarning(null)
  showDisconnected(reason)
  challenge = null
  immichPasswordRequired = false
  lastAgentAttempt = null
  $('agent-password').value = ''
  currentPath = []
  sessionPassword = ''
  galleryController?.destroy()
  galleryController = null
  ws = pc = null
  directIceServers = []
  pendingCandidates = []
  remoteDescSet = false
}

function escapeHtml(text) {
  const div = document.createElement('div')
  div.textContent = text
  return div.innerHTML
}

function formatBytes(bytes) {
  if (bytes === 0) return '0 B'
  const i = Math.floor(Math.log(bytes) / Math.log(1024))
  return `${parseFloat((bytes / (1024 ** i)).toFixed(2))} ${['B', 'KB', 'MB', 'GB'][i]}`
}

function formatSpeed(bps) {
  if (bps >= 1024 * 1024) return (bps / (1024 * 1024)).toFixed(1) + ' MB/s'
  if (bps >= 1024) return (bps / 1024).toFixed(0) + ' KB/s'
  return Math.round(bps) + ' B/s'
}

function ensureGalleryController() {
  if (galleryController || !galleryMode) return galleryController
  const root = $('gallery-root')
  if (root) {
    galleryController = createGalleryController({
      root,
      onPreviewRequest: (id, options) => session?.previews.request(id, options),
      onPreviewClose: (id) => session?.previews.close(id),
      onDownloadRequest: (id) => requestDownload({ type: 'asset_request', id, quality: 'original' }),
      onAlbumDownloadRequest: () => {
        if (requestDownload({ type: 'album_download_request' }, { isAlbum: true })) {
          galleryController.setAlbumDownloadState({ phase: 'starting' })
        }
      },
      onThumbnailBatchRequest(request) {
        if (!isTransferChannelActive(session?.channels)) return false
        session.send({ type: 'thumbnail_batch_request', ...request })
        return true
      },
    })
  }
  return galleryController
}

function initFromURL() {
  const pathMode = detectPathMode()
  sessionCode = pathMode.code
  galleryMode = pathMode.mode === 'gallery'
  if (galleryMode) ensureGalleryController()
  if (sessionCode) {
    const codeInput = $('code')
    codeInput.value = sessionCode
    codeInput.disabled = true
    codeInput.blur?.()
  }
  if (window.location.hash) {
    sessionPassword = decodeURIComponent(window.location.hash.slice(1))
    history.replaceState(null, '', window.location.pathname)
  }
}

if (typeof window !== 'undefined') {
  Object.assign(window, { join, submitPassword, navigateTo, recheckAccount, resendVerification, useAnotherAccount })
  document.addEventListener('DOMContentLoaded', () => {
    for (const button of document.querySelectorAll('.access-field button')) {
      const input = $(button.getAttribute('aria-controls'))
      button.addEventListener('click', () => {
        const show = input.type === 'password'
        input.type = show ? 'text' : 'password'
        button.setAttribute('aria-pressed', String(show))
      })
    }
    void initAccountMenu()
    try {
      initFromURL()
      if ($('code').value) join()
    } catch (err) {
      joinError(err instanceof URIError ? 'Invalid share link' : 'Could not open this share.')
      console.error('[secure-relay] share initialization failed:', err)
    }
  })
}

export const __test = {
  detectPathMode,
  showLinkPhase,
  initFromURL,
  join,
  setConnectRelay(connect) { connectRelayImpl = connect },
  setQuotaState({ exceeded, periodEnd }) {
    relayQuotaExceeded = exceeded
    quotaPeriodEnd = periodEnd
  },
  setGallerySession({ galleryMode: nextGalleryMode, sessionCode: nextSessionCode, socket, immichPassword = false }) {
    immichPasswordRequired = immichPassword
    accountVerified = false
    challengeAwaitingAccount = null
    challenge = null
    lastAgentAttempt = null
    galleryMode = nextGalleryMode
    sessionCode = nextSessionCode
    ws = socket
  },
  openSession,
  requestFile,
  submitPassword,
  handleAccessMessage,
  applyFinalDownloadState,
  updateDownloadUI,
}
