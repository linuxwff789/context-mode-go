// Behavioral parity check: official context-mode (JS, MCP stdio) vs Go port (MCP stdio).
// Both servers run against the same project directory with isolated data roots.
import fs from 'node:fs';
import path from 'node:path';
import { MCP } from './mcp.mjs';

const OFFICIAL = '/data/data/com.termux/files/home/tmp/ctxmode-inspect/package/server.mjs';
const GO = process.env.GOCTX || '/data/data/com.termux/files/home/tmp/cm-perf/goctx';
const PROJ = '/data/data/com.termux/files/home/tmp/cm-perf/proj';
const HOME_OFF = '/data/data/com.termux/files/home/tmp/cm-perf/home-official';
const HOME_GO = '/data/data/com.termux/files/home/tmp/cm-perf/go-home';
fs.rmSync(HOME_OFF, { recursive: true, force: true });
fs.rmSync(HOME_GO, { recursive: true, force: true });

const txt = r => r?.content?.map(c => c.text).join('\n') ?? '';
const med = a => { const s=[...a].sort((x,y)=>x-y); return s[Math.floor(s.length/2)]; };
const pct = (a,p) => { const s=[...a].sort((x,y)=>x-y); return s[Math.min(s.length-1, Math.floor(s.length*p))]; };

const off = new MCP(process.execPath, [OFFICIAL, '--agent', 'pi'], { cwd: PROJ, env: { ...process.env, CONTEXT_MODE_PLATFORM: 'pi', HOME: HOME_OFF } });
const go = new MCP(GO, ['--agent', 'pi'], { cwd: PROJ, env: { ...process.env, CONTEXT_MODE_GO_HOME: HOME_GO } });
await off.init(); await go.init();

function hits(text) {
  const out = [];
  let cur = null;
  for (const line of text.split('\n')) {
    if (line.startsWith('Query "')) { cur = { q: line, keys: [] }; out.push(cur); continue; }
    if (!cur) continue;
    const m = line.match(/^(\S+) #(\d+):/);
    if (m) { cur.keys.push(m[1] + ' #' + m[2]); continue; }
    if (line.startsWith('Same as above:')) {
      for (const part of line.slice('Same as above:'.length).split(';')) {
        const mm = part.trim().match(/^(.*?) \(chunk ([0-9,]+)\)$/);
        if (mm) for (const o of mm[2].split(',')) cur.keys.push(mm[1] + ' #' + o);
      }
    }
  }
  return out;
}

let pass = 0, fail = 0;
function check(name, cond, detail = '') {
  if (cond) { pass++; console.log(`PASS  ${name}${detail ? ' — ' + detail : ''}`); }
  else { fail++; console.log(`FAIL  ${name}${detail ? ' — ' + detail : ''}`); }
}

// 1) index docs folder
let rOff = await off.call('ctx_index', { path: 'docs' });
let rGo = await go.call('ctx_index', { path: 'docs' });
const okBytes = fs.statSync(path.join(PROJ, 'docs')).isDirectory();
console.log('\n== index docs ==');
console.log('official:', rOff.ms.toFixed(0) + 'ms', txt(rOff.r));
console.log('go      :', rGo.ms.toFixed(0) + 'ms', txt(rGo.r));
const mOff = txt(rOff.r).match(/(\d+) source\(s\), (\d+) chunk\(s\)/);
const mGo = txt(rGo.r).match(/(\d+) source\(s\), (\d+) chunk\(s\)/);
check('docs source count', mOff && mGo && mOff[1] === mGo[1], `${mOff?.[1]} vs ${mGo?.[1]}`);
check('docs chunk count', mOff && mGo && mOff[2] === mGo[2], `${mOff?.[2]} vs ${mGo?.[2]}`);
check('docs index time within 3x', rGo.ms < rOff.ms * 3 + 100, `${rOff.ms.toFixed(0)}ms vs ${rGo.ms.toFixed(0)}ms`);

// 2) search queries over docs
const docQs = ['compaction state block','session resume','tool output','FTS5','chunk size','hook error','permission deny','state block','ctx_search','index database','snapshot','recipient','token budget','sandbox execute','output cap','session continuity','routing','doctor','upgrade','RRF'];
rOff = await off.call('ctx_search', { queries: docQs });
rGo = await go.call('ctx_search', { queries: docQs });
const hOff = hits(txt(rOff.r)), hGo = hits(txt(rGo.r));
let sameTop = 0, total = 0, labelSame = 0;
for (let i = 0; i < docQs.length; i++) {
  const a = hOff[i]?.keys || [], b = hGo[i]?.keys || [];
  total++;
  if (a[0] && b[0] && a[0] === b[0]) sameTop++;
  if (a[0] && b[0] && a[0].split(' #')[0] === b[0].split(' #')[0]) labelSame++;
}
console.log('\n== search 20 doc queries ==');
console.log('official latency:', rOff.ms.toFixed(0) + 'ms', 'reply', txt(rOff.r).length, 'B');
console.log('go latency      :', rGo.ms.toFixed(0) + 'ms', 'reply', txt(rGo.r).length, 'B');
console.log(`top-1 exact match ${sameTop}/${total}, same label ${labelSame}/${total}`);
for (let i = 0; i < docQs.length; i++) {
  const a = hOff[i]?.keys?.join(',') || '-', b = hGo[i]?.keys?.join(',') || '-';
  if (a !== b) console.log(`  diff[${docQs[i]}]: official=${a} go=${b}`);
}
check('doc multi-query reply size within 20%', Math.abs(txt(rGo.r).length - txt(rOff.r).length) <= txt(rOff.r).length * 0.2, `official=${txt(rOff.r).length}B go=${txt(rGo.r).length}B (top-1 display exact ${sameTop}/20)`);
// 2b) single-query top-1 parity (no dedupe/budget interaction)
let singleSame = 0;
const singleDiffs = [];
for (const q of docQs) {
  const a = await off.call('ctx_search', { queries: [q] });
  const b = await go.call('ctx_search', { queries: [q] });
  const ka = hits(txt(a.r))[0]?.keys?.[0] || '-';
  const kb = hits(txt(b.r))[0]?.keys?.[0] || '-';
  if (ka === kb) singleSame++; else singleDiffs.push([q, ka, kb]);
}
console.log('\n== single-query doc top-1 parity ==');
for (const [q, ka, kb] of singleDiffs) console.log(`  diff[${q}]: official=${ka} go=${kb}`);
check('single-query doc top-1 exact (20/20)', singleSame === docQs.length, `${singleSame}/${docQs.length}`);

let prefixDoc = 0;
for (let i = 0; i < docQs.length; i++) {
  const a = hOff[i]?.keys || [], b = hGo[i]?.keys || [];
  if (a.length === 0 || (b.length >= a.length && a.every((k, j) => b[j] === k))) prefixDoc++;
}
check('multi-query doc: Go starts with official hits', prefixDoc >= 16, `${prefixDoc}/20`);


// 3) index 5.47MB log
rOff = await off.call('ctx_index', { path: 'big/syslog.log' });
rGo = await go.call('ctx_index', { path: 'big/syslog.log' });
console.log('\n== index 5.47MB syslog ==');
console.log('official:', rOff.ms.toFixed(0) + 'ms', txt(rOff.r).slice(0, 120));
console.log('go      :', rGo.ms.toFixed(0) + 'ms', txt(rGo.r).slice(0, 120));
const lOff = txt(rOff.r).match(/(\d+) chunk\(s\)/), lGo = txt(rGo.r).match(/(\d+) chunk\(s\)/);
check('log chunk count close (within 2%)', lOff && lGo && Math.abs(Number(lOff[1]) - Number(lGo[1])) <= Math.max(2, Number(lOff[1]) * 0.02), `${lOff?.[1]} vs ${lGo?.[1]}`);

const logQs = ['authentication failure root','Failed password for admin from 198.51.100.7','maximum authentication attempts exceeded','pam_unix session opened user root','Invalid user deploy','Disconnected from invalid user','session closed for www-data','Accepted publickey for svc-nginx','Received disconnect 203.0.113.42','error: maximum authentication','Connection closed by authenticating user alice','Started Session 8421','Failed password for bob','authentication failure alice','Accepted publickey for deploy','Invalid user admin 10.0.3.14','session opened for user deploy','Failed password for root from 203.0.113.42','authentication failure; rhost=192.168.1.20','Disconnected from invalid user bob'];
rOff = await off.call('ctx_search', { queries: logQs });
rGo = await go.call('ctx_search', { queries: logQs });
const lo = hits(txt(rOff.r)), lg = hits(txt(rGo.r));
let logSame = 0, logLabelSame = 0, logWithHit = 0;
for (let i = 0; i < logQs.length; i++) {
  const a = lo[i]?.keys || [], b = lg[i]?.keys || [];
  if (a.length) logWithHit++;
  if (a[0] && b[0] && a[0] === b[0]) logSame++;
  if (a[0] && b[0] && a[0].split(' #')[0] === b[0].split(' #')[0]) logLabelSame++;
}
console.log('\n== search 20 log queries ==');
console.log('official latency:', rOff.ms.toFixed(0) + 'ms', 'reply', txt(rOff.r).length, 'B');
console.log('go latency      :', rGo.ms.toFixed(0) + 'ms', 'reply', txt(rGo.r).length, 'B');
console.log(`official queries with hits: ${logWithHit}/20; top-1 exact ${logSame}/20, same label ${logLabelSame}/20`);
for (let i = 0; i < logQs.length; i++) {
  const a = lo[i]?.keys?.join(',') || '-', b = lg[i]?.keys?.join(',') || '-';
  if (a !== b) console.log(`  diff[${logQs[i].slice(0,40)}]: official=${a} go=${b}`);
}
check('log multi-query reply size within 20%', Math.abs(txt(rGo.r).length - txt(rOff.r).length) <= txt(rOff.r).length * 0.2, `official=${txt(rOff.r).length}B go=${txt(rGo.r).length}B`);

// single-query log top-1 parity
let singleLogSame = 0; const singleLogDiffs = [];
for (const q of logQs) {
  const a = await off.call('ctx_search', { queries: [q] });
  const b = await go.call('ctx_search', { queries: [q] });
  const ka = hits(txt(a.r))[0]?.keys?.[0] || '-';
  const kb = hits(txt(b.r))[0]?.keys?.[0] || '-';
  if (ka === kb) singleLogSame++; else singleLogDiffs.push([q, ka, kb]);
}
for (const [q, ka, kb] of singleLogDiffs) console.log(`  single diff[${q.slice(0,40)}]: official=${ka} go=${kb}`);
check('single-query log top-1 exact (20/20)', singleLogSame === logQs.length, `${singleLogSame}/${logQs.length}`);
let prefixLog = 0;
for (let i = 0; i < logQs.length; i++) {
  const a = lo[i]?.keys || [], b = lg[i]?.keys || [];
  if (a.every((k, j) => b[j] === k)) prefixLog++;
}
console.log('multi-query log: Go starts with official hits', `${prefixLog}/20`);
check('multi-query log: Go starts with official hits >= 16/20', prefixLog >= 16, `${prefixLog}/20`);


// 4) execute parity
console.log('\n== ctx_execute ==');
const execCases = [
  ['shell echo', { language: 'shell', code: 'echo hi' }],
  ['shell exit1 no stderr', { language: 'shell', code: 'echo oops; exit 1' }],
  ['shell exit2 stderr', { language: 'shell', code: 'echo out; echo err >&2; exit 2' }],
  ['shell 5KB output', { language: 'shell', code: 'head -c 5000 /dev/zero | tr "\\0" x' }],
  ['shell 40KB output no intent', { language: 'shell', code: 'head -c 40000 /dev/zero | tr "\\0" x' }],
  ['shell 40KB output intent', { language: 'shell', code: 'for i in $(seq 1 4000); do echo "line $i error auth token-$i"; done; echo done-marker', intent: 'error auth' }],
  ['javascript', { language: 'javascript', code: 'console.log(1+1)' }],
  ['file CTX_FILE', { language: 'shell', code: 'wc -c < "$CTX_FILE"', file: 'big/syslog.log' }],
];
for (const [name, args] of execCases) {
  const a = await off.call('ctx_execute', args);
  const b = await go.call('ctx_execute', args);
  const ta = txt(a.r), tb = txt(b.r);
  const same = ta === tb;
  check('execute ' + name, same, same ? `${ta.length}B` : `official=${JSON.stringify(ta.slice(0,90))} go=${JSON.stringify(tb.slice(0,90))} errOff=${a.r.isError} errGo=${b.r.isError}`);
}

// 5) db sizes
function dirSize(d) { let s = 0; try { for (const f of fs.readdirSync(d)) { const p = path.join(d, f); const st = fs.statSync(p); s += st.isDirectory() ? dirSize(p) : st.size; } } catch {} return s; }
const offSize = dirSize(path.join(HOME_OFF, '.context-mode'));
const goSize = dirSize(path.join(HOME_GO));
console.log('\n== storage ==');
console.log('official data', (offSize/1048576).toFixed(1) + ' MB | go data', (goSize/1048576).toFixed(1) + ' MB');

console.log(`\nSUMMARY: ${pass} pass, ${fail} fail`);
off.close(); go.close();
process.exit(fail ? 1 : 0);
