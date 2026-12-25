// Measures the OFFICIAL context-mode JS extension on the same savings scenarios
// used by internal/core/savings_test.go. Loads pi/index.js with a fake Pi API.
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

const PKG = '/data/data/com.termux/files/home/tmp/ctxmode-inspect/package/pi/index.js';
const len = (s) => Buffer.byteLength(s, 'utf8');
const work = fs.mkdtempSync(path.join(os.tmpdir(), 'cm-savings-'));
const home = path.join(work, 'home');
const proj = path.join(work, 'proj');
fs.mkdirSync(home, { recursive: true });
fs.mkdirSync(path.join(proj, 'big'), { recursive: true });
process.env.HOME = home;
process.env.USERPROFILE = home;

// Same generators as savings_test.go
function makeMarkdown(size) {
  let b = '';
  let sec = 0;
  while (b.length < size) {
    sec++;
    b += `\n## Section ${sec}: compaction and session continuity\n\n`;
    b += 'The session snapshot stores the last task, files changed and error summaries so a new turn can resume. ';
    b += 'Each chunk is indexed with SQLite FTS5 and searched by intent before the model reads raw tool output. ';
    b += "Decision records keep the user's choice for later steps of the same task. Token budget stays small.\n\n";
    for (let i = 0; i < 6; i++) b += `- detail ${i}: rate limit backoff, retry budget, cache warm, sandbox timeout and permission check for tool calls.\n`;
  }
  return b;
}
function makeSyslog(lines) {
  const hosts = ['web-01','web-02','db-01','cache-01','api-03'];
  const msgs = [
    'Accepted publickey for deploy from 10.0.3.14 port 51234 ssh2',
    'Failed password for root from 203.0.113.42 port 44510 ssh2',
    'authentication failure; rhost=198.51.100.7 user=alice',
    'pam_unix(sudo:session): session opened for user root by admin(uid=1000)',
    'Invalid user bob from 192.168.1.20 port 53422',
    'session closed for user www-data',
  ];
  let b = '';
  for (let i = 0; i < lines; i++) {
    const p2 = (n) => String(n).padStart(2, '0');
    b += `Dec ${p2(i%28+1)} ${p2(i%24)}:${p2(i%60)}:${p2((i*7)%60)} ${hosts[i%hosts.length]} proc[${1000+i%5000}]: ${msgs[i%msgs.length]}\n`;
  }
  return b;
}
function makeTestOutput(size) {
  let b = '', pass = 0, fail = 0;
  while (b.length < size) {
    for (let i = 0; i < 20; i++) { pass++; b += `PASS  src/core/feature-${pass%97}.test.ts > handles case ${i} correctly (${pass%40} ms)\n`; }
    fail++;
    b += `FAIL  src/core/feature-${fail}.test.ts > rejects invalid token\n`;
    b += 'Error: expected 401 but received 500 at auth middleware check\n';
  }
  return b;
}

const doc = makeMarkdown(60000);
const syslog = makeSyslog(60000);
const testOut = makeTestOutput(50000);
fs.writeFileSync(path.join(proj, 'doc.md'), doc);
fs.writeFileSync(path.join(proj, 'big/syslog.log'), syslog);

const mod = await import(PKG);
const piExtension = mod.default;
const handlers = {};
const tools = new Map();
const pi = {
  on(name, fn) { (handlers[name] ||= []).push(fn); return () => {}; },
  registerTool(def) { tools.set(def.name, def); },
  getSettings() { return {}; },
};
piExtension(pi);

const ctx = { sessionManager: { getSessionId: () => 'sess-1' }, cwd: proj, hasUI: false };
const rows = [];
const row = (name, raw, sent, note = '') => {
  const pct = raw ? (100 * (1 - sent / raw)) : 0;
  rows.push([name, raw, sent, pct, note]);
};

// before_agent_start payload
const ev = { type: 'before_agent_start', prompt: 'start', systemPrompt: 'BASE', systemPromptOptions: { sections: {} } };
await handlers.before_agent_start[0](ev, ctx);
const injected = ev.systemPromptOptions.sections['context_mode'] || '';
const injectedBytes = len(injected);

// tool_call: Read 60 KB
let res = await handlers.tool_call[0]({ type: 'tool_call', toolName: 'read', toolCallId: 'call_1', input: { path: 'doc.md' } }, ctx);
row('Read 60 KB markdown (no range)', len(doc), len(JSON.stringify(res?.reason ?? '')), res?.block ? 'blocked' : 'allowed');

// tool_call: Bash cat 5.47 MB
res = await handlers.tool_call[0]({ type: 'tool_call', toolName: 'bash', toolCallId: 'call_2', input: { command: 'cat big/syslog.log' } }, ctx);
const catDecision = res?.block ? 'blocked' : 'allowed';

// tool_result: 50 KB test output (allowed bash)
async function toolResult(toolName, input, text, callId) {
  const event = { type: 'tool_result', toolName, toolCallId: callId, input, content: [{ type: 'text', text }], isError: false };
  const patch = await handlers.tool_result[0](event, ctx);
  const out = patch?.content ? patch.content.map(c => c.text || '').join('') : text;
  return out;
}
let out = await toolResult('bash', { command: 'cat big/syslog.log' }, syslog, 'call_cat');
row('Bash cat 5.47 MB syslog', len(syslog), out.length, `tool_call ${catDecision}; tool_result ${out !== syslog ? 'replaced' : 'unchanged'}`);
out = await toolResult('bash', { command: 'npm test' }, testOut, 'call_3');
row('tool_result 50 KB test output', len(testOut), out.length, out !== testOut ? 'replaced' : 'unchanged');
out = await toolResult('bash', { command: 'grep failed big/syslog.log' }, syslog, 'call_4');
row('tool_result 5.47 MB log output', len(syslog), out.length, out !== syslog ? 'replaced' : 'unchanged');

// registered tools: ctx_execute / ctx_index / ctx_search
const signal = new AbortController().signal;
async function callTool(name, args) {
  const t0 = performance.now();
  const r = await tools.get(name).execute('tc_' + Math.random().toString(36).slice(2), args, signal);
  const text = r?.content?.map(c => c.text || '').join('') ?? '';
  return { text, ms: performance.now() - t0 };
}
let r = await callTool('ctx_execute', { language: 'shell', code: 'cat big/syslog.log', intent: 'authentication failure root' });
row('ctx_execute 5.47 MB + intent', syslog.length, r.text.length, `isError=false`);
r = await callTool('ctx_execute', { language: 'shell', code: "head -c 400000 /dev/zero | tr '\\0' x" });
row('ctx_execute 400 KB no intent', 400000, r.text.length, 'isError=false');
r = await callTool('ctx_index', { path: 'doc.md' });
row('ctx_index 60 KB doc (reply only)', doc.length, r.text.length, '');
const qs = ['compaction','session continuity','snapshot','files changed','error summaries','resume','SQLite FTS5','intent search','token budget','decision records','session snapshot','new turn','raw tool output','chunk index','model reads','later steps','same task','retry budget','cache warm','permission check'];
r = await callTool('ctx_search', { queries: qs });
row('ctx_search 20 queries over 60 KB doc', doc.length, r.text.length, '');


console.log('=== OFFICIAL JS extension savings ===');
console.log(`before_agent_start payload            ${injectedBytes} B`);
for (const [name, raw, sent, pct, note] of rows) {
  console.log(`${name.padEnd(42)} raw=${String(raw).padStart(9)} B  context=${String(sent).padStart(7)} B  kept=${pct.toFixed(1).padStart(5)}%  ${note}`);
}
// dump JSON for side-by-side diff
fs.writeFileSync(path.join(work, 'result.json'), JSON.stringify(rows, null, 2));
console.log('\nworkdir:', work);
process.exit(0);
