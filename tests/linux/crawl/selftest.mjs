// The logic of lib.mjs and the shape of the files next to it: `node --test tests/linux/crawl/selftest.mjs`.
// It needs no variables, no browser and no node: run it after changing anything in this directory.
import assert from 'node:assert/strict'
import { execFileSync, spawn } from 'node:child_process'
import { existsSync, mkdirSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { dirname, join } from 'node:path'
import http from 'node:http'
import test from 'node:test'
import { fileURLToPath } from 'node:url'

import {
  Allowlist, DOM_ORACLES, domFindings, expandRoutes, failures, fillRoute, globRegExp, guardNote, guardVerdict, hostKind,
  isReadOnlyGraphQL, isReadOnlySQL, judgeResponse, newShapes, noiseMatch, opRegExp, pagesOf, pairedLeftover, readJSON,
  routeParams, safeToClick, splitSQL, sqlOfLogCall, sqlShape, stateVisits, summaryMarkdown,
} from './lib.mjs'
import { awake, createBranch, Node, redact, Stop, totp, waitBranch, waitFor } from './node.mjs'
import { REF, startStandin } from './standin.mjs'

const HERE = dirname(fileURLToPath(import.meta.url))

test('route parameters and filling', () => {
  assert.deepEqual(routeParams('/project/[ref]/functions/[functionSlug]/code'), [{ name: 'ref', catchAll: false }, { name: 'functionSlug', catchAll: false }])
  assert.deepEqual(routeParams('/org/_/[[...routeSlug]]'), [{ name: 'routeSlug', catchAll: true }])
  assert.equal(fillRoute('/project/[ref]/editor/[id]', { ref: 'abc', id: '12' }), '/project/abc/editor/12')
  assert.equal(fillRoute('/org/_/[[...routeSlug]]', { routeSlug: '' }), '/org/_')
  assert.equal(fillRoute('/org/_/[[...routeSlug]]', { routeSlug: 'general/x' }), '/org/_/general/x')
  assert.throws(() => fillRoute('/a/[x]', {}), /no value for \[x\]/)
  assert.ok(globRegExp('/integrations/vercel/*').test('/integrations/vercel/[slug]/marketplace/choose-project'))
  assert.ok(!globRegExp('/org/[slug]/billing').test('/org/[slug]/billing/x'))
})

test('pages of a routes manifest', () => {
  const m = { staticRoutes: [{ page: '/organizations' }, { page: '/_error' }, { page: '/api/x' }], dynamicRoutes: [{ page: '/project/[ref]' }, { page: '/organizations' }] }
  assert.deepEqual(pagesOf(m), ['/organizations', '/project/[ref]'])
})

test('expanding routes with fixtures', () => {
  const fixtures = {
    orgs: ['default', 'second'],
    projects: { A: 'aaaaaaaaaaaaaaaaaaaa', B: 'bbbbbbbbbbbbbbbbbbbb' },
    byRef: { aaaaaaaaaaaaaaaaaaaa: { tables: ['7'], functions: ['hello'] }, bbbbbbbbbbbbbbbbbbbb: { functions: ['hello'] } },
    global: {},
  }
  const rules = {
    defaults: { functionSlug: 'functions' },
    params: [{ route: '/project/[ref]/editor/[id]', param: 'id', from: 'tables' }],
    skip: [{ route: '/stripe-*', reason: 'hosted' }],
    hidden: [{ route: '/org/[slug]/billing', feature: 'billing:all' }],
    refs: { '/project/[ref]/merge': ['B'] },
    catchAll: { '/org/_/[[...routeSlug]]': ['', 'general'] },
  }
  const pages = ['/organizations', '/org/[slug]/billing', '/org/_/[[...routeSlug]]', '/project/[ref]', '/project/[ref]/editor/[id]', '/project/[ref]/functions/[functionSlug]', '/project/[ref]/merge', '/stripe-atlas', '/project/[ref]/storage/files/buckets/[bucketId]']
  const r = expandRoutes(pages, rules, fixtures)
  const urls = r.visits.map((v) => v.url)
  assert.deepEqual(urls.filter((u) => u.startsWith('/org/')), ['/org/default/billing', '/org/second/billing', '/org/_', '/org/_/general'])
  assert.equal(r.visits.find((v) => v.url === '/org/default/billing').informational, 'billing:all')
  assert.ok(urls.includes('/project/aaaaaaaaaaaaaaaaaaaa/editor/7'))
  assert.ok(!urls.some((u) => u.startsWith('/project/bbbbbbbbbbbbbbbbbbbb/editor')), 'B has no tables: no visit, and not a failure as A has one')
  assert.deepEqual(urls.filter((u) => u.endsWith('/merge')), ['/project/bbbbbbbbbbbbbbbbbbbb/merge'])
  assert.equal(urls.filter((u) => u.includes('/functions/hello')).length, 2)
  assert.deepEqual(r.skipped.map((s) => s.route), ['/stripe-atlas'])
  assert.deepEqual(r.noFixture.map((n) => n.route), ['/project/[ref]/storage/files/buckets/[bucketId]'])
})

test('custom URLs and state visits', () => {
  const fixtures = { orgs: ['default'], projects: { A: 'aaaaaaaaaaaaaaaaaaaa', B: 'bbbbbbbbbbbbbbbbbbbb', paused: 'pppppppppppppppppppp' }, byRef: {}, global: {} }
  const rules = { defaultRefs: ['A', 'B'], urls: [{ route: '/project/[ref]/integrations/[id]', urls: ['/project/{ref}/integrations/cron'] }], states: { routes: ['/project/[ref]'], projects: ['paused', 'idle'] } }
  const r = expandRoutes(['/project/[ref]/integrations/[id]'], rules, fixtures)
  assert.deepEqual(r.visits.map((v) => v.url), ['/project/aaaaaaaaaaaaaaaaaaaa/integrations/cron', '/project/bbbbbbbbbbbbbbbbbbbb/integrations/cron'])
  const s = stateVisits(rules, fixtures)
  assert.deepEqual(s.visits.map((v) => v.url), ['/project/pppppppppppppppppppp'])
  assert.deepEqual(s.missing, ['idle'])
})

test('the allow-list matches by method, template and status, and tracks what it saw', () => {
  const allow = new Allowlist({
    stubs: [{ op: 'GET /platform/notifications', reach: 'crawl', reason: 'a' }, { op: 'GET /platform/projects/{ref}/api/rest', reach: 'static', reason: 'b' }],
    statuses: [{ op: 'GET /v1/projects/{ref}/ssl-enforcement', status: 400, reach: 'crawl', reason: 'c' }, { op: '* /auth/v1/user', status: 401, reach: 'static', reason: 'd' }],
    dom: [{ route: '/project/[ref]/logs/*', text: 'Error fetching', reach: 'crawl', reason: 'e' }],
  })
  assert.ok(allow.stub('GET', '/platform/notifications'))
  assert.equal(allow.stub('POST', '/platform/notifications'), null)
  assert.ok(allow.stub('HEAD', '/platform/projects/abcdefghijklmnopqrst/api/rest'), 'a HEAD is answered by the GET route')
  assert.equal(allow.stub('GET', '/platform/projects/a/b/api/rest'), null, 'a segment does not cross a slash')
  assert.ok(allow.status('GET', '/v1/projects/abcdefghijklmnopqrst/ssl-enforcement', 400))
  assert.equal(allow.status('GET', '/v1/projects/abcdefghijklmnopqrst/ssl-enforcement', 404), null)
  assert.ok(allow.status('PATCH', '/auth/v1/user', 401), 'a star method matches any')
  assert.deepEqual(allow.unseen(), { stubs: [], statuses: [], dom: ['/project/[ref]/logs/* "Error fetching"'] })
  assert.deepEqual(allow.seenStatic().stubs, ['GET /platform/projects/{ref}/api/rest'])
  assert.ok(allow.domText('/project/[ref]/logs/edge-logs', 'Error fetching'))
  assert.deepEqual(allow.unseen().dom, [])
})

test('a dom entry that the run has not seen is pending for the routes it covers, until a page shows it', () => {
  const allow = new Allowlist({
    dom: [
      { route: '/project/[ref]/observability/api-overview', text: 'Failed to', reach: 'crawl', reason: 'a' },
      { route: '/project/[ref]/auth/audit-logs', text: 'Error fetching', reach: 'static', reason: 'b' },
    ],
  })
  assert.deepEqual(allow.pendingDom('/project/[ref]/observability/api-overview').map((e) => e.text), ['Failed to'])
  assert.deepEqual(allow.pendingDom('/project/[ref]/observability/storage'), [], 'another route')
  assert.deepEqual(allow.pendingDom('/project/[ref]/auth/audit-logs'), [], 'a static entry is never waited for')
  domFindings('/project/[ref]/observability/api-overview', 'Failed to retrieve total requests', allow)
  assert.deepEqual(allow.pendingDom('/project/[ref]/observability/api-overview'), [], 'seen once, nothing to wait for')
})

test('judging a response', () => {
  const allow = new Allowlist({
    stubs: [{ op: 'GET /platform/notifications', reach: 'crawl', reason: 'known stub' }],
    statuses: [{ op: 'GET /v1/projects/{ref}/ssl-enforcement', status: 400, reach: 'crawl', reason: 'refusal' }],
  })
  const d = 'supavise.test'
  assert.equal(hostKind('api.supavise.test', d), 'api')
  assert.equal(hostKind('abc.api.supavise.test', d), 'project')
  assert.equal(hostKind('studio.supavise.test', d), 'studio')
  assert.equal(hostKind('cdn.example.com', d), 'external')
  const j = (r) => judgeResponse({ host: 'api.supavise.test', method: 'GET', stub: false, status: 200, ...r }, d, allow)
  assert.deepEqual(j({ path: '/platform/projects' }), [])
  assert.equal(j({ path: '/platform/notifications', stub: true })[0].allowed, true)
  assert.equal(j({ path: '/platform/other', stub: true })[0].allowed, false)
  assert.equal(j({ path: '/v1/projects/abcdefghijklmnopqrst/ssl-enforcement', status: 400 })[0].allowed, true)
  assert.equal(j({ path: '/v1/projects/abcdefghijklmnopqrst/health', status: 404 })[0].allowed, false)
  assert.equal(j({ path: '/platform/projects', status: 500 })[0].kind, '5xx')
  assert.equal(j({ path: '/platform/projects', status: 500 })[0].allowed, false)
  // an honest 5xx that "statuses" lists is allowed, by route and status only
  const withFive = new Allowlist({ statuses: [{ op: 'POST /platform/pg-meta/{ref}/query', status: 503, reach: 'static', reason: 'not ready yet' }] })
  const five = (status, path = '/platform/pg-meta/abcdefghijklmnopqrst/query') => judgeResponse({ host: 'api.supavise.test', method: 'POST', stub: false, status, path }, d, withFive)
  assert.deepEqual(five(503).map((x) => [x.kind, x.allowed]), [['5xx', true]])
  assert.deepEqual(five(500).map((x) => [x.kind, x.allowed]), [['5xx', false]])
  assert.deepEqual(five(503, '/platform/projects').map((x) => [x.kind, x.allowed]), [['5xx', false]])
  assert.deepEqual(judgeResponse({ host: 'cdn.example.com', method: 'GET', path: '/x', status: 500, stub: false }, d, allow), [])
  // a stub header on a project host is not the Management API's business
  assert.deepEqual(judgeResponse({ host: 'a.api.supavise.test', method: 'GET', path: '/rest/v1/', status: 200, stub: true }, d, allow), [])
})

test('console noise', () => {
  const noise = [{ pattern: '[Uu]sercentrics', reason: 'x' }, { pattern: '^Minified React error #418', reason: 'y' }]
  assert.ok(noiseMatch(noise, 'Failed to load https://app.usercentrics.eu/x'))
  assert.ok(noiseMatch(noise, 'Failed to initialize Usercentrics: TypeError: Failed to fetch'), 'the name is written with a capital in the line')
  assert.ok(noiseMatch(noise, 'Minified React error #418; visit'))
  assert.equal(noiseMatch(noise, 'TypeError: x is not a function'), null)
})

test('noise that names a page, a blocked host or a partner line', () => {
  const list = [
    { pattern: '^Minified React error #418', onPage: '^/(?:sign-in|sign-up)(?:-[a-z]+)?/?$', reason: 'badge' },
    { pattern: '^Failed to load Stripe\\.js', blockedHost: 'js.stripe.com', reason: 'sandbox' },
    { pattern: '^Sentry failed', blockedHost: ['a.example', 'b.example'], reason: 'sandbox' },
    { pattern: '^Event$', with: 'Usercentrics', reason: 'pair' },
  ]
  const hit = (text, ctx) => noiseMatch(list, text, ctx)?.reason ?? null
  assert.equal(hit('Minified React error #418; visit', { pathname: '/sign-in' }), 'badge')
  assert.equal(hit('Minified React error #418; visit', { pathname: '/sign-in-sso' }), 'badge')
  assert.equal(hit('Minified React error #418; visit', { pathname: '/project/x' }), null, 'the same error elsewhere is a finding')
  assert.equal(hit('Minified React error #418; visit', {}), null, 'no page known')
  assert.equal(hit('Failed to load Stripe.js', { blocked: new Set(['js.stripe.com']) }), 'sandbox')
  assert.equal(hit('Failed to load Stripe.js', { blocked: new Set(['other.example']) }), null, 'the host was not blocked in this run')
  assert.equal(hit('Failed to load Stripe.js', {}), null)
  assert.equal(hit('Sentry failed: x', { blocked: new Set(['b.example']) }), 'sandbox')
  // a partner line matches; whether it counts is decided against the console lines of the record
  const pair = noiseMatch(list, 'Event')
  assert.equal(pair.with, 'Usercentrics')
  const ev = (text) => ({ entry: pair, text })
  assert.deepEqual(pairedLeftover([ev('Event')], ['Failed to initialize Usercentrics']), [])
  assert.equal(pairedLeftover([ev('Event')], []).length, 1)
  assert.equal(pairedLeftover([ev('Event'), ev('Event')], ['Usercentrics']).length, 1, 'one console line pairs with one page error')
  assert.equal(pairedLeftover([ev('Event')], ['something else']).length, 1)
})

test('a plain-object rejection is noise only when it is the cancelation of useMonaco()', () => {
  const noise = readJSON(join(HERE, 'noise.json'))
  const cancel = '[crawl] unhandled rejection with a plain object: {"type":"cancelation","msg":"operation is manually canceled"}'
  const other = '[crawl] unhandled rejection with a plain object: {"code":"x"}'
  const pair = noiseMatch(noise.pageerror, 'Object')
  assert.ok(pair?.with, 'the page error Object counts only together with a console line')
  assert.ok(noiseMatch(noise.console, cancel))
  assert.equal(noiseMatch(noise.console, other), null, 'any other plain object stays a console finding')
  assert.deepEqual(pairedLeftover([{ entry: pair, text: 'Object' }], [cancel]), [])
  assert.equal(pairedLeftover([{ entry: pair, text: 'Object' }], []).length, 1, 'an Object that nothing explains is a finding')
  assert.equal(noiseMatch(noise.pageerror, 'Object (a more precise message)'), null)
})

test('page text oracles', () => {
  const allow = new Allowlist({ dom: [{ route: '/project/[ref]/logs/*', text: 'Error fetching', reach: 'crawl', reason: 'no log store' }] })
  assert.deepEqual(domFindings('/x', 'All good. Rows: 12', allow), [])
  const f = domFindings('/project/[ref]/logs/edge-logs', 'Error fetching logs. Failed to load. NaN%', allow)
  assert.deepEqual(f.map((x) => [x.text, x.allowed]), [['Failed to', false], ['Error fetching', true], ['NaN', false]])
  assert.deepEqual(domFindings('/x', 'Nancy and banana', allow), [], 'NaN is a word of its own')
  assert.ok(DOM_ORACLES.includes('OPENAI_API_KEY'))
})

test('the log queries of the dashboard: which calls carry one, and which are not in the engine corpus', () => {
  const url = (p) => new URL(`http://api.supavise.test${p}`)
  assert.equal(sqlOfLogCall('GET', url('/platform/projects/abc/analytics/endpoints/logs.all.otel?sql=select%201'), null), 'select 1')
  assert.equal(sqlOfLogCall('POST', url('/v1/projects/abc/analytics/endpoints/logs'), '{"sql":"select 2"}'), 'select 2')
  assert.equal(sqlOfLogCall('GET', url('/platform/projects/abc/analytics/endpoints/logs.all?sql=select%201'), null), null, 'logs.all is not answered')
  assert.equal(sqlOfLogCall('OPTIONS', url('/v1/projects/abc/analytics/endpoints/logs'), null), null)
  assert.equal(sqlOfLogCall('POST', url('/v1/projects/abc/analytics/endpoints/logs'), 'not json'), null)
  assert.equal(
    sqlShape("-- Logs Preview Query\nSELECT id FROM logs\nWHERE source = 'edge_logs' AND x IN ('a', 'it''s') LIMIT 100"),
    'select id from logs where source = ? and x in (?) limit ?',
  )
  assert.equal(sqlShape("select 'a -- not a comment' from logs"), 'select ? from logs')
  const corpus = [{ sql: "select id from logs where source = 'edge_logs'" }]
  const got = newShapes([{ sql: "SELECT id FROM logs WHERE source = 'auth_logs'" }, { sql: 'select 1 from logs' }, { sql: 'select 2 from logs' }], corpus)
  assert.deepEqual(got.map((q) => q.sql), ['select 1 from logs'])
})

test('read-only SQL', () => {
  for (const q of ['select 1', ' SELECT * from t', 'with a as (select 1) select * from a', 'explain select 1', 'show server_version', '/* c */ select 1 -- x', "select 'delete me' as s", 'table foo'])
    assert.equal(isReadOnlySQL(q), true, q)
  for (const q of ['delete from t', 'insert into t values (1)', 'select 1; drop table t', 'with d as (delete from t returning *) select * from d', 'create table x()', 'select set_config(\'a\',\'b\',false); set a=1', 'explain analyze delete from t', 'grant all on t to x', '', null])
    assert.equal(isReadOnlySQL(q), false, String(q))
})

test('read-only SQL: what Studio puts around a read', () => {
  // the statements that the reports, the advisors, the queue metrics, the row counts and the migrations list send
  const reads = [
    '-- reports-query-performance-unified\nset search_path to public, extensions;\n\n-- c\nwith g as (select 1) select * from g',
    "set local search_path = ''; ( with fk as (select 1) select * from fk ) union all ( with x as (select 2) select * from x )",
    "set local statement_timeout = '1s'; SELECT COUNT(*) AS row_count FROM pgmq.q_x;",
    "set search_path to public, extensions; select * from index_advisor('select 1');",
    "set session lock_timeout = '2s'; select 1",
    `CREATE OR REPLACE FUNCTION pg_temp.count_estimate(query text) RETURNS integer LANGUAGE plpgsql AS $$
     DECLARE plan jsonb;
     BEGIN EXECUTE 'EXPLAIN (FORMAT JSON)' || query INTO plan; RETURN plan->0->'Plan'->'Plan Rows'; END;
     $$;
     select pg_temp.count_estimate('select 1')`,
    "drop type if exists pg_temp.t cascade; create type pg_temp.t as enum ('A','B'); select 1",
    `do $$ declare m text; begin if pg_catalog.to_regclass('supabase_migrations.schema_migrations') is not null then
       select coalesce(pg_catalog.jsonb_agg(pg_catalog.to_jsonb(sm)), '[]'::pg_catalog.jsonb)::text into m from supabase_migrations.schema_migrations sm;
       else m := '[]'; end if; perform pg_catalog.set_config('supabase.studio_migrations', m, true); end $$;
     select 1`,
    'select 1; select 2',
    "select $a$ ; drop table t; $a$",
  ]
  for (const q of reads) assert.equal(isReadOnlySQL(q), true, q)
  const writes = [
    'select * into t2 from t',
    'set role postgres; select 1',
    'set search_path to public; drop table t',
    'set search_path to (select 1)',
    "set session_authorization x; select 1",
    "do $$ begin delete from t; end $$",
    "do $$ begin perform pg_terminate_backend(1); end $$",
    "do $$ begin execute 'delete from t'; end $$; select 1",
    "do $$ begin perform set_config('a', 'b', true); end $$; drop table t",
    "create or replace function pg_temp.f() returns int language plpgsql as $$ begin delete from t; return 1; end $$",
    "create or replace function public.f() returns int language sql as $$ select 1 $$",
    "create or replace function pg_temp.f() returns int language sql set search_path = x as $$ select 1 $$",
    "create type pg_temp.t as enum ('a'); create table x()",
    "drop type if exists public.t",
    'select 1; delete from t',
    "select 'a' ; drop table t",
    'select 1 /* never closed',
    "select 'never closed",
    '  ; ',
    'begin; select 1; commit',
    'alter system set x = 1',
  ]
  for (const q of writes) assert.equal(isReadOnlySQL(q), false, q)
  // the pieces
  const st = splitSQL("set a to 'x;y'; /* ; */ select \"a;b\" -- ;\n; do $f$ ; $f$")
  assert.deepEqual(st.map((x) => x.code), ["set a to ''", 'select ""', 'do $$'])
  assert.deepEqual(st[2].bodies, [' ; '])
  assert.equal(splitSQL("select $1, 'it''s'")[0].code, "select $1, ''")
  assert.equal(splitSQL("select 'open"), null)
})

test('read-only GraphQL', () => {
  for (const q of ['query IntrospectionQuery { __schema { types { name } } }', '{ __typename }', 'query Q($x: Int) { items(first: $x) { edges { node { id } } } }', '# mutation in a comment\n{ a }', 'query { a(s: "mutation x") }'])
    assert.equal(isReadOnlyGraphQL(q), true, q)
  for (const q of ['mutation { deleteFromItemsCollection { affectedCount } }', 'query A { a } mutation B { b }', 'subscription { a }', '', '   ', null, 5])
    assert.equal(isReadOnlyGraphQL(q), false, String(q))
})

test('the mutation guard', () => {
  assert.equal(guardVerdict('GET', '/platform/projects', null), 'allow')
  assert.equal(guardVerdict('HEAD', '/platform/projects/x/api/rest', null), 'allow')
  assert.equal(guardVerdict('DELETE', '/platform/projects/x', null), 'abort')
  assert.equal(guardVerdict('PATCH', '/platform/projects/x', '{}'), 'abort')
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', JSON.stringify({ query: 'select 1' })), 'allow')
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', JSON.stringify({ query: 'drop table t' })), 'abort')
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', 'not json'), 'abort')
  assert.equal(guardVerdict('POST', '/platform/projects/x/api-keys/temporary', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/platform/projects/x/analytics/endpoints/logs.all', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/platform/telemetry/page', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/platform/storage/x/buckets/b/objects/list', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/platform/storage/x/buckets/b/objects/move', '{}'), 'abort')
  assert.equal(guardVerdict('POST', '/platform/profile/audit-login', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/v1/projects/x/branches', '{}'), 'abort')
  // the reports send a set before their select; the new-project form asks which Postgres versions there are
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', JSON.stringify({ query: 'set search_path to public, extensions;\nselect 1' })), 'allow')
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', JSON.stringify({ query: 'set role postgres; select 1' })), 'abort')
  assert.equal(guardVerdict('POST', '/platform/pg-meta/x/query', JSON.stringify({ query: 5 })), 'abort')
  assert.equal(guardVerdict('POST', '/platform/organizations/default/available-versions', '{}'), 'allow')
  assert.equal(guardVerdict('POST', '/platform/organizations/default/available-versions/x', '{}'), 'abort')
  // GraphiQL posts to the project's GraphQL endpoint: a query goes through, a mutation does not
  const gql = (query) => guardVerdict('POST', '/platform/projects/x/api/graphql', JSON.stringify({ query }))
  assert.equal(gql('query IntrospectionQuery { __schema { queryType { name } } }'), 'allow')
  assert.equal(gql('mutation { deleteFromItemsCollection(atMost: 1) { affectedCount } }'), 'abort')
  assert.equal(guardVerdict('POST', '/platform/projects/x/api/graphql', 'not json'), 'abort')
  assert.equal(guardVerdict('POST', '/platform/projects/x/api/rest', '{}'), 'abort')
})

test('what the guard records of an aborted call', () => {
  const body = JSON.stringify({ query: `-- reports\nselect   1 ${'x'.repeat(200)}` })
  const note = guardNote('POST', '/platform/pg-meta/x/query', body)
  assert.equal(note.length, 120)
  assert.ok(note.startsWith('-- reports select 1 xxx'), 'whitespace is folded')
  assert.equal(guardNote('POST', '/platform/projects/x/api/graphql', JSON.stringify({ query: 'mutation { a }' })), 'mutation { a }')
  assert.equal(guardNote('PUT', '/platform/projects/x/secrets', JSON.stringify({ query: 'secret' })), '', 'other bodies can hold secrets')
  assert.equal(guardNote('POST', '/platform/pg-meta/x/query', 'not json'), '')
})

test('the click deny list', () => {
  for (const l of ['Delete project', 'Remove member', 'Drop table', 'Reset password', 'Revoke', 'Pause project', 'Restart', 'Transfer project', 'Upgrade', 'Sign out', 'Disable', 'Empty bucket', 'Rotate key', 'Regenerate', 'Unlink', 'Merge branch', 'Deploy'])
    assert.equal(safeToClick(l), false, l)
  for (const l of ['Settings', 'Providers', 'Policies', 'Overview', 'Templates', ''])
    assert.equal(safeToClick(l), true, l)
})

test('failures and the summary', () => {
  const report = {
    pages: [
      { url: '/a', project: 'A', calls: 3, stubs: 1, n4xx: 0, n5xx: 0, pageErrors: 0, informational: null, findings: [{ kind: 'stub', op: 'GET /x', allowed: true }] },
      { url: '/b', project: 'A', calls: 1, stubs: 0, n4xx: 0, n5xx: 1, pageErrors: 0, informational: null, findings: [{ kind: '5xx', op: 'GET /y', allowed: false, detail: '500' }] },
      { url: '/c', project: null, calls: 1, stubs: 0, n4xx: 0, n5xx: 1, pageErrors: 0, informational: 'billing:all', findings: [{ kind: '5xx', op: 'GET /z', allowed: false }] },
    ],
    probes: [{ name: 'p1', ok: true, ms: 1000, findings: [{ kind: '4xx', op: 'GET /x', allowed: false, detail: '404' }] }, { name: 'p2', ok: false, ms: 2000, detail: 'nope' }, { name: 'p3', ok: null, ms: 0, detail: 'skipped' }],
    noFixture: [{ route: '/project/[ref]/x/[id]', params: ['id'] }],
    crashed: [{ where: "route pass, group 'A'", kind: 'crash', detail: 'sign-in timed out' }],
    allowlist: { unseen: { stubs: ['GET /platform/q'], statuses: [], dom: [] }, seenStatic: { stubs: ['GET /platform/w'], statuses: [], dom: [] } },
    totals: { calls: 5, stubs: 1, mutationAttempts: 0 },
    externals: [{ host: 'js.stripe.com', pages: ['/new', '/org/x', '/a', '/b'], documented: 'the sandbox' }, { host: 'cdn.example.invalid', pages: ['/x'], documented: null }],
  }
  const f = failures(report)
  assert.deepEqual(f.map((x) => x.kind), ['5xx', '4xx', 'probe', 'crash', 'no-fixture', 'unseen'])
  const md = summaryMarkdown(report)
  assert.match(md, /6 failure\(s\)/)
  assert.match(md, /\| p2 \| FAILED \|/)
  assert.match(md, /GET \/platform\/w/)
  assert.match(md, /\| js\.stripe\.com \| \/new, \/org\/x, \/a and 1 more \| yes \|/)
  assert.match(md, /\| cdn\.example\.invalid \| \/x \| \*\*no\*\* \|/, 'a blocked host that noise.json does not document stands out')
  assert.ok(!f.some((x) => /external|cdn\.example/.test(`${x.kind} ${x.detail}`)), 'an undocumented host is shown, not a failure')
})

// ---- the tracker (browser.mjs) with a page that is only an event source ----------------------------
// browser.mjs imports playwright-core (`npm ci --prefix tests/linux/crawl`); without it the test is skipped.
test('the tracker pairs a page error with its console line, scopes noise and blames the guard for what it aborted', async (t) => {
  let Tracker
  try {
    ;({ Tracker } = await import('./browser.mjs'))
  } catch (e) {
    if (e?.code !== 'ERR_MODULE_NOT_FOUND') throw e
    return t.skip('playwright-core is not installed')
  }
  const cfg = { domain: 'supavise.test' }
  const noise = {
    console: [{ pattern: '[Uu]sercentrics', reason: 'x' }, { pattern: '^Failed to send event to Sentry', blockedHost: 'sentry.hcaptcha.com', reason: 'y' }],
    pageerror: [
      { pattern: '^Event$', with: '[Uu]sercentrics', reason: 'z' },
      { pattern: '^Failed to load Stripe\\.js', blockedHost: 'js.stripe.com', reason: 'w' },
      { pattern: '^Minified React error #418', onPage: '^/sign-in$', reason: 'v' },
    ],
    requestfailed: [],
  }
  const tracker = new Tracker({ cfg, allow: new Allowlist({}), noise, callsFile: null })
  let url = 'http://studio.supavise.test/sign-in'
  const on = {}
  tracker.attach({ on: (ev, fn) => (on[ev] = fn), url: () => url })
  const consoleError = (text) => on.console({ type: () => 'error', text: () => text, location: () => ({ url: 'http://studio.supavise.test/_next/static/chunks/a.js' }) })
  const finding = (rec) => rec.findings.map((f) => `${f.kind}: ${f.op ?? ''}${f.detail}`)

  // the Usercentrics start fails: a console line and a page error that is the rejection, in either order
  let rec = tracker.begin('page 1')
  on.pageerror(new Error('Event'))
  consoleError('Failed to initialize Usercentrics: TypeError: Failed to fetch')
  tracker.finish()
  assert.deepEqual(finding(rec), [])
  assert.equal(rec.noise, 2)
  // a page error without such a console line stays a finding, and so does a second one
  rec = tracker.begin('page 2')
  on.pageerror(new Error('Event'))
  tracker.finish()
  assert.deepEqual(finding(rec), ['pageerror: Event'])
  rec = tracker.begin('page 3')
  consoleError('Failed to initialize Usercentrics: TypeError: Failed to fetch')
  on.pageerror(new Error('Event'))
  on.pageerror(new Error('Event'))
  tracker.finish()
  assert.deepEqual(finding(rec), ['pageerror: Event'])
  // beginning the next record settles the one before it
  rec = tracker.begin('page 4')
  on.pageerror(new Error('Event'))
  tracker.begin('page 5')
  assert.deepEqual(finding(rec), ['pageerror: Event'])

  // noise that depends on a host the crawl blocked
  rec = tracker.begin('page 6')
  on.pageerror(new Error('Failed to load Stripe.js'))
  consoleError('Failed to send event to Sentry {status: 0, body: TypeError: Failed to fetch}')
  assert.equal(finding(rec).length, 2, 'nothing was blocked yet')
  tracker.noteExternal('js.stripe.com')
  tracker.noteExternal('sentry.hcaptcha.com')
  rec = tracker.begin('page 7')
  tracker.noteExternal('js.stripe.com') // the request that the sandbox blocks again
  on.pageerror(new Error('Failed to load Stripe.js'))
  consoleError('Failed to send event to Sentry {status: 0, body: TypeError: Failed to fetch}')
  assert.deepEqual(finding(rec), [])
  assert.deepEqual([...tracker.externals.get('js.stripe.com')].sort(), ['page 6', 'page 7'])

  // noise that names a page
  rec = tracker.begin('page 8')
  on.pageerror(new Error('Minified React error #418; visit'))
  assert.deepEqual(finding(rec), [])
  url = 'http://studio.supavise.test/project/abc'
  on.pageerror(new Error('Minified React error #418; visit'))
  assert.equal(finding(rec).length, 1)

  // a call the guard aborts while the page loads is a finding of the guard; the "Failed to fetch" that follows is not Studio's
  const req = (method, body) => ({ method: () => method, postData: () => body })
  rec = tracker.begin('page 9')
  tracker.noteAbort(req('POST', JSON.stringify({ query: 'set role x;\nselect 1' })), '/platform/pg-meta/abc/query')
  tracker.noteAbort(req('POST', JSON.stringify({ query: 'set role x;\nselect 1' })), '/platform/pg-meta/abc/query') // a retry: the same finding
  consoleError('TypeError: Failed to fetch\n    at fetchHandler (chunks/a.js:1:1)')
  consoleError('TypeError: Failed to fetch\n    at fetchHandler (chunks/a.js:1:1)')
  consoleError('TypeError: Failed to fetch\n    at fetchHandler (chunks/a.js:1:1)')
  assert.deepEqual(rec.findings.map((f) => f.kind), ['guard', 'console.error'], 'two aborts explain two lines; the third is Studio\'s')
  assert.match(rec.findings[0].detail, /set role x; select 1$/)
  assert.equal(rec.findings[0].allowed, false)
  assert.deepEqual(tracker.mutationAttempts.map((m) => [m.method, m.path, m.query]), [['POST', '/platform/pg-meta/abc/query', 'set role x; select 1'], ['POST', '/platform/pg-meta/abc/query', 'set role x; select 1']])
  assert.equal(tracker.totals.mutationAttempts, 2)
  // once the safe clicks begin, an aborted call may be the change that a click started: recorded, not a finding
  rec = tracker.begin('page 10')
  rec.phase = 'click'
  tracker.noteAbort(req('DELETE'), '/platform/projects/abc')
  consoleError('TypeError: Failed to fetch')
  assert.deepEqual(rec.findings, [])
  assert.deepEqual(tracker.mutationAttempts.at(-1), { page: 'page 10', method: 'DELETE', path: '/platform/projects/abc' })
  // a "Failed to fetch" on a page the guard did not touch is Studio's
  rec = tracker.begin('page 11')
  consoleError('TypeError: Failed to fetch')
  assert.deepEqual(rec.findings.map((f) => f.kind), ['console.error'])
})

// ---- the files next to lib.mjs ----------------------------------------------------------------
test('allowlist.json, noise.json and routes.json are well formed', () => {
  const allow = new Allowlist(readJSON(join(HERE, 'allowlist.json')))
  assert.ok(allow.stubs.length > 100)
  for (const e of [...allow.stubs, ...allow.statuses]) {
    assert.match(e.op, /^(?:\*|GET|POST|PUT|PATCH|DELETE|HEAD) \//)
    assert.ok(opRegExp(e.path).test(e.path.replace(/\{[^}]*\}/g, 'abcdefghijklmnopqrst')), e.op)
    assert.ok(['crawl', 'static'].includes(e.reach), e.op)
    assert.ok(e.reason.split(/\s+/).length >= 3, e.op)
  }
  const noise = readJSON(join(HERE, 'noise.json'))
  const hosts = new Set(noise.externalHosts.map((x) => x.host))
  for (const x of noise.externalHosts) assert.ok(x.host && x.reason.split(/\s+/).length >= 5, `externalHosts ${x.host}`)
  for (const k of ['console', 'pageerror', 'requestfailed']) {
    assert.ok(Array.isArray(noise[k]), k)
    for (const n of noise[k]) {
      new RegExp(n.pattern)
      assert.ok(n.reason, `${k} ${n.pattern}`)
      if (n.onPage) new RegExp(n.onPage)
      if (n.with) {
        assert.equal(k, 'pageerror', `${n.pattern}: only a page error pairs with a console line`)
        const sample = n.with.replace(/\[Uu\]/g, 'U').replace(/\\(.)/g, '$1').replace(/^\^/, '')
        assert.ok(noiseMatch(noise.console, sample), `${n.pattern}: nothing in console noise matches "${n.with}"`)
      }
      for (const h of [].concat(n.blockedHost ?? [])) assert.ok(hosts.has(h), `${k} ${n.pattern}: ${h} is not in externalHosts`)
    }
  }
  // the lines the first full run saw, with the page and the run state they came with
  const seen = (list, text, ctx) => noiseMatch(noise[list], text, ctx)?.reason ?? null
  assert.ok(seen('console', 'Failed to initialize Usercentrics: TypeError: Failed to fetch'))
  assert.ok(seen('pageerror', 'Event'), 'the Usercentrics rejection (counted only with its console line)')
  assert.ok(seen('pageerror', 'Failed to load Stripe.js', { blocked: new Set(['js.stripe.com']) }))
  assert.equal(seen('pageerror', 'Failed to load Stripe.js', { blocked: new Set() }), null)
  assert.ok(seen('console', 'Failed to send event to Sentry {status: 0, body: TypeError: Failed to fetch}', { blocked: new Set(['sentry.hcaptcha.com']) }))
  assert.ok(seen('pageerror', 'Minified React error #418; visit https://react.dev/errors/418?args[]=HTML&args[]=', { pathname: '/sign-in' }))
  assert.equal(seen('pageerror', 'Minified React error #418; visit https://react.dev/errors/418', { pathname: '/project/abc' }), null)
  assert.equal(seen('pageerror', 'ChunkLoadError: Loading chunk 12 failed'), null)
  assert.equal(seen('pageerror', 'ErrorEvent'), null, 'the GraphiQL worker failure is not noise')
  const rules = readJSON(join(HERE, 'routes.json'))
  for (const s of [...rules.skip, ...rules.hidden]) globRegExp(s.route)
  for (const s of rules.skip) assert.ok(s.reason, s.route)
  for (const p of rules.params) assert.ok(p.param && p.from, p.route)
  assert.ok(existsSync(join(HERE, 'crawl.mjs')))
})

// ---- node.mjs -----------------------------------------------------------------------------------
test('TOTP matches the vectors of RFC 6238', () => {
  const secret = 'GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ' // the ASCII key 12345678901234567890
  assert.equal(totp(secret, 59_000), '287082')
  assert.equal(totp(secret, 1111111109_000), '081804')
  assert.equal(totp(secret, 1234567890_000), '005924')
})

test('the node client sends the Host header and the right bearer, and cuts secrets from errors', async () => {
  const seen = []
  const server = http.createServer((req, res) => {
    let body = ''
    req.on('data', (c) => (body += c))
    req.on('end', () => {
      seen.push({ method: req.method, url: req.url, host: req.headers.host, auth: req.headers.authorization, body })
      if (req.url.startsWith('/auth/v1/token')) return res.end(JSON.stringify({ access_token: 'eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.c2ln' }))
      if (req.url === '/v1/boom') return res.writeHead(500).end('{"message":"sbp_redactme0123456789abcdef failed"}')
      res.end('{"ok":true}')
    })
  })
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  try {
    const n = new Node({ domain: 'supavise.test', proxy: { host: '127.0.0.1', port: server.address().port }, owner: { email: 'o@example.com', password: 'p' }, owner_pat: 'sbp_pat' })
    assert.deepEqual((await n.api('GET', '/v1/projects')).json, { ok: true })
    assert.equal(seen[0].host, 'api.supavise.test')
    assert.equal(seen[0].auth, 'Bearer sbp_pat')
    await n.api('GET', '/platform/profile')
    assert.match(seen.at(-1).auth, /^Bearer eyJ/)
    assert.equal(seen.at(-2).url, '/auth/v1/token?grant_type=password')
    await assert.rejects(n.api('GET', '/v1/boom'), (e) => /500/.test(e.message) && !e.message.includes('0123456789abcdef'))
    assert.equal((await n.api('GET', '/v1/boom', undefined, { expect: [500] })).status, 500)
    assert.equal(n.hostOf('abc'), 'abc.api.supavise.test')
  } finally {
    server.close()
  }
  assert.ok(!redact('sb_secret_abcdefgh12345678').includes('12345678'))
})

test('waitFor returns the value, and says what it waited for on a timeout', async () => {
  let n = 0
  assert.equal(await waitFor('three', () => ++n >= 3 && 'done', { timeout: 2000, every: 5 }), 'done')
  await assert.rejects(waitFor('never', () => false, { timeout: 30, every: 5 }), /waiting for never/)
})

// ---- crawl.mjs against the stand-in ---------------------------------------------------------------------
// Needs a Chrome: CRAWL_STANDIN_CHROME=/path/to/chrome node --test tests/linux/crawl/selftest.mjs
const chrome = process.env.CRAWL_STANDIN_CHROME

async function crawlStandin(pages, { allowlist, extraRules = {} }) {
  const domain = 'supavise.test'
  const st = await startStandin({ domain })
  const dir = mkdtempSync(join(tmpdir(), 'crawl-standin-'))
  const w = (name, v) => {
    writeFileSync(join(dir, name), JSON.stringify(v))
    return join(dir, name)
  }
  const cfg = {
    domain, proxy: { host: '127.0.0.1', port: st.port }, owner: { email: 'o@example.com', password: 'pw' }, owner_pat: 'x', org: 'default', org2: 'second',
    out: join(dir, 'out'), chrome, probes: false,
    routes_manifest: w('routes-manifest.json', { staticRoutes: pages.filter((p) => !p.includes('[')).map((page) => ({ page })), dynamicRoutes: pages.filter((p) => p.includes('[')).map((page) => ({ page })) }),
    rules: w('routes.json', {
      defaultRefs: ['A'], anonymous: ['/sign-in'],
      expect: [{ route: '/project/[ref]', project: 'A', text: 'Project home', why: 'the toy page says so' }, { route: '/org/[slug]', text: 'crawl-a', match: { slug: '@org' }, why: 'the toy page says so' }],
      ...extraRules,
    }),
    allowlist: w('allowlist.json', allowlist),
    noise: w('noise.json', { console: [{ pattern: 'usercentrics', reason: 'noise' }], pageerror: [], requestfailed: [{ pattern: 'net::ERR_ABORTED', reason: 'navigation' }] }),
  }
  w('config.json', cfg)
  mkdirSync(cfg.out, { recursive: true })
  w('out/fixtures.json', { orgs: ['default'], projects: { A: REF }, byRef: {}, global: {}, unavailable: {} })
  try {
    const child = spawn(process.execPath, [join(HERE, 'crawl.mjs'), join(dir, 'config.json')], { stdio: ['ignore', 'ignore', 'pipe'] })
    let stderr = ''
    child.stderr.on('data', (d) => (stderr += d))
    const code = await new Promise((r) => child.on('exit', r))
    if (!existsSync(join(cfg.out, 'crawl-report.json'))) throw new Error(`crawl.mjs ended with ${code} and no report:\n${stderr.slice(-3000)}`)
    return { code, stderr, calls: st.calls, report: JSON.parse(readFileSync(join(cfg.out, 'crawl-report.json'), 'utf8')) }
  } finally {
    await st.close()
  }
}

test('crawl.mjs finds what it should in a dirty stand-in', { skip: !chrome && 'set CRAWL_STANDIN_CHROME to a Chrome executable', timeout: 280_000 }, async () => {
  const pages = ['/organizations', '/org/[slug]', '/project/[ref]', '/project/[ref]/tabs', '/project/[ref]/stubbed', '/project/[ref]/boom', '/project/[ref]/missing', '/project/[ref]/bad',
    '/project/[ref]/mutate', '/project/[ref]/guarded', '/project/[ref]/console', '/project/[ref]/throws', '/project/[ref]/external', '/sign-in']
  const r = await crawlStandin(pages, {
    allowlist: {
      stubs: [{ op: 'GET /platform/notifications', reach: 'crawl', reason: 'a known stub' }, { op: 'GET /platform/never', reach: 'crawl', reason: 'a stub nobody calls' }],
      statuses: [{ op: 'GET /platform/missing', status: 404, reach: 'crawl', reason: 'an honest refusal' }], dom: [],
    },
  })
  assert.equal(r.code, 1, r.stderr)
  const f = r.report.failures
  const has = (kind, re) => f.some((x) => x.kind === kind && re.test(`${x.where} ${x.op ?? ''} ${x.detail ?? ''} ${x.text ?? ''}`))
  assert.ok(has('stub', /\/platform\/stubbed/), 'a stub that is not listed')
  assert.ok(!has('stub', /notifications/), 'a listed stub is not a failure')
  assert.ok(has('5xx', /\/platform\/boom/), 'a 5xx')
  assert.ok(!has('4xx', /missing/), 'a listed refusal is not a failure')
  assert.ok(has('dom', /Failed to/), 'a dead-end text')
  assert.ok(has('console.error', /something broke/), 'a console error')
  assert.ok(!has('console.error', /usercentrics/), 'noise is not a failure')
  assert.ok(!has('console.error', /ERR_BLOCKED/), 'a blocked third party is not a failure')
  assert.ok(has('pageerror', /page exploded/), 'a page error')
  assert.ok(has('unseen', /\/platform\/never/), 'an allow-list entry that was never seen')
  assert.ok(!f.some((x) => x.kind === 'expect' || x.kind === 'signed-out' || x.kind === 'navigation'), `unexpected: ${JSON.stringify(f.filter((x) => ['expect', 'signed-out', 'navigation'].includes(x.kind)))}`)
  assert.ok(r.report.externalHosts.includes('cdn.example.invalid'))
  assert.deepEqual(r.report.mutationAttempts.map((m) => `${m.method} ${m.path}`).sort(), [`DELETE /platform/projects/${REF}`, 'POST /platform/pg-meta/x/query'])
  assert.equal(r.report.mutationAttempts.find((m) => m.method === 'POST').query, 'set role postgres; select 1', 'the head of the aborted query is recorded')
  // both aborts happen while the page loads: the guard fails, and what Studio logs about the aborted fetch is not blamed on Studio
  assert.ok(has('guard', /POST \/platform\/pg-meta\/x\/query.*set role postgres; select 1/), 'a read the guard aborted')
  assert.ok(has('guard', /DELETE \/platform\/projects/), 'a change at load')
  assert.ok(!has('console.error', /Failed to fetch/), 'the fetch the guard aborted is not a console error of the page')
  assert.ok(r.calls.some((c) => c.path === '/platform/clicked-tab'), 'a tab was clicked')
  assert.ok(!r.calls.some((c) => c.path === '/platform/clicked-delete'), 'a tab on the deny list was not clicked')
  assert.ok(r.calls.some((c) => c.path === '/platform/pg-meta/x/query'), 'a read-only POST went through the guard')
  assert.equal(r.report.pages.filter((p) => p.url.includes(REF)).length, 11)
})

test('crawl.mjs passes a clean stand-in', { skip: !chrome && 'set CRAWL_STANDIN_CHROME to a Chrome executable', timeout: 200_000 }, async () => {
  const r = await crawlStandin(['/organizations', '/org/[slug]', '/project/[ref]', '/project/[ref]/external', '/sign-in'], {
    allowlist: { stubs: [{ op: 'GET /platform/notifications', reach: 'crawl', reason: 'a known stub' }], statuses: [], dom: [] },
  })
  assert.equal(r.code, 0, r.stderr)
  assert.deepEqual(r.report.failures, [])
  assert.equal(r.report.allowlist.unseen.stubs.length, 0)
})

// ---- changes.sh ---------------------------------------------------------------------------------------------
test('changes.sh tells which parts a push touched, and runs on main whatever it touched', () => {
  const dir = mkdtempSync(join(tmpdir(), 'crawl-changes-'))
  const git = (...a) => execFileSync('git', ['-C', dir, '-c', 'user.name=t', '-c', 'user.email=t@example.com', ...a], { encoding: 'utf8' }).trim()
  const put = (f, c) => {
    const p = join(dir, f)
    mkdirSync(join(p, '..'), { recursive: true })
    writeFileSync(p, c)
    git('add', f)
  }
  git('init', '-q', '-b', 'main')
  put('README.md', 'a')
  git('commit', '-q', '-m', 'base')
  git('update-ref', 'refs/remotes/origin/main', 'HEAD')
  const run = (env) => {
    const out = execFileSync('bash', [join(HERE, 'changes.sh'), 'studio=^(studio/|internal/versions/)', 'api=^internal/(api|proxy)/'], { cwd: dir, env: { ...process.env, GITHUB_EVENT_NAME: 'push', ...env }, encoding: 'utf8' })
    return Object.fromEntries(out.trim().split('\n').map((l) => l.split('=')))
  }
  // the first push of a branch: against the merge base with main
  git('checkout', '-q', '-b', 'ws/x')
  put('internal/api/x.go', 'package api')
  git('commit', '-q', '-m', 'api')
  assert.deepEqual(run({ GITHUB_REF: 'refs/heads/ws/x', EVENT_BEFORE: '0'.repeat(40) }), { studio: 'false', api: 'true', always: 'false', run: 'true' })
  // a later push: the files since the old commit
  const before = git('rev-parse', 'HEAD')
  put('docs/a.md', 'x')
  git('commit', '-q', '-m', 'docs')
  assert.deepEqual(run({ GITHUB_REF: 'refs/heads/ws/x', EVENT_BEFORE: before }), { studio: 'false', api: 'false', always: 'false', run: 'false' })
  put('studio/PATCHSET', '4')
  git('commit', '-q', '-m', 'studio')
  assert.deepEqual(run({ GITHUB_REF: 'refs/heads/ws/x', EVENT_BEFORE: before }), { studio: 'true', api: 'false', always: 'false', run: 'true' })
  // main, a manual run and a schedule always run (the release gate needs a run on the tagged commit)
  assert.deepEqual(run({ GITHUB_REF: 'refs/heads/main', EVENT_BEFORE: git('rev-parse', 'HEAD') }), { studio: 'false', api: 'false', always: 'true', run: 'true' })
  assert.equal(run({ GITHUB_EVENT_NAME: 'schedule', GITHUB_REF: 'refs/heads/main' }).run, 'true')
  assert.equal(run({ GITHUB_EVENT_NAME: 'workflow_dispatch', GITHUB_REF: 'refs/heads/ws/x', EVENT_BEFORE: '' }).always, 'true')
})

// A node that answers like the real one for the calls a branch's create makes: the run state under the parent's route and the
// status of the branch's project under /v1/branches/{id} and /platform/projects/{ref} (never MIGRATIONS_PASSED there).
async function fakeBranchNode(runStates, cfgExtra = {}) {
  const seen = { paths: [], created: null }
  const states = [...runStates]
  const server = http.createServer((req, res) => {
    const chunks = []
    req.on('data', (c) => chunks.push(c))
    req.on('end', () => {
      seen.paths.push(`${req.method} ${req.url}`)
      const send = (code, body) => {
        res.writeHead(code, { 'Content-Type': 'application/json' })
        res.end(JSON.stringify(body))
      }
      if (req.method === 'POST' && req.url === '/auth/v1/token?grant_type=password') return send(200, { access_token: 'jwt' })
      if (req.method === 'POST' && req.url === '/v1/projects/parentref/branches') {
        seen.created = JSON.parse(Buffer.concat(chunks).toString() || '{}')
        return send(201, { id: 'branch-id', project_ref: 'branchref' })
      }
      if (req.method === 'GET' && req.url === '/v1/projects/parentref/branches/feat%2Fone') return send(200, { status: states.length > 1 ? states.shift() : states[0] })
      if (req.method === 'GET' && req.url === '/v1/branches/branch-id') return send(200, { status: 'ACTIVE_HEALTHY' })
      if (req.method === 'GET' && req.url === '/platform/projects/branchref') return send(200, { status: seen.paths.filter((p) => p.startsWith('GET /platform/projects/')).length > 1 ? 'ACTIVE_HEALTHY' : 'COMING_UP' })
      send(404, { message: `unexpected ${req.method} ${req.url}` })
    })
  })
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  const node = new Node({ domain: 'x.test', proxy: { host: '127.0.0.1', port: server.address().port }, owner: { email: 'o@x.test', password: 'p' }, owner_pat: 'sbp_testtoken', ...cfgExtra })
  return { node, seen, close: () => server.close() }
}

test('waitBranch reads the create run under the parent and then the status of the branch project', async () => {
  const f = await fakeBranchNode(['CREATING_PROJECT', 'RUNNING_MIGRATIONS', 'MIGRATIONS_PASSED'])
  try {
    await waitBranch(f.node, { id: 'branch-id', ref: 'branchref', name: 'feat/one', parent: 'parentref' }, { every: 5 })
    assert.ok(f.seen.paths.includes('GET /v1/projects/parentref/branches/feat%2Fone'))
    assert.ok(!f.seen.paths.includes('GET /v1/branches/branch-id'), 'the run state is not the status of GET /v1/branches/{id}')
    assert.ok(f.seen.paths.filter((p) => p === 'GET /platform/projects/branchref').length >= 2, 'it waits for ACTIVE_HEALTHY')
  } finally {
    f.close()
  }
})

test('waitBranch stops at once on a failed run', async () => {
  const f = await fakeBranchNode(['RUNNING_MIGRATIONS', 'MIGRATIONS_FAILED'])
  const t0 = Date.now()
  try {
    await assert.rejects(waitBranch(f.node, { id: 'branch-id', ref: 'branchref', name: 'feat/one', parent: 'parentref' }, { every: 5, runTimeout: 30_000 }), (e) => e instanceof Stop && /MIGRATIONS_FAILED/.test(e.message))
    assert.ok(Date.now() - t0 < 5000, 'a failed run is not polled until the timeout')
  } finally {
    f.close()
  }
})

test('waitFor retries an error of the poll and stops on a Stop', async () => {
  let n = 0
  assert.equal(await waitFor('x', async () => { if (++n < 3) throw new Error('502'); return 'up' }, { timeout: 5000, every: 5 }), 'up')
  await assert.rejects(waitFor('x', async () => { throw new Stop('no') }, { timeout: 5000, every: 5 }), /^Error: no$|no/)
})

test('branches are persistent (exempt from idle pause) only on a node that idle-pauses, and a fixture can opt out', async () => {
  assert.deepEqual(awake({}), {})
  assert.deepEqual(awake({ idle_pause: false }), {})
  assert.deepEqual(awake({ idle_pause: true }), { persistent: true })
  const f = await fakeBranchNode(['MIGRATIONS_PASSED'], { idle_pause: true })
  try {
    await createBranch(f.node, 'parentref', 'feat/one', {}, { every: 5 })
    assert.deepEqual(f.seen.created, { branch_name: 'feat/one', persistent: true })
    await createBranch(f.node, 'parentref', 'feat/one', { persistent: false }, { every: 5 })
    assert.deepEqual(f.seen.created, { branch_name: 'feat/one', persistent: false })
  } finally {
    f.close()
  }
  const g = await fakeBranchNode(['MIGRATIONS_PASSED'])
  try {
    await createBranch(g.node, 'parentref', 'feat/one', {}, { every: 5 })
    assert.deepEqual(g.seen.created, { branch_name: 'feat/one' })
  } finally {
    g.close()
  }
})

// fetch-studio.sh with a gh that knows two branches' runs: it takes the run of the current branch that pins this checkout's
// Studio file before the older build on main, skips a run whose commit pins another file, and says how to build one.
test('fetch-studio.sh picks the build that this checkout pins, from the branch before main', () => {
  const dir = mkdtempSync(join(tmpdir(), 'fetch-studio-'))
  const pin = (ps) => readFileSync(join(HERE, '../../../internal/versions/versions.yaml'), 'utf8').replace(/^(\s+patchset:).*$/m, `$1 ${ps}`)
  const want = (() => {
    const y = pin(readFileSync(join(HERE, '../../../studio/PATCHSET'), 'utf8').trim())
    const tag = /^studio:\n(?:[ \t]+.*\n|\n)*?[ \t]+tag:[ \t]*(\S+)/m.exec(y)[1]
    const ps = /^studio:\n(?:[ \t]+.*\n|\n)*?[ \t]+patchset:[ \t]*(\S+)/m.exec(y)[1]
    return `supavise-studio-${tag}-p${ps}-linux-amd64.tar.zst`
  })()
  const current = readFileSync(join(HERE, '../../../internal/versions/versions.yaml'), 'utf8')
  const older = pin(9999)
  mkdirSync(join(dir, 'bin'))
  writeFileSync(join(dir, 'current.yaml'), current)
  writeFileSync(join(dir, 'older.yaml'), older)
  writeFileSync(join(dir, 'bin/gh'), `#!/usr/bin/env bash
# run list --branch B: main has 11 (older pin) and 10 (older pin); ws/x has 20 (this checkout's pin) unless NOBRANCH is set
case "$1 $2" in
  "run list")
    for a in "$@"; do [[ \${prev:-} == --branch ]] && br=$a; prev=$a; done
    if [[ \${br:-} == main ]]; then printf '11 sha-old\\n10 sha-old\\n'; elif [[ \${br:-} == ws/x && -z \${NOBRANCH:-} ]]; then printf '20 sha-cur\\n'; fi ;;
  "api -H") case "$*" in *sha-cur*) cat "$DIR/current.yaml" ;; *) cat "$DIR/older.yaml" ;; esac ;;
  "run download") for a in "$@"; do [[ \${prev:-} == --dir ]] && d=$a; prev=$a; done; mkdir -p "$d"; : >"$d/$WANT" ;;
esac
`, { mode: 0o755 })
  const run = (extra) => {
    try {
      const out = execFileSync('bash', [join(HERE, 'fetch-studio.sh'), join(dir, 'dest')], {
        env: { ...process.env, PATH: `${join(dir, 'bin')}:${process.env.PATH}`, DIR: dir, WANT: want, GITHUB_REPOSITORY: 'o/r', GITHUB_SHA: 'abc', GITHUB_REF_NAME: 'ws/x', ...extra }, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'],
      })
      return { ok: true, out }
    } catch (e) {
      return { ok: false, err: String(e.stderr) }
    }
  }
  const got = run({})
  assert.ok(got.ok, got.err)
  assert.ok(got.out.trim().endsWith(want))
  const none = run({ NOBRANCH: '1' })
  assert.ok(!none.ok)
  assert.match(none.err, /gh workflow run studio\.yml --ref ws\/x/)
})
