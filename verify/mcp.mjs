import { spawn } from 'node:child_process';
import { once } from 'node:events';

export class MCP {
  constructor(cmd, args, opts = {}) {
    this.p = spawn(cmd, args, { stdio: ['pipe', 'pipe', 'pipe'], ...opts });
    this.id = 0; this.waiters = new Map(); this.buf = '';
    this.stderr = '';
    this.p.stderr.on('data', d => { this.stderr += d; });
    this.p.stdout.on('data', d => {
      this.buf += d;
      let i;
      while ((i = this.buf.indexOf('\n')) >= 0) {
        const line = this.buf.slice(0, i); this.buf = this.buf.slice(i + 1);
        if (!line.trim()) continue;
        let msg; try { msg = JSON.parse(line); } catch { continue; }
        if (msg.id && this.waiters.has(msg.id)) { const w = this.waiters.get(msg.id); this.waiters.delete(msg.id); w(msg); }
      }
    });
  }
  send(method, params) {
    const id = ++this.id;
    return new Promise((res, rej) => {
      this.waiters.set(id, (msg) => msg.error ? rej(new Error(JSON.stringify(msg.error))) : res(msg.result));
      this.p.stdin.write(JSON.stringify({ jsonrpc: '2.0', id, method, params }) + '\n');
    });
  }
  notify(method, params) {
    this.p.stdin.write(JSON.stringify({ jsonrpc: '2.0', method, params }) + '\n');
  }
  async init() {
    const r = await this.send('initialize', { protocolVersion: '2025-06-18', capabilities: {}, clientInfo: { name: 'perf-probe', version: '1.0' } });
    this.notify('notifications/initialized', {});
    return r;
  }
  async call(name, args) {
    const t0 = performance.now();
    const r = await this.send('tools/call', { name, arguments: args });
    const ms = performance.now() - t0;
    return { ms, r };
  }
  close() { try { this.p.stdin.end(); } catch {} try { this.p.kill('SIGTERM'); } catch {} }
}
