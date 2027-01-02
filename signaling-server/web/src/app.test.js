// signaling-server/web/src/app.test.js
import { test } from 'node:test'
import assert from 'node:assert/strict'
import vm from 'node:vm'
import { readFileSync } from 'node:fs'
import {
  installSessionMessageHandler,
  applyConnectionBadge,
  initializeIceConfigTransport,
  cancelDirectTransport,
  assertJoinNotActive,
  detachBrowserSignalingSocket,
  handleBrowserSignalingClose,
  __test,
} from './app.js'
import { AgentError } from './channelSet.js'
import { takeSignInDestination } from './shareReturn.js'

// The application's view of the channels. The agent's side is sent and deliver().
function fakeChannels() {
  const sent = []
  const channel = () => ({ send: (text) => sent.push(JSON.parse(text)) })
  return {
    sent, closed: false, control: channel(), media: channel(), thumbs: channel(), bulk: channel(),
    deliver(name, message) { return this[name].onmessage(typeof message === 'object' && !(message instanceof Uint8Array) ? JSON.stringify(message) : message) },
    close(error = new Error('closed')) {
      if (this.closed) return
      this.closed = true
      this.onclose?.(error)
    },
  }
}

function deferred() {
  let resolve
  let reject
  const promise = new Promise((res, rej) => { resolve = res; reject = rej })
  return { promise, resolve, reject }
}

test('detectPathMode returns gallery mode for /i links and file mode for /s links', () => {
  assert.deepEqual(__test.detectPathMode('/i/ffSw63qn'), { mode: 'gallery', code: 'ffSw63qn' })
  assert.deepEqual(__test.detectPathMode('/s/a3f9k2xp'), { mode: 'files', code: 'a3f9k2xp' })
})

test('the initial page opens share links before the module loads and keeps manual entry on /', () => {
  const html = readFileSync(new URL('../index.html', import.meta.url), 'utf8')
  const script = html.match(/<form id="join-section"[\s\S]*?<script>([\s\S]*?)<\/script>/)[1]
  for (const [pathname, view] of [['/i/album', 'link-loading'], ['/s/files', 'link-loading'], ['/', 'manual'], ['/s/', 'manual']]) {
    const fields = { 'join-section': { dataset: {} }, status: {}, code: { disabled: false } }
    vm.runInNewContext(script, { location: { pathname }, document: { getElementById: id => fields[id] } })
    assert.equal(fields['join-section'].dataset.view, view)
    assert.equal(fields.code.disabled, view === 'link-loading')
  }
})

// Opens a share link against fake signaling, WebRTC and relay connections.
function openShareLink(t) {
  const { field } = installPasswordFieldStub(t)
  const previous = { WebSocket: globalThis.WebSocket, RTCPeerConnection: globalThis.RTCPeerConnection, location: globalThis.location }
  t.after(() => Object.assign(globalThis, previous))
  const relay = deferred()
  const relayOpening = deferred()
  const link = {
    field,
    relay,
    relayOpening: relayOpening.promise,
    section: field('join-section'),
    receive: msg => link.socket.onmessage({ data: JSON.stringify(msg) }),
    async connect() {
      await link.receive({ type: 'ice_config' })
      link.attempt = link.receive({ type: 'relay_policy', relay_allowed: true })
    },
    failPeer() {
      link.peer.connectionState = 'failed'
      link.peer.onconnectionstatechange()
    },
  }
  link.relayStart = t.mock.fn(() => {
    relayOpening.resolve()
    return relay.promise
  })
  __test.setConnectRelay(link.relayStart)
  globalThis.location = { protocol: 'https:', host: 'example.test' }
  globalThis.WebSocket = class {
    constructor() { link.socket = this }
    send() {}
  }
  globalThis.RTCPeerConnection = class {
    constructor() { link.peer = this }
    async setRemoteDescription() {}
    async createAnswer() { return { sdp: 'answer' } }
    async setLocalDescription() {}
    close() { this.signalingState = 'closed' }
  }
  link.section.dataset.view = 'link-loading'
  field('code').value = 'abc123'
  __test.join()
  return link
}

for (const [name, message, status, failedStep] of [
  ['the server message', { type: 'error', message: 'Agent offline' }, 'Error: Agent offline', 0],
  ['a closed socket', { type: 'nonce', has_password: true }, 'Connection closed', 1],
]) {
  test(`a link that fails before connecting shows ${name} and the failed step`, async t => {
    const { field, section, receive, socket } = openShareLink(t)
    await receive(message)
    socket.onclose({ code: 1006 })
    assert.equal(section.dataset.view, 'link-error')
    assert.equal(field('status').textContent, status)
    assert.equal(field('step-' + failedStep).dataset.phase, 'miss')
  })
}

test('an in-flight offer cannot replace relay fallback or its terminal error', async t => {
  const link = openShareLink(t)
  const { field, section } = link
  await link.connect()
  const offer = deferred()
  link.peer.setRemoteDescription = () => offer.promise
  const pendingOffer = link.receive({ type: 'offer', sdp: 'offer' })
  link.failPeer()
  await link.relayOpening
  offer.reject(new Error('Peer closed'))
  await pendingOffer
  assert.equal(section.dataset.view, 'link-loading')
  assert.equal(section.dataset.phase, 'falling-back-to-relay')
  link.relay.reject(new Error('Relay unreachable'))
  await link.attempt
  assert.equal(section.dataset.view, 'link-error')
  assert.equal(field('step-3').lastElementChild.textContent, 'Relay unavailable')
  assert.equal(field('status').textContent, 'Relay unreachable')
})

test('a rejected candidate keeps the direct attempt, and a rejected offer falls back to relay', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  t.mock.method(console, 'warn', () => {})
  const link = openShareLink(t)
  await link.connect()
  link.peer.addIceCandidate = async () => { throw new Error('bad candidate') }
  await link.receive({ type: 'ice_candidate', candidate: {} })
  await link.receive({ type: 'offer', sdp: 'offer' })
  await link.receive({ type: 'ice_candidate', candidate: {} })
  assert.equal(link.section.dataset.view, 'link-loading')
  assert.equal(link.section.dataset.phase, 'connecting-direct')
  link.peer.setRemoteDescription = async () => { throw new Error('bad offer') }
  await link.receive({ type: 'offer', sdp: 'offer' })
  await link.relayOpening
  assert.equal(link.section.dataset.phase, 'falling-back-to-relay')
})

for (const stage of ['direct', 'relay']) {
  test(`expiry during the ${stage} attempt ends it for good`, async t => {
    t.mock.timers.enable({ apis: ['setTimeout'] })
    const link = openShareLink(t)
    await link.connect()
    if (stage === 'relay') {
      t.mock.timers.tick(10000)
      await link.relayOpening
    }
    await link.receive({ type: 'error', message: 'This link has expired. Ask the sender for a new link.' })
    link.socket.onclose({ code: 1000 })
    assert.equal(link.peer.signalingState, 'closed')
    t.mock.timers.tick(10000)
    const channels = fakeChannels()
    link.relay.resolve(channels)
    await link.attempt
    assert.equal(link.relayStart.mock.callCount(), stage === 'relay' ? 1 : 0)
    assert.equal(channels.closed, stage === 'relay')
    assert.equal(link.section.dataset.view, 'link-expired')
    assert.equal(link.field('status').textContent, 'Ask the sender for a new link.')
  })
}

test('losing an established connection is not shown as a failed attempt', async t => {
  const link = openShareLink(t)
  await link.receive({ type: 'ice_config' })
  __test.showLinkPhase('connected-direct')
  link.failPeer()
  await new Promise(setImmediate)
  assert.equal(link.section.dataset.view, 'link-lost')
  assert.equal(link.field('link-title').textContent, 'Connection lost')
})

test('initFromURL disables and blurs the share code input when the URL contains a share code', () => {
  let blurred = false
  const codeInput = { value: '', disabled: false, blur() { blurred = true } }
  const prevWindow = globalThis.window
  const prevDocument = globalThis.document
  globalThis.window = { location: { pathname: '/s/abc123', hash: '' } }
  globalThis.document = { getElementById: (id) => (id === 'code' ? codeInput : null) }
  try {
    __test.initFromURL()
    assert.equal(codeInput.value, 'abc123')
    assert.equal(codeInput.disabled, true)
    assert.equal(blurred, true)
  } finally {
    globalThis.window = prevWindow
    globalThis.document = prevDocument
  }
})

test('applyConnectionBadge preserves the colored direct/relay badge', () => {
  const statusContainer = {
    classList: {
      removed: [],
      added: [],
      remove(...names) { this.removed.push(...names) },
      add(...names) { this.added.push(...names) },
    },
  }
  const badge = {
    textContent: '',
    classList: {
      removed: [],
      added: [],
      remove(...names) { this.removed.push(...names) },
      add(...names) { this.added.push(...names) },
    },
  }

  applyConnectionBadge({ statusContainer, badge, mode: 'relay' })

  assert.equal(badge.textContent, 'Relay')
  assert.deepEqual(statusContainer.classList.removed, ['hidden'])
  assert.deepEqual(badge.classList.removed, ['connection-direct', 'connection-relay'])
  assert.deepEqual(badge.classList.added, ['connection-relay'])
})

for (const [route, statuses] of [
  ['direct', [
    ['connecting-direct', 'done done active hidden', 'Connecting directly…'],
    ['connected-direct', 'done done done hidden', 'Connected directly'],
  ]],
  ['relay-only', [
    ['connecting-relay', 'done done active hidden', 'Connecting via relay…'],
    ['connected-relay', 'done done done hidden', 'Connected via relay'],
  ]],
  ['fallback', [
    ['connecting-direct', 'done done active hidden', 'Connecting directly…'],
    ['falling-back-to-relay', 'done done miss active', 'Connecting via relay…'],
    ['connected-relay', 'done done miss done', 'Connected via relay'],
  ]],
]) {
  test(`the bridge and checklist follow the ${route} connection`, async t => {
    const { field } = installPasswordFieldStub(t)
    field('join-section').dataset.view = 'link-loading'
    const phases = prefix => [0, 1, 2, 3].map(i => field(prefix + i).dataset.phase).join(' ')
    const controller = installSessionMessageHandler({
      onPhase: __test.showLinkPhase,
      updateStatus() {},
      connectTransferChannel: async ({ onStatusChange }) => {
        for (const [status, expected, label] of statuses) {
          onStatusChange(status)
          assert.equal(phases('deck-'), expected)
          assert.equal(phases('step-'), expected)
          assert.equal(field(route === 'fallback' && status !== 'connecting-direct' ? 'step-3' : 'step-2').lastElementChild.textContent, label)
        }
        return { mode: route === 'direct' ? 'direct' : 'relay', channel: fakeChannels() }
      },
      applyConnectionBadge() {},
      decodeRelayPolicyToken: () => ({}),
      hideSection() {},
    })
    await controller.handleMessage({ type: 'relay_policy', relay_allowed: true, relay_only: route === 'relay-only' })
  })
}

test('relay_policy with relay_allowed false preserves the quota-exceeded user message on direct failure', async () => {
  const statuses = []
  const controller = installSessionMessageHandler({
    updateStatus: (msg) => statuses.push(msg),
    connectTransferChannel: async ({ onStatusChange }) => {
      onStatusChange('failed')
      throw new Error('Direct unavailable, relay blocked (quota exceeded).')
    },
    applyConnectionBadge: () => {},
    decodeRelayPolicyToken: () => ({ relayOnly: false, relayAllowed: false, expectedStaticPubHex: '00' }),
    hideSection: () => {},
  })

  await assert.rejects(() => controller.handleMessage({
    type: 'relay_policy',
    token: 'jwt',
    relay_allowed: false,
    relay_only: false,
  }))

  assert.match(statuses.at(-1), /quota exceeded/i)
})

test('relay_only ice_config skips direct peer creation and leaves initial knock to the server', () => {
  const sent = []
  let createCalls = 0
  const ws = {
    send(payload) {
      sent.push(payload)
    },
  }

  const peer = initializeIceConfigTransport({
    msg: { type: 'ice_config', ice_servers: [{ urls: ['stun:stun.cloudflare.com:3478'] }], relay_only: true },
    ws,
    createPeerConnection: () => {
      createCalls += 1
      return {}
    },
    onDirectChannel: () => {},
    onDirectFailure: () => {},
  })

  assert.equal(peer, null)
  assert.equal(createCalls, 0)
  assert.deepEqual(sent, [])
})

test('assertJoinNotActive throws loudly when join re-enters on an active socket', () => {
  const logs = []
  assert.throws(
    () => assertJoinNotActive({ readyState: 1 }, (...args) => logs.push(args)),
    /join\(\) re-entered/
  )
  assert.match(logs[0][1], /join\(\) re-entered/)
})

test('assertJoinNotActive allows a closed socket', () => {
  assert.doesNotThrow(() => assertJoinNotActive({ readyState: 3 }, () => {}))
})

test('detachBrowserSignalingSocket closes an open signaling socket and installs ignore handlers', () => {
  const logs = []
  const socket = {
    readyState: 1,
    onmessage: () => {},
    onerror: null,
    onclose: null,
    closeCalls: [],
    close(code, reason) {
      this.closeCalls.push({ code, reason })
    },
  }

  const detached = detachBrowserSignalingSocket(socket, (...args) => logs.push(args))

  assert.equal(detached, null)
  assert.equal(socket.onmessage, null)
  assert.equal(typeof socket.onerror, 'function')
  assert.equal(typeof socket.onclose, 'function')
  assert.deepEqual(socket.closeCalls, [{ code: 1000, reason: 'transfer channel active' }])
  assert.match(logs[0][0], /detaching browser signaling WebSocket/)
})

test('handleBrowserSignalingClose ignores signaling closure once transfer channel is active', () => {
  let peerClosed = false
  let resetCalled = false
  const logs = []

  const handled = handleBrowserSignalingClose({
    event: { code: 1006, reason: 'proxy idle timeout', wasClean: false },
    transferChannel: { closed: false },
    pc: { close() { peerClosed = true } },
    resetUI: () => { resetCalled = true },
    log: (...args) => logs.push(args),
  })

  assert.equal(handled, false)
  assert.equal(peerClosed, false)
  assert.equal(resetCalled, false)
  assert.match(logs[0][0], /ignoring browser signaling WebSocket close/)
})

test('recipient challenges keep agent and per-share passwords separate', async (t) => {
  const originalDocument = globalThis.document
  const sent = []
  const fields = {}
  const field = id => fields[id] ??= { value: '', focus() {}, classList: { add() {}, remove() {} } }
  globalThis.document = { getElementById: field, querySelectorAll: () => [] }
  t.after(() => {
    globalThis.document = originalDocument
    __test.setGallerySession({ galleryMode: false, sessionCode: '', socket: null })
  })
  const socket = { send: payload => sent.push(JSON.parse(payload)) }
  const nonce = { type: 'nonce', value: 'example', agent_salt: '01'.repeat(16) }
  const proof = 'f798c6809f4e6dce1fc5a9c76559173469f973b8db4a659dcdc7346c27a15ee4'
  __test.setGallerySession({ galleryMode: true, sessionCode: 'immich-code', socket })
  await __test.handleAccessMessage(nonce)
  assert.equal(field('share-password-label').hidden, true)
  assert.equal(field('agent-password').required, true)
  field('agent-password').value = 'test shared phrase'
  await __test.submitPassword()
  assert.deepEqual(sent.pop(), { type: 'join', hmac: '', agent_proof: proof })
  assert.equal(field('agent-password').value, '')
  await __test.handleAccessMessage({ type: 'auth_failed', attempts_remaining: 2 })
  assert.match(field('password-error').textContent, /2 attempts/)
  assert.deepEqual(sent.pop(), { type: 'knock' })

  __test.setGallerySession({ galleryMode: true, sessionCode: 'immich-code', socket, immichPassword: true })
  await __test.handleAccessMessage(nonce)
  assert.equal(field('password-input').required, true)
  assert.equal(field('access-title').textContent, 'Two passwords required')
  assert.match(field('access-help').textContent, /ShareBridge password and the separate Immich password/)
  field('agent-password').value = 'test shared phrase'
  field('password-input').value = 'album secret'
  await __test.submitPassword()
  assert.deepEqual(sent.pop(), { type: 'password_submit', code: 'immich-code', password: 'album secret', agent_proof: proof })
  await __test.handleAccessMessage({ type: 'auth_fail', attempts_remaining: 4 })
  assert.deepEqual(sent.pop(), { type: 'knock' })
  await __test.handleAccessMessage({ type: 'nonce', value: 'example' })
  assert.equal(field('agent-password-label').hidden, true)
  field('password-input').value = 'album secret'
  await __test.submitPassword()
  assert.deepEqual(sent.pop(), { type: 'password_submit', code: 'immich-code', password: 'album secret' })

  __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket })
  await __test.handleAccessMessage({ ...nonce, has_password: true })
  field('agent-password').value = 'test shared phrase'
  field('password-input').value = 'file password'
  await __test.submitPassword()
  const join = sent.pop()
  assert.equal(join.agent_proof, proof)
  assert.match(join.hmac, /^[0-9a-f]{64}$/)
  assert.equal(join.password, undefined)
  await __test.handleAccessMessage({ type: 'nonce', value: 'auto' })
  assert.deepEqual(sent, [{ type: 'join', hmac: '' }])
})

function installFakeLocalStorage(t) {
  const previousStorage = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  const store = new Map()
  Object.defineProperty(globalThis, 'localStorage', {
    configurable: true,
    writable: true,
    value: {
      getItem: key => (store.has(key) ? store.get(key) : null),
      setItem: (key, value) => store.set(key, String(value)),
      removeItem: key => store.delete(key),
    },
  })
  t.after(() => {
    if (previousStorage) Object.defineProperty(globalThis, 'localStorage', previousStorage)
    else delete globalThis.localStorage
  })
  return store
}

function installPasswordFieldStub(t) {
  const originalDocument = globalThis.document
  const fields = {}
  const field = id => fields[id] ??= { dataset: {}, firstElementChild: {}, lastElementChild: {}, value: '', focus() {}, classList: { add() {}, remove() {} } }
  globalThis.document = { getElementById: field, querySelectorAll: () => [] }
  t.after(() => {
    globalThis.document = originalDocument
    __test.setGallerySession({ galleryMode: false, sessionCode: '', socket: null })
  })
  return { fields, field }
}

test('remembers a verified agent password key and reuses it on later challenges', async (t) => {
  const store = installFakeLocalStorage(t)
  const { fields, field } = installPasswordFieldStub(t)
  const sent = []
  const socket = { send: payload => sent.push(JSON.parse(payload)) }
  const salt = '01'.repeat(16)
  const nonce = { type: 'nonce', value: 'example', agent_salt: salt }
  const proof = 'f798c6809f4e6dce1fc5a9c76559173469f973b8db4a659dcdc7346c27a15ee4'

  __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket })
  await __test.handleAccessMessage(nonce)
  assert.equal(field('agent-password').required, true)
  field('agent-password').value = 'test shared phrase'
  await __test.submitPassword()
  assert.equal(sent.pop().agent_proof, proof)
  assert.equal(store.has('sharebridge.agentKeys.v1'), false, 'must not store a key before the agent accepts it')

  const controller = installSessionMessageHandler({
    updateStatus: () => {},
    connectTransferChannel: async () => { throw new Error('stop after auth') },
    applyConnectionBadge: () => {},
    decodeRelayPolicyToken: () => ({ relayOnly: true, relayAllowed: true, expectedStaticPubHex: '00' }),
    hideSection: () => {},
  })
  await assert.rejects(() => controller.handleMessage({ type: 'relay_policy', token: 'jwt', relay_allowed: true, relay_only: true }))
  const stored = JSON.parse(store.get('sharebridge.agentKeys.v1'))
  assert.match(stored[salt], /^[0-9a-f]{64}$/)
  assert.equal(JSON.stringify(stored).includes('test shared phrase'), false)

  // A later visit with the same agent salt auto-submits without asking again.
  __test.setGallerySession({ galleryMode: false, sessionCode: 'other-file-code', socket })
  fields['agent-password'].required = false
  await __test.handleAccessMessage(nonce)
  assert.deepEqual(sent.pop(), { type: 'join', hmac: '', agent_proof: proof })
  assert.equal(fields['agent-password'].required, false)

  // A share password still prompts, but the ShareBridge password field stays hidden.
  __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket })
  await __test.handleAccessMessage({ ...nonce, has_password: true })
  assert.equal(field('agent-password-label').hidden, true)
  assert.equal(field('agent-password').required, false)
  assert.equal(field('password-input').required, true)
  assert.equal(field('access-title').textContent, 'Password required')
  assert.match(field('access-help').textContent, /file share password/)
  field('password-input').value = 'file password'
  await __test.submitPassword()
  const join = sent.pop()
  assert.equal(join.agent_proof, proof)
  assert.match(join.hmac, /^[0-9a-f]{64}$/)

  // Immich two-password unlock with a saved ShareBridge key asks only for the Immich password.
  __test.setGallerySession({ galleryMode: true, sessionCode: 'immich-code', socket, immichPassword: true })
  await __test.handleAccessMessage(nonce)
  assert.equal(field('agent-password-label').hidden, true)
  assert.equal(field('password-input').required, true)
  assert.match(field('access-help').textContent, /Immich password/)
  assert.doesNotMatch(field('access-help').textContent, /ShareBridge password/)
  field('password-input').value = 'album secret'
  await __test.submitPassword()
  assert.deepEqual(sent.pop(), { type: 'password_submit', code: 'immich-code', password: 'album secret', agent_proof: proof })
})

test('an account requirement is settled before passwords and survives the sign-in round trip', async (t) => {
  const store = installFakeLocalStorage(t)
  const { field } = installPasswordFieldStub(t)
  const previous = { location: globalThis.location, sessionStorage: globalThis.sessionStorage }
  t.after(() => Object.assign(globalThis, previous))
  const visits = []
  const saved = new Map()
  globalThis.location = { pathname: '/s/file-code', search: '?share=1', replace: path => visits.push(path) }
  globalThis.sessionStorage = {
    getItem: key => saved.get(key) ?? null, setItem: (key, value) => saved.set(key, value), removeItem: key => saved.delete(key),
  }
  const sent = []
  const connect = () => {
    __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket: { send: payload => sent.push(JSON.parse(payload)), close() {} } })
  }
  const nonce = { type: 'nonce', value: 'example', has_password: true, account_required: true }

  connect()
  await __test.handleAccessMessage(nonce)
  assert.deepEqual(visits, ['/login?share=1'])
  assert.deepEqual(sent, [])
  assert.equal(takeSignInDestination(), '/s/file-code')
  assert.equal(takeSignInDestination(), '/account', 'the return link is used once')

  store.set('pb_token', 'token')
  connect()
  await __test.handleAccessMessage(nonce)
  assert.deepEqual(sent.pop(), { type: 'account', token: 'token' })
  assert.equal(field('password-input').required, undefined, 'no password prompt before the account passes')
  const shown = []
  for (const id of ['account-notice', 'password-account-notice']) field(id).classList.remove = () => shown.push(id)
  await __test.handleAccessMessage({ type: 'account_ok', email: 'lee@example.com' })
  assert.equal(field('password-input').required, true)
  assert.deepEqual(shown, ['account-notice', 'password-account-notice'])
  assert.equal(field('password-account-notice').textContent, 'The sender will see your email: lee@example.com')

  connect()
  const hidden = []
  field('password-section').classList.add = name => hidden.push(name)
  await __test.handleAccessMessage(nonce)
  await __test.handleAccessMessage({ type: 'account_rejected', reason: 'unverified', email: 'lee@example.com' })
  assert.equal(field('verify-email').textContent, 'lee@example.com')
  assert.deepEqual(hidden, ['hidden'], 'the full-screen password form must not cover the verify card')
  assert.equal(store.get('pb_token'), 'token')

  connect()
  await __test.handleAccessMessage(nonce)
  await __test.handleAccessMessage({ type: 'account_rejected', reason: 'sign_in' })
  assert.equal(store.has('pb_token'), false)
  assert.equal(visits.length, 2)

  connect()
  globalThis.localStorage.getItem = () => { throw new Error('blocked') }
  await __test.handleAccessMessage(nonce)
  assert.match(field('status').textContent, /Allow site storage/)
})

test('forgets a rejected remembered agent key and prompts for the password again', async (t) => {
  const store = installFakeLocalStorage(t)
  const { fields, field } = installPasswordFieldStub(t)
  const sent = []
  const socket = { send: payload => sent.push(JSON.parse(payload)) }
  const salt = '02'.repeat(16)
  store.set('sharebridge.agentKeys.v1', JSON.stringify({ [salt]: 'ab'.repeat(32) }))

  __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket })
  await __test.handleAccessMessage({ type: 'nonce', value: 'retry-nonce', agent_salt: salt })
  assert.equal(sent.length, 1, 'a stored key auto-submits')

  await __test.handleAccessMessage({ type: 'auth_failed', attempts_remaining: 2 })
  assert.deepEqual(JSON.parse(store.get('sharebridge.agentKeys.v1')), {})
  await __test.handleAccessMessage({ type: 'nonce', value: 'retry-nonce', agent_salt: salt })
  assert.equal(field('agent-password').required, true)
  assert.equal(field('agent-password-label').hidden, false)

  // A different agent salt (rotated password) also asks for the password.
  store.set('sharebridge.agentKeys.v1', JSON.stringify({ [salt]: 'cd'.repeat(32) }))
  fields['agent-password'].required = false
  __test.setGallerySession({ galleryMode: false, sessionCode: 'file-code', socket })
  await __test.handleAccessMessage({ type: 'nonce', value: 'rotated', agent_salt: '03'.repeat(16) })
  assert.equal(field('agent-password').required, true)
  assert.equal(field('agent-password-label').hidden, false)
})

test('direct failure after quota warning keeps the quota-blocked message', async () => {
  // Set up quota exceeded state
  __test.setQuotaState({ exceeded: true, periodEnd: '2025-12-31T23:59:59Z' })

  const statuses = []
  const controller = installSessionMessageHandler({
    updateStatus: (msg) => statuses.push(msg),
    connectTransferChannel: async ({ onStatusChange }) => {
      onStatusChange('failed')
      throw new Error('Direct unavailable, relay blocked (quota exceeded).')
    },
    applyConnectionBadge: () => {},
    decodeRelayPolicyToken: () => ({ relayOnly: false, relayAllowed: false, expectedStaticPubHex: '00' }),
    hideSection: () => {},
  })

  try {
    await controller.handleMessage({
      type: 'relay_policy',
      token: 'jwt',
      relay_allowed: false,
      relay_only: false,
    })
  } catch (err) {
    // Expected to throw
  }

  // Verify the quota exceeded message is shown
  const lastStatus = statuses.at(-1)
  assert.match(lastStatus, /quota exceeded/i, 'Expected quota exceeded message, got: ' + lastStatus)

  // Reset quota state
  __test.setQuotaState({ exceeded: false, periodEnd: null })
})

function fakeFileItem() {
  const parts = {
    status: { textContent: '', className: '' },
    size: { textContent: '' },
    hash: { textContent: '' },
    progress: {
      classList: {
        added: [],
        add(name) {
          this.added.push(name)
        },
      },
    },
  }

  return {
    classList: {
      added: [],
      removed: [],
      add(name) {
        this.added.push(name)
      },
      remove(...names) {
        this.removed.push(...names)
      },
    },
    querySelector(selector) {
      if (selector === '.file-status') return parts.status
      if (selector === '.file-size') return parts.size
      if (selector === '.file-hash') return parts.hash
      if (selector === '.file-progress') return parts.progress
      throw new Error('unexpected selector: ' + selector)
    },
  }
}

function withMinimalDocument(fn) {
  const originalDocument = globalThis.document
  const elements = new Map([
    ['status', {
      textContent: '',
    }],
    ['download-warning', { textContent: '', className: '' }],
    ['join-section', {
      classList: {
        removed: [],
        added: [],
        remove(name) { this.removed.push(name) },
        add(name) { this.added.push(name) },
      },
    }],
    ['connection-status', {
      classList: {
        added: [],
        add(name) { this.added.push(name) },
      },
    }],
    ['connection-type', {
      className: '',
    }],
  ])

  globalThis.document = {
    getElementById(id) {
      const el = elements.get(id)
      if (!el) {
        throw new Error('unexpected element id: ' + id)
      }
      return el
    },
    querySelector() { return null },
  }

  return Promise.resolve()
    .then(() => fn(elements))
    .finally(() => {
      globalThis.document = originalDocument
    })
}

test('applyFinalDownloadState maps checksum-backed success to intact', () => {
  const fileItem = fakeFileItem()

  __test.applyFinalDownloadState(fileItem, {
    name: 'report.pdf',
    size: 1024,
    sha1: 'abc123',
  }, {
    ok: true,
    code: 'intact',
    statusClass: 'verified',
    statusText: '✓ intact',
    avgBytesPerSecond: 2048,
    computedSha1: 'abc123',
  })

  assert.equal(fileItem.querySelector('.file-status').textContent, '✓ intact')
  assert.equal(fileItem.querySelector('.file-status').className, 'file-status ok')
  assert.equal(fileItem.classList.added.at(-1), 'verified')
  assert.equal(fileItem.querySelector('.file-hash').textContent, 'SHA-1: abc123')
})

test('updateDownloadUI throttles mid-transfer progress paints but always paints first, final, and verifying', async (t) => {
  const realDateNow = Date.now
  let fakeNow = 1000
  Date.now = () => fakeNow
  t.after(() => { Date.now = realDateNow })

  let paints = 0
  const fill = { style: {} }
  Object.defineProperty(fill.style, 'width', {
    get() { return this._w },
    set(v) { paints += 1; this._w = v },
  })
  const progressText = { textContent: '' }
  const statusEl = { textContent: '', className: '' }
  const item = {
    querySelector(sel) {
      if (sel === '.file-progress-fill') return fill
      if (sel === '.file-progress-text') return progressText
      if (sel === '.file-status') return statusEl
      throw new Error('unexpected selector: ' + sel)
    },
  }
  await withMinimalDocument(async () => {
    globalThis.document.querySelector = () => item
    const file = { name: 'big.bin', size: 1000 }

    __test.updateDownloadUI(file, { phase: 'downloading', receivedBytes: 100, receivedChunkCount: 1 })
    assert.equal(paints, 1) // chunk 1 always paints

    fakeNow = 1100
    __test.updateDownloadUI(file, { phase: 'downloading', receivedBytes: 200, receivedChunkCount: 2 })
    assert.equal(paints, 1) // suppressed within 250 ms

    fakeNow = 1260
    __test.updateDownloadUI(file, { phase: 'downloading', receivedBytes: 500, receivedChunkCount: 3 })
    assert.equal(paints, 2) // painted after interval

    fakeNow = 1300
    __test.updateDownloadUI(file, { phase: 'downloading', receivedBytes: 1000, receivedChunkCount: 4 })
    assert.equal(paints, 3) // final byte always paints even within interval
    assert.equal(fill.style.width, '100%')

    __test.updateDownloadUI(file, { phase: 'verifying', receivedBytes: 1000, receivedChunkCount: 4 })
    assert.equal(statusEl.textContent, '… verifying') // verifying always paints
  })
})

// Opens a session on fake channels, with a document whose elements remember their state.
function openSession(t, { galleryMode = false, mode = 'relay' } = {}) {
  const previous = { document: globalThis.document, location: globalThis.location }
  const elements = {}
  const element = (id) => elements[id] ??= {
    dataset: {}, style: { setProperty() {} }, textContent: '', innerHTML: '', value: '',
    classes: new Set(['hidden']),
    classList: { add: (name) => elements[id].classes.add(name), remove: (...names) => names.forEach((name) => elements[id].classes.delete(name)) },
    addEventListener(type, listener) { this[`on${type}`] = listener }, removeEventListener() {},
    querySelector: (selector) => element(`${id} ${selector}`),
    setAttribute() {}, insertAdjacentHTML() {}, appendChild() {},
  }
  globalThis.document = { getElementById: element, querySelector: () => null, querySelectorAll: () => [], createElement: () => element('new') }
  const channels = fakeChannels()
  const badges = []
  const open = () => {
    __test.setGallerySession({ galleryMode, sessionCode: 'code', socket: null })
    __test.openSession({
      channels, mode, isGalleryMode: () => galleryMode,
      updateStatus: (text) => { element('status').textContent = text },
      hideSection: (id) => element(id).classList.add('hidden'),
      showSection: (id) => element(id).classList.remove('hidden'),
      applyConnectionBadge: ({ mode: shown }) => badges.push(shown),
    })
  }
  t.after(() => {
    channels.onclose = null
    channels.close()
    Object.assign(globalThis, previous)
    __test.setGallerySession({ galleryMode: false, sessionCode: '', socket: null })
  })
  open()
  return { channels, badges, element, status: () => element('status').textContent, visible: (id) => !element(id).classes.has('hidden') }
}

test('a file share lists its files over either route and downloads one on request', async (t) => {
  for (const mode of ['direct', 'relay']) {
    await t.test(mode, async (t) => {
      const { channels, badges, status, visible } = openSession(t, { mode })
      assert.deepEqual(badges, [mode])
      const [list] = channels.sent
      assert.deepEqual([list.type, list.path], ['list_request', ''])
      await channels.deliver('bulk', { type: 'file_list', request_id: list.request_id, files: [] })
      assert.equal(visible('file-list'), true)
      __test.requestFile('a.txt')
      __test.requestFile('b.txt')
      assert.deepEqual(channels.sent.slice(1).map(({ type, path }) => [type, path]), [['file_request', 'a.txt']])
      assert.equal(status(), 'Download in progress, please wait')
      await channels.deliver('bulk', { type: 'error', request_id: channels.sent[1].request_id, message: 'file not found: a.txt' })
      assert.equal(status(), 'Error: file not found: a.txt')
    })
  }
})

test('an album list that came in parts opens as one, and its items are requested', (t) => {
  const { channels, element, status } = openSession(t, { galleryMode: true })
  assert.equal(status(), 'Loading gallery...')
  const item = (id) => ({ id, name: id, mimeType: 'image/jpeg' })
  channels.deliver('control', { type: 'thumbnail_list', items: [item('a')], more: true })
  assert.equal(channels.sent.length, 0)
  channels.deliver('control', { type: 'thumbnail_list', items: [item('b')], more: false, albumName: 'Summer' })
  assert.match(element('gallery-root').innerHTML, /Summer[^]*2 items/)
  assert.equal(status(), '')

  const click = (kind) => element('gallery-root').onclick({
    target: { closest: (selector) => selector === kind ? { dataset: { galleryId: 'b', galleryIndex: '1' } } : null },
  })
  click('[data-gallery-index]')
  click('.gallery-download')
  assert.deepEqual(channels.sent.map(({ type, id, quality, start, count }) => [type, id ?? start, quality ?? count]), [
    ['thumbnail_batch_request', 0, 2],
    ['asset_preview_request', 'b', 'preview'],
    ['asset_request', 'b', 'original'],
  ])
})

test('a gallery the agent cannot open says so', (t) => {
  const { channels, status } = openSession(t, { galleryMode: true })
  channels.deliver('control', { type: 'error', message: 'Could not open this album.' })
  assert.equal(status(), 'Could not open this album.')
})

test('a closed connection shows why and keeps the list only while something was downloading', async (t) => {
  for (const [name, downloading, error, reason] of [
    ['removed share', false, new AgentError('share has been removed'), 'share has been removed'],
    ['lost connection', true, new Error('ICE failed'), 'Connection closed'],
  ]) {
    await t.test(name, async (t) => {
      const { channels, status, visible } = openSession(t)
      await channels.deliver('bulk', { type: 'file_list', request_id: channels.sent[0].request_id, files: [] })
      if (downloading) __test.requestFile('a.txt')
      channels.close(error)
      assert.equal(status(), reason)
      assert.equal(visible('file-list'), downloading)
      assert.equal(visible('join-section'), true)
      __test.requestFile('a.txt')
      assert.equal(status(), 'Connection closed')
    })
  }
})

test('an old connection closing does not touch the one that replaced it', (t) => {
  const first = openSession(t)
  const second = openSession(t)
  const before = second.status()
  first.channels.close()
  assert.equal(second.status(), before)
  __test.requestFile('a.txt')
  assert.equal(second.channels.sent.at(-1).type, 'file_request')
})

test('a cancelled direct attempt releases everything and reports nothing', async () => {
  const calls = []
  const peer = { connectionState: 'new', close() { calls.push('peer closed'); this.connectionState = 'closed' } }
  const sent = []
  initializeIceConfigTransport({
    msg: { ice_servers: [], relay_only: false },
    ws: { send: (payload) => sent.push(JSON.parse(payload)) },
    createPeerConnection: () => peer,
    onDirectChannel: () => calls.push('ready'),
    onDirectFailure: () => calls.push('failed'),
  })
  const channel = { label: 'control', readyState: 'connecting', close() { calls.push('channel closed') } }
  peer.ondatachannel({ channel })
  cancelDirectTransport(peer, 'relay selected')
  cancelDirectTransport(peer, 'again')
  peer.onconnectionstatechange()
  await Promise.resolve()
  assert.deepEqual(calls, ['channel closed', 'peer closed'])
  assert.deepEqual(sent, [{ type: 'knock' }])
})
