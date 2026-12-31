// See docs/tool-discovery.md. Read only the synthetic loopback fixture.
const { getEncoding } = require('js-tiktoken');
const enc = getEncoding('o200k_base');
const tokens = value => enc.encode(JSON.stringify(value), [], []).length;
const rows = new Map();
for (const line of require('node:fs').readFileSync(0, 'utf8').split('\n')) {
  const match = line.match(/DISCOVERY_FRAME (\w+) (\d+) (true|false) (\d+) (.+)$/);
  if (!match) continue;
  const [, provider, extra, discovery, step, body] = match;
  const key = [provider, extra, discovery].join('/');
  // Normalize the random routing key and clock for comparable runs.
  const frame = JSON.parse(body.replace(/Current time: [^ ]+?\. Use schedule_create/g,
    'Current time: 2026-01-01T12:00:00Z. Use schedule_create'));
  if (frame.prompt_cache_key) frame.prompt_cache_key = '0'.repeat(32);
  const row = rows.get(key) || { provider, extra, discovery, schemas: tokens(frame.tools),
    requests: 0, continuations: 0, wire: 0 };
  if (+step !== row.requests++) throw Error('Missing or repeated frame for ' + key);
  if (frame.previous_response_id) row.continuations++;
  row.wire += tokens(frame);
  rows.set(key, row);
}
if (rows.size !== 8 || [...rows.values()].some(r => r.requests !== (r.discovery === 'true' ? 3 : 2))) {
  throw Error('Expected eight complete TestDiscoveryProviderWire cases');
}
console.table([...rows.values()]);
