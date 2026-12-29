import assert from "node:assert/strict"
import { readFileSync } from "node:fs"
import test from "node:test"
import vm from "node:vm"

const html = readFileSync(new URL("./usage.html", import.meta.url), "utf8")
function section(start, end) {
    const from = html.indexOf(start)
    const to = html.indexOf(end, from)
    assert.ok(from >= 0 && to > from, `Missing script section: ${start}`)
    return html.slice(from, to)
}

test('routing waits for the last blocking window or cooldown, not the first', () => {
    const ctx = vm.createContext({ leftOf: (w) => 100 - w.used_percent, reserveOf: (a, w) => a[w.kind] || 0 })
    vm.runInContext(section('function routingAvailability', 'function gaugeHtml'), ctx)
    const soon = '2026-11-19T20:10:00.000Z'
    const later = '2026-11-23T18:00:00.000Z'
    const now = Date.parse('2026-11-19T19:36:00Z')
    const weekly = { kind: 'weekly', used_percent: 100, resets_at: later }
    const five = { kind: 'five_hour', used_percent: 98, resets_at: soon }
    assert.equal(ctx.routingAvailability({ windows: [weekly, { ...five, used_percent: 0 }] }, now).until, later)
    assert.equal(ctx.routingAvailability({ windows: [weekly, five], five_hour: 10, status: 'cooldown', cooldown_until: soon }, now).until, later)
    assert.equal(ctx.routingAvailability({ windows: [five], five_hour: 10 }, now).until, soon)
    assert.equal(ctx.routingAvailability({ windows: [{ ...weekly, resets_at: null }, five], five_hour: 10 }, now).until, null)
    assert.equal(ctx.routingAvailability({ windows: [five] }, now).blocked, false)
})

test("usage breakdown switches dimensions, escapes labels, and marks partial costs", () => {
    const context = vm.createContext({
        nf: new Intl.NumberFormat("en"), pctFmt: new Intl.NumberFormat("en", { style: "percent" }),
        fmtTok: String, fmtUsd: (n) => `$${n.toFixed(2)}`, round: Math.round,
    })
    vm.runInContext(section("const $ =", "const round =") + section("// Cache writes with an unknown", "class Chart {") + section("function breakdownHtml", "function renderBreakdown"), context)
    const row = { project: "<Website>", auth_index: "account-1", provider: "claude", requests: 2, failed_requests: 1, total_tokens: 40, cost_usd: 1.2, cost_breakdown: {}, priced: false }
    const history = { totals: row, breakdown: { projects: [row], accounts: [row], project_accounts: [row] } }
    const providers = [{ provider: "claude", label: "Claude", accounts: [{ auth_index: "account-1", label: "<Personal>" }] }]
    const render = (mode) => context.breakdownHtml(history, mode, providers)
    assert.match(render("projects"), /&lt;Website&gt;/)
    assert.doesNotMatch(render("projects"), /Upstream account/)
    assert.match(render("accounts"), /&lt;Personal&gt;/)
    assert.doesNotMatch(render("accounts"), /<th scope="col">Project/)
    assert.match(render("project_accounts"), /&lt;Website&gt;.*&lt;Personal&gt;.*\$1.20.*partial/)
    assert.doesNotMatch(render("projects"), /min\./)
    Object.assign(row, { cost_max_usd: 3, assumed_cache_write_tokens: 10 })
    assert.match(render("projects"), /up to \$3\.00: 10 cache-write tokens[^>]*>min\./)
    const unknown = context.breakdownHtml({ breakdown: { project_accounts: [{}] } }, "project_accounts", [])
    assert.match(unknown, /Unassigned.*Unknown account.*Unpriced/)
})

// Exercise the embedded page's reset flow without a DOM or third-party runner.
const resetScript = [
    section("const $ =", "const round ="),
    section("// Claims whose outcome is unknown", "// ---------- API ----------"),
    section("const OUTCOMES =", "function providerHtml("),
    section("// ---------- Reset flow ----------", "// ---------- Edit mode ----------"),
].join("\n")

function harness({ storage = new Map(), locks = { request: async (_name, pick) => pick() }, randomUUID = () => "new-request-id" } = {}) {
    const calls = []
    const element = { addEventListener() {}, focus() {} }
    const context = vm.createContext({
        KEY_STORAGE: "key",
        API: "/v8/management/observability/usage",
        DEMO: false,
        loadPrefs: () => ({}),
        localStorage: { getItem: (key) => storage.get(key), setItem: (key, value) => storage.set(key, value) },
        navigator: { locks },
        window: { addEventListener() {} },
        document: { querySelector: () => element },
        resetPop: element,
        CSS: { escape: (value) => value },
        nf: new Intl.NumberFormat("en"),
        absShort: (value) => value,
        renderLimits() {},
        loadLimits: async () => {},
        api: async (path, init) => {
            calls.push({ path, body: JSON.parse(init.body) })
            return { outcome: "reset" }
        },
        crypto: { randomUUID },
    })
    vm.runInContext(resetScript, context)
    const page = vm.runInContext("({ state, resetChoice, resetOptions, resetButtonHtml, resetPopHtml, onLimitsClick, loadPending })", context)
    const account = {
        auth_index: "account-1", label: "person@example.com", disabled: false,
        resets_observed_at: new Date().toISOString(), resets_stale: false, resets_error: "",
        resets: {
            available: 3, next_credit_id: "session-grant",
            options: [
                { credit_id: "session-grant", reset_type: "session", clears: ["five_hour"], available: 2, expires_at: new Date(Date.now() + 3600000).toISOString(), label: "Session credit" },
                { credit_id: "weekly-grant", reset_type: "weekly", clears: ["seven_day"], available: 1, label: "Weekly credit" },
            ],
        },
    }
    const provider = { provider: "claude", label: "Claude", accounts: [account] }
    page.state.limits = { providers: [provider] }
    const click = (action, credit) => page.onLimitsClick({ target: { closest: () => ({ dataset: { action, id: account.auth_index, credit } }) } })
    const render = () => page.resetPopHtml(provider, [{ a: account, color: "#cc5824" }])
    return { page, account, storage, context, calls, click, render }
}

// Let the lock, API and refresh promises finish without wall-clock delays.
const settle = () => new Promise(setImmediate)

test("shows each reset type, scope, count and expiry, with escaped provider labels", () => {
    const h = harness()
    h.account.resets.options[1].label = '<img src=x onerror="alert(1)">'
    const markup = h.render()
    assert.match(markup, /5-hour reset/)
    assert.match(markup, /Weekly reset/)
    assert.match(markup, /Resets: 5-hour\./)
    assert.match(markup, /Resets: weekly\./)
    assert.match(markup, /2 left · expires/)
    assert.match(markup, /data-credit="weekly-grant"/)
    assert.match(markup, /&lt;img/)
    assert.doesNotMatch(markup, /<img/)
    assert.equal(h.page.resetChoice({}).detail, "Affected limits not reported.")
})

test("redeems the confirmed weekly grant instead of the suggested next session grant", async () => {
    const h = harness()
    h.click("reset-open", "weekly-grant")
    assert.equal(h.page.state.resetUi.get("account-1").creditId, "weekly-grant")
    assert.match(h.render(), /Use <b>Weekly reset<\/b>/)
    h.account.resets.options.reverse()
    h.account.resets.next_credit_id = "different-next-grant"
    h.click("reset-confirm")
    h.click("reset-confirm")
    await settle()
    assert.equal(h.calls.length, 1)
    assert.deepEqual(h.calls[0].body, { auth_index: "account-1", credit_id: "weekly-grant", request_id: "new-request-id" })
    assert.equal(h.page.loadPending().size, 0)
})

test("never substitutes another credit if the confirmed grant disappears or expires", async () => {
    for (const change of [
        (a) => { a.resets.options.pop() },
        (a) => { a.resets.options[1].expires_at = "2000-01-01T00:00:00Z" },
        (a) => { a.disabled = true },
    ]) {
        const h = harness()
        h.click("reset-open", "weekly-grant")
        change(h.account)
        h.click("reset-confirm")
        await settle()
        assert.equal(h.calls.length, 0)
        assert.equal(h.page.state.resetUi.get("account-1").code, "not_found")
    }
})

test("canceling a selection sends no redemption", async () => {
    const h = harness()
    h.click("reset-open", "weekly-grant")
    h.click("reset-cancel", "weekly-grant")
    await settle()
    assert.equal(h.calls.length, 0)
    assert.equal(h.page.state.resetUi.size, 0)
})

test("reset summaries distinguish unknown, fresh zero, stale inventory and read errors", () => {
    const h = harness()
    const summary = () => h.page.resetButtonHtml({ provider: "claude" }, [{ a: h.account }])
    assert.match(summary(), />3 resets</)
    h.account.resets_stale = true
    assert.match(summary(), /3 resets · stale/)
    assert.match(h.render(), /3 credits last known · stale/)
    h.account.resets_error = "Credit endpoint failed"
    assert.match(summary(), /3 resets · read error/)
    assert.match(h.render(), /Credit read error/)
    h.account.resets = null
    assert.match(summary(), /Reset read error/)
    h.account.resets_error = ""
    assert.match(summary(), /Resets unknown/)
    assert.match(h.render(), /Credits unknown/)
    h.account.resets = { available: 0, options: [] }
    h.account.resets_stale = false
    assert.match(summary(), /No resets/)
    assert.match(h.render(), /No credits/)
})

test("scoped windows show their own stale timestamp and accessible status", () => {
    const h = harness()
    Object.assign(h.context, { reserveOf: () => 0, paceAt: () => null, fmtPct: (value) => `${value}%`, round: (value) => value })
    vm.runInContext(section("const winKey =", "// Reserves exist") + section("function cellHtml(", "function accountHtml("), h.context)
    const cell = vm.runInContext("cellHtml", h.context)
    const markup = cell({}, { kind: "other", label: "Weekly · Fable", used_percent: 71, stale: true, observed_at: "original-probe-time" })
    assert.match(markup, /Weekly · Fable/)
    assert.match(markup, /role="status">Stale · read original-probe-time/)
    assert.match(markup, /aria-label="Weekly · Fable: 29% left, Stale/)
    assert.doesNotMatch(cell({}, { kind: "other", label: "Weekly · Fable", used_percent: 71, stale: false }), /Stale/)
})

test("stale credit inventory stays readable but cannot start a new claim", async () => {
    for (const change of [
        (a) => { a.resets_stale = true },
        (a) => { a.resets_error = "Credit endpoint failed" },
        (a) => { a.resets_observed_at = new Date(Date.now() - 6 * 60000).toISOString() },
        (a) => { a.resets_observed_at = null },
    ]) {
        const h = harness()
        change(h.account)
        assert.match(h.render(), /data-action="reset-open"[^>]* disabled/)
        assert.match(h.render(), /Weekly reset/)
        assert.equal(h.page.resetOptions(h.account).length, 0)
        h.click("reset-open", "weekly-grant")
        await settle()
        assert.equal(h.calls.length, 0)
        assert.equal(h.page.state.resetUi.size, 0)
    }
})

test("credits aging after confirmation block spending but not an original unresolved retry", async () => {
    const h = harness()
    h.click("reset-open", "weekly-grant")
    h.account.resets_stale = true
    assert.match(h.render(), /data-action="reset-confirm"[^>]* disabled/)
    h.click("reset-confirm")
    await settle()
    assert.equal(h.calls.length, 0)
    assert.equal(h.page.state.resetUi.get("account-1").code, "stale_credits")

    h.storage.set("cpa-usage-pending-claims", JSON.stringify({
        "account-1": { creditId: "weekly-grant", requestId: "original-request", at: Date.now(), choice: { label: "Weekly reset", detail: "Resets: weekly." } },
    }))
    h.account.resets = null
    h.account.resets_error = "Credit endpoint failed"
    h.click("reset-open", "session-grant")
    assert.match(h.render(), /Retry same credit/)
    h.click("reset-retry")
    await settle()
    assert.deepEqual(h.calls[0].body, { auth_index: "account-1", credit_id: "weekly-grant", request_id: "original-request" })
})

test("credits becoming stale while waiting for the cross-tab lock cannot create a claim", async () => {
    const lock = deferred()
    const h = harness({ locks: { request: (_name, change) => lock.promise.then(change) } })
    h.click("reset-open", "weekly-grant")
    h.click("reset-confirm")
    h.account.resets_stale = true
    lock.resolve()
    await settle()
    assert.equal(h.calls.length, 0)
    assert.equal(h.page.loadPending().size, 0)
    assert.equal(h.page.state.resetUi.get("account-1").code, "stale_credits")
})

test("unconfirmed retries retain the selected type, credit and request ID after reload", async () => {
    const h = harness()
    h.context.api = async (_path, init) => {
        h.calls.push(JSON.parse(init.body))
        throw { code: "unconfirmed", message: "Response lost" }
    }
    h.click("reset-open", "weekly-grant")
    h.click("reset-confirm")
    await settle()
    const claim = h.page.loadPending().get("account-1")
    assert.equal(claim.creditId, "weekly-grant")
    assert.equal(claim.choice.label, "Weekly reset")
    h.page.state.resetUi.clear()
    h.account.resets.options.pop()
    h.click("reset-open", "session-grant")
    assert.match(h.render(), /Weekly reset/)
    assert.match(h.render(), /Retry same credit/)
    h.click("reset-retry")
    await settle()
    assert.equal(h.calls.length, 2)
    assert.deepEqual(h.calls[1], h.calls[0])
})

test("a pending claim from another tab must be reviewed before a different grant is spent", async () => {
    const h = harness()
    h.click("reset-open", "weekly-grant")
    h.storage.set("cpa-usage-pending-claims", JSON.stringify({
        "account-1": { creditId: "session-grant", requestId: "previous-request", at: Date.now(), choice: { label: "5-hour reset", detail: "Resets: 5-hour." } },
    }))
    h.click("reset-confirm")
    await settle()
    assert.equal(h.calls.length, 0)
    assert.equal(h.page.state.resetUi.get("account-1").creditId, "session-grant")
    assert.match(h.render(), /Retry same credit/)
})

function sharedTabs() {
    const storage = new Map()
    let queue = Promise.resolve()
    let request = 0
    const locks = {
        request(_name, change) {
            const result = queue.then(change)
            queue = result.catch(() => {})
            return result
        },
    }
    const options = { storage, locks, randomUUID: () => `request-${++request}` }
    return { options, tab: () => harness(options) }
}

function deferred() {
    let resolve, reject
    const promise = new Promise((yes, no) => { resolve = yes; reject = no })
    return { promise, resolve, reject }
}

test("a delayed tab cannot clear a newer unresolved claim", async () => {
    const tabs = sharedTabs()
    const a = tabs.tab()
    const b = tabs.tab()
    const qA = deferred(), qB = deferred(), rA = deferred()
    a.context.api = (_path, init) => {
        a.calls.push(JSON.parse(init.body))
        return a.calls.length === 1 ? qA.promise : rA.promise
    }
    b.context.api = (_path, init) => {
        b.calls.push(JSON.parse(init.body))
        return qB.promise
    }

    a.click("reset-open", "session-grant")
    a.click("reset-confirm")
    await settle()
    b.click("reset-open", "session-grant")
    b.click("reset-retry")
    await settle()
    assert.deepEqual(a.calls[0], b.calls[0])

    qA.resolve({ outcome: "reset" })
    await settle()
    a.click("reset-open", "weekly-grant")
    a.click("reset-confirm")
    await settle()
    const newer = a.page.loadPending().get("account-1")
    assert.equal(newer.requestId, "request-2")
    assert.equal(newer.creditId, "weekly-grant")

    qB.resolve({ outcome: "reset" })
    await settle()
    assert.equal(b.page.loadPending().get("account-1").requestId, newer.requestId)
    assert.equal(b.page.state.resetUi.get("account-1").creditId, newer.creditId)

    rA.reject({ code: "unconfirmed", message: "Response lost" })
    await settle()
    const reloaded = tabs.tab()
    reloaded.click("reset-retry")
    await settle()
    assert.deepEqual(reloaded.calls[0].body, a.calls[1])
})

test("stale retries and dismissals cannot replace or hide a different pending claim", async () => {
    for (const action of ["reset-retry", "reset-dismiss"]) {
        const tabs = sharedTabs()
        const h = tabs.tab()
        h.page.state.resetUi.set("account-1", { phase: "done", code: "unconfirmed", creditId: "session-grant", requestId: "old-request" })
        h.storage.set("cpa-usage-pending-claims", JSON.stringify({
            "account-1": { creditId: "weekly-grant", requestId: "newer-request", at: Date.now() },
        }))
        h.click(action)
        await settle()
        assert.equal(h.calls.length, 0)
        const claim = h.page.loadPending().get("account-1")
        assert.equal(claim.requestId, "newer-request")
        assert.equal(claim.dismissed, undefined)
        assert.equal(h.page.state.resetUi.get("account-1").creditId, "weekly-grant")
    }
})

test("unresolved claims older than 24 hours keep their request ID across reloads", async () => {
    const storage = new Map([["cpa-usage-pending-claims", JSON.stringify({
        "account-1": { creditId: "session-grant", requestId: "week-old-request", at: Date.now() - 7 * 86400000 },
    })]])
    const h = harness({ storage })
    assert.equal(h.page.loadPending().get("account-1").requestId, "week-old-request")
    h.click("reset-open", "weekly-grant")
    assert.equal(h.page.state.resetUi.get("account-1").creditId, "session-grant")
    h.click("reset-retry")
    await settle()
    assert.equal(h.calls[0].body.request_id, "week-old-request")
    assert.equal(h.calls[0].body.credit_id, "session-grant")
})

for (const code of ["signed_out", "rate_limited"]) {
    test(`a retry's ${code} error cannot settle an earlier unknown redemption`, async () => {
        const h = harness({ randomUUID: () => "original-request" })
        h.context.api = async (_path, init) => {
            h.calls.push(JSON.parse(init.body))
            throw { code: h.calls.length === 1 ? "unconfirmed" : code, message: "Retry failed" }
        }
        h.click("reset-open", "session-grant")
        h.click("reset-confirm")
        await settle()
        h.click("reset-retry")
        await settle()
        assert.equal(h.page.loadPending().get("account-1").requestId, "original-request")
        assert.match(h.render(), /Retry same credit/)

        const reloaded = harness({ storage: h.storage })
        reloaded.click("reset-open", "weekly-grant")
        assert.equal(reloaded.page.state.resetUi.get("account-1").creditId, "session-grant")
        reloaded.click("reset-retry")
        await settle()
        assert.equal(reloaded.calls[0].body.request_id, "original-request")
        assert.equal(reloaded.calls[0].body.credit_id, "session-grant")
        assert.equal(reloaded.page.loadPending().size, 0)
    })
}

test("without Web Locks, reset options stay readable but spending and pending writes are blocked", async () => {
    const h = harness({ locks: null })
    assert.match(h.render(), /use HTTPS or localhost/)
    assert.match(h.render(), /data-action="reset-open"[^>]* disabled/)
    h.click("reset-open", "weekly-grant")
    assert.equal(h.page.state.resetUi.size, 0)

    const pending = JSON.stringify({ "account-1": { creditId: "session-grant", requestId: "unresolved-request" } })
    h.storage.set("cpa-usage-pending-claims", pending)
    h.page.state.resetUi.set("account-1", { phase: "confirm", creditId: "weekly-grant", choice: { label: "Weekly reset", detail: "Resets: weekly." } })
    h.click("reset-confirm")
    h.page.state.resetUi.set("account-1", { phase: "done", code: "unconfirmed", creditId: "session-grant", requestId: "unresolved-request" })
    assert.match(h.render(), /data-action="reset-retry"[^>]* disabled/)
    h.click("reset-retry")
    await settle()
    assert.equal(h.calls.length, 0)
    assert.equal(h.storage.get("cpa-usage-pending-claims"), pending)
    await h.click("reset-dismiss")
    assert.equal(h.storage.get("cpa-usage-pending-claims"), pending)
})

test('Claude gauges weight capacity, reserves and usage while account bars stay relative', () => {
    const ctx = vm.createContext({
        round: (x, n) => Number(x.toFixed(n)), esc: String, state: {},
        fmtPct: (x) => x + "%", pctParts: (x) => x + "%",
    })
    vm.runInContext(section("const winKey =", "function accountHtml"), ctx)
    for (const kind of ["five_hour", "weekly"]) {
        const window = { kind, label: kind }
        const row = (units, used_percent, disabled = false) => ({ a: {
            label: "Account", disabled, pro_units: { [kind]: units },
            windows: [{ ...window, used_percent }],
        } })
        const max = row(5, 20)
        const rows = [row(1, 80), max, row(5, 0, true), row(undefined, 20), row(5, null)]
        const gauge = () => ctx.gaugeHtml({ provider: "claude" }, window, rows)
        assert.match(gauge(), /420% (usable|left) of 600% Pro/)
        assert.match(gauge(), /180% used · 420% left<br>Pro-equivalent capacity/)
        assert.match(gauge(), /2 of 4 included/)
        max.a[kind === "weekly" ? "quota_weekly_remaining_percent" : "quota_5h_remaining_percent"] = 12
        assert.match(gauge(), /360% usable of 600% Pro, plus 60% kept in reserve/)
        const cell = ctx.cellHtml(max.a, max.a.windows[0], true)
        assert.match(cell, /20% used · 500% Pro limit/)
        assert.match(cell, /aria-valuenow="80"/)
        rows.splice(0, 2)
        assert.match(gauge(), /No known capacity and usage/)
    }
})

test("an account without a 5h limit is available without adding to the percentages", () => {
    const ctx = vm.createContext({
        round: (x, n) => Number(x.toFixed(n)), esc: String, state: {}, relTime: (x) => `at ${x}`, absTime: String, absShort: String,
        fmtPct: (x) => x + "%", pctParts: (x) => x + "%",
    })
    vm.runInContext(section("const winKey =", "const OUTCOMES ="), ctx)
    const soon = new Date(Date.now() + 3600000).toISOString()
    const later = new Date(Date.now() + 7200000).toISOString()
    const five = { kind: "five_hour", label: "5h" }
    const weekly = { kind: "weekly", label: "Weekly" }
    const pro = () => ({ auth_index: "pro", label: "Pro", status: "ok", pro_units: { five_hour: 1, weekly: 1 }, quota_5h_remaining_percent: 50,
        windows: [{ ...five, used_percent: 56, resets_at: soon }, { ...weekly, used_percent: 0 }] })
    const ultra = (change = {}) => ({ auth_index: "ultra", label: "Ultra", status: "ok", pro_units: { weekly: 10 }, unlimited_windows: ["five_hour"],
        windows: [{ ...weekly, used_percent: 0, resets_at: later }], ...change })
    const gauge = (w, ...accounts) => ctx.gaugeHtml({ provider: "claude", label: "Claude" }, w, accounts.map((a) => ({ a })))
    const cell = (a) => ctx.accountHtml({ a }, [five, weekly], false, 2, "", { provider: "claude" })

    const pool = gauge(five, pro(), ultra())
    assert.match(pool, /No limit<\/div><div class="g-cap">0% of 100% Pro</)
    assert.match(pool, /\+44% reserved/)
    assert.match(pool, /1 available, no 5h limit/)
    assert.doesNotMatch(pool, /included|blocked|class="g-val full"/)
    assert.match(gauge(weekly, pro(), ultra()), /1100% left of 1100% Pro/)
    assert.match(cell(ultra()), /No 5h limit/)

    // Its weekly window, weekly reserve or a cooldown makes it unavailable.
    for (const change of [
        { windows: [{ ...weekly, used_percent: 100, resets_at: later }] },
        { windows: [{ ...weekly, used_percent: 80, resets_at: later }], quota_weekly_remaining_percent: 20 },
        { status: "cooldown", cooldown_until: later },
    ]) {
        const blocked = gauge(five, pro(), ultra(change))
        assert.match(blocked, /class="g-val full">0%/)
        assert.match(blocked, /1 blocked, no 5h limit/)
        assert.doesNotMatch(blocked, /No limit<|available, no/)
        assert.match(gauge(five, ultra(change)), /1 blocked, no 5h limit.*Usable/)
    }
    assert.match(gauge(five, ultra()), /1 available, no 5h limit/)
    assert.doesNotMatch(gauge(five, pro(), ultra({ disabled: true })), /no 5h limit/)

    // A failed read is missing data, not a missing limit.
    const failed = ultra({ unlimited_windows: undefined, error: "Read failed" })
    assert.match(cell(failed), /No data/)
    assert.match(gauge(five, pro(), failed), /class="g-val full">0%[^]*1 of 2 included/)

    // An unverified account's temporary limit shows its percentage only.
    const unverified = ultra({ unlimited_windows: undefined, windows: [{ ...five, used_percent: 30 }, { ...weekly, used_percent: 0 }] })
    assert.match(cell(unverified), /70%<\/b> left[^]*30% used · capacity unknown/)
    assert.match(gauge(five, pro(), unverified), /of 100% Pro[^]*1 of 2 included/)
})

test("a gap in the data never looks like an hour without use", () => {
    const context = vm.createContext({
        nf: new Intl.NumberFormat("en"), fmtTok: String, fmtUsd: (n) => `$${n.toFixed(2)}`, absShort: (iso) => iso.slice(11, 16),
    })
    vm.runInContext(section("const $ =", "const round =") + section("// ---------- Data coverage", "class Chart {") + ";this.hatched = coverageHatched; this.incomplete = incomplete", context)
    const { coverageNote, coverageNoticesHtml, costRangeNote, hatched, incomplete } = context

    assert.equal(coverageNote(undefined, true), "")
    assert.match(coverageNote({ status: "missing", seconds: 3000 }, true), /missing: not recorded for 50 min/)
    assert.match(coverageNote({ status: "recovered", seconds: 60 }), /other clients/)
    assert.equal(coverageNote({ status: "offline", seconds: 12 }), "")
    assert.match(coverageNote({ status: "offline", seconds: 600 }), /off for 10 min/)
    assert.ok(!incomplete({ status: "offline", seconds: 12 }) && incomplete({ status: "offline", seconds: 600 }) && !incomplete(undefined))
    assert.match(coverageNote({ status: "untracked", seconds: 3600 }, true), /may be missing/)
    assert.equal(coverageNote({ status: "untracked", seconds: 3600 }, false), "")
    assert.ok(hatched({ status: "missing" }) && hatched({ status: "unsaved" }) && !hatched({ status: "offline" }) && !hatched(undefined))

    assert.equal(coverageNoticesHtml({ health: { status: "ok" }, gaps: [{ status: "offline" }] }), "")
    const failing = coverageNoticesHtml({
        health: { status: "not_saving", saved_through: "2026-12-28T08:10:00Z", buffered_requests: 1950, error: "<readonly>" },
        gaps: [{ status: "missing", from: "2026-12-28T08:10:00Z", to: "2026-12-28T23:40:00Z" }, { status: "missing", from: "2026-12-29T01:00:00Z", to: "2026-12-29T01:05:00Z" }],
    })
    assert.match(failing, /not been saved since 08:10. 1,950 requests are only in memory/)
    assert.match(failing, /&lt;readonly&gt;/)
    assert.match(failing, /missing for 15 h 35 min in this range, in 2 periods. The longest is 08:10 to 23:40/)
    assert.match(coverageNoticesHtml({ health: { status: "not_saving", saved_through: "2026-12-28T08:10:00Z", buffered_requests: 2, fallback_through: "2026-12-28T09:30:00Z" } }), /2 requests are in memory, with a copy in the fallback file up to 09:30/)
    assert.match(coverageNoticesHtml({ health: { status: "not_saving", saved_through: "2026-12-28T08:10:00Z", buffered_requests: 0 } }), /New usage will be kept in memory/)

    assert.equal(costRangeNote({ cost_usd: 5, cost_max_usd: 5, assumed_cache_write_tokens: 0 }), "")
    assert.equal(costRangeNote({ cost_usd: 5, cost_max_usd: 8, assumed_cache_write_tokens: 100 }), "up to $8.00: 100 cache-write tokens have no known lifetime or 1-hour price")
})
