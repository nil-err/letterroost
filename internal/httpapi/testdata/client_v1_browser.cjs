// Only the browser generates Origin and Referer. Do not print request URLs or payloads.
const { chromium } = require('playwright-core')
const { randomBytes, createHash } = require('node:crypto')
const assert = require('node:assert/strict')
const [origin, other] = process.argv.slice(2)
const base = origin + '/hub/'
let stage = 'launch'

async function run(browser) {
  const ctx = await browser.newContext({ ignoreHTTPSErrors: true, serviceWorkers: 'block' })
  await ctx.route('**/*', route => [origin, other].includes(new URL(route.request().url()).origin)
    ? route.continue() : route.abort())
  const page = await ctx.newPage()
  page.setDefaultTimeout(5000)
  const verifier = randomBytes(32).toString('base64url')
  const query = new URLSearchParams({
    response_type: 'code', client_id: 'test', redirect_uri: base + 'callback',
    state: randomBytes(32).toString('base64url'), scope: 'mail.read mail.draft mail.send',
    code_challenge_method: 'S256', code_challenge: createHash('sha256').update(verifier).digest('base64url')
  })
  stage = 'synthetic session'
  // The callback is an inert same-origin document outside the protocol handlers.
  await page.goto(base + 'callback')
  assert.equal(await page.evaluate(async () => (await fetch('mock-session', { method: 'POST' })).status), 204)
  const devices = base + 'client-web/devices'
  const authorize = base + 'oauth/authorize?' + query
  const failures = []
  async function submit(name, selector, expected, source = origin) {
    stage = name
    const [response] = await Promise.all([
      page.waitForResponse(r => r.request().method() === 'POST'),
      page.locator(selector).click()
    ])
    const headers = await response.request().allHeaders()
    const actual = headers.origin
    const referer = headers.referer
    const safe = !referer || referer === source + '/'
    console.log(name, response.status(), actual === origin ? 'same-origin' : actual === other ? 'cross-origin' : actual === 'null' ? 'null' : 'unexpected', safe ? 'no query' : 'unsafe referrer')
    if (actual !== source || response.status() !== expected || !safe ||
        (source === origin && referer !== origin + '/')) failures.push(name)
    return response
  }

  // Seed an independent grant using a neutral same-origin form so a broken
  // authorization page cannot mask failures of the send and revoke pages.
  stage = 'seed'
  const seed = await ctx.request.get(authorize)
  const id = (await seed.text()).match(/name="id" value="([^"]+)"/)[1]
  await Promise.all([
    page.waitForURL(base + 'callback?*', { waitUntil: 'commit' }),
    page.evaluate(id => {
      const form = document.createElement('form')
      form.method = 'post'
      form.action = 'client-web/decision'
      for (const [name, value] of [['id', id], ['account_id', 'a'], ['decision', 'allow'],
        ['scope', 'mail.read'], ['scope', 'mail.draft'], ['scope', 'mail.send']]) {
        const input = document.createElement('input')
        Object.assign(input, { name, value })
        form.append(input)
      }
      document.body.append(form)
      form.submit()
    }, id)
  ])
  const callback = new URL(page.url())
  assert.equal(callback.searchParams.get('state'), query.get('state'))
  const exchange = await ctx.request.post(base + 'oauth/token', { form: {
    grant_type: 'authorization_code', client_id: 'test', redirect_uri: base + 'callback',
    code_verifier: verifier, code: callback.searchParams.get('code')
  } })
  assert.equal(exchange.status(), 200)
  const grant = await exchange.json()
  const headers = { Authorization: 'Bearer ' + grant.access_token }
  const draft = await ctx.request.post(base + 'api/v1/drafts', {
    headers: { ...headers, 'Idempotency-Key': 'test-draft' },
    data: { account_id: 'a', identity_id: 'ia', to: ['reader@example.invalid'], cc: [], bcc: [], subject: 'demo', text: 'synthetic' }
  })
  assert.equal(draft.status(), 201)
  const draftID = (await draft.json()).id

  await page.goto(devices)
  const qr = await submit('pair', 'form[action="pair"] button', 200)
  if (qr.ok()) assert.equal(qr.headers()['content-type'], 'image/png')
  query.set('state', randomBytes(32).toString('base64url'))
  await page.goto(base + 'oauth/authorize?' + query)
  await page.check('[name=account_id]')
  await page.check('[value="mail.read"]')
  await submit('decision', 'button[value=allow]', 302)
  await page.goto(base + 'client-web/send?' + new URLSearchParams({ device_id: grant.device_id, draft_id: draftID }))
  await submit('confirm', 'button[value=allow]', 200)

  for (const source of ['null', other]) {
    await page.goto(source === other ? other : base + 'callback')
    await page.evaluate(({ base, source, device }) => {
      if (source === 'null') {
        const meta = document.createElement('meta')
        meta.name = 'referrer'
        meta.content = 'no-referrer'
        document.head.append(meta)
      }
      document.body.innerHTML = '<form method="post"><input name="device_id"><button>submit</button></form>'
      document.forms[0].action = base + 'client-web/revoke'
      document.forms[0].elements.device_id.value = device
    }, { base, source, device: grant.device_id })
    await submit('reject-' + (source === other ? 'cross' : 'null'), 'button', 403, source)
    assert.equal((await ctx.request.get(base + 'api/v1/accounts', { headers })).status(), 200)
  }
  await page.goto(devices)
  await submit('revoke', 'form[action="revoke"]:has(input[value="' + grant.device_id + '"]) button', 200)
  assert.deepEqual(failures, [])
  assert.equal((await ctx.request.get(base + 'api/v1/accounts', { headers })).status(), 401)
}

async function main() {
  const browser = await chromium.launch({
    executablePath: process.env.LETTERROOST_CHROMIUM,
    args: ['--no-proxy-server', '--disable-background-networking', '--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1']
  })
  try { await run(browser) } finally { await browser.close() }
}
main().catch(error => {
  console.log('Browser regression failed at', stage, error.name, error.stack?.match(/client_v1_browser.cjs:\d+/)?.[0])
  process.exitCode = 1
})
