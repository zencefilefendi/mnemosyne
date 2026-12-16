// Exercise the installed TypeScript callbacks against the real recorder. The
// small API double does not assert that a particular host version loads them.
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, mkdirSync, readdirSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { after, test } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';

const root = mkdtempSync(join(tmpdir(), 'mnemo-runtime-'));
after(() => rmSync(root, { recursive: true, force: true }));
const bin = join(root, 'mnemo');
execFileSync('go', ['build', '-o', bin, './cmd/mnemo'], { cwd: fileURLToPath(new URL('../../', import.meta.url)) });
for (const key of Object.keys(process.env)) if (key.startsWith('MNEMO_')) delete process.env[key];
process.env.PI_CODING_AGENT_DIR = join(root, 'pi-agent');
process.env.MNEMO_DRAIN_IDLE_MS = '0'; // detached drainers exit when idle

function fixture(name) {
  const cwd = join(root, name);
  mkdirSync(cwd);
  const raw = (...args) => execFileSync(bin, ['--project', cwd, ...args], { cwd, encoding: 'utf8' });
  // Extensions spool and return; queries first commit what is queued.
  const run = (...args) => {
    if (!['init', 'attach'].includes(args[0])) raw('drain', '--wait');
    return raw(...args);
  };
  run('init', '--storage-only');
  const events = () => JSON.parse(run('--json', 'events', '--limit', '1000'));
  const listeners = new Map(), commands = new Map(), entries = [];
  let status;
  const api = {
    events: { on() {} },
    on(type, fn) { assert(!listeners.has(type), `duplicate listener: ${type}`); listeners.set(type, fn); },
    registerCommand(name, cmd) { commands.set(name, cmd); },
    appendEntry(customType, data) { entries.push({ type: 'custom', customType, data }); },
  };
  const ctx = {
    cwd, mode: 'tui', isProjectTrusted: () => true,
    ui: { setStatus(_, value) { status = value; }, notify() {} },
    sessionManager: { getSessionId: () => name, getEntries: () => entries },
    agent: { id: 'child', parentId: 'parent' },
  };
  const emit = (type, data = {}) => listeners.get(type)({ type, ...data }, ctx);
  return { cwd, run, events, api, ctx, emit, commands, entries, status: () => status };
}

async function load(path) { return (await import(pathToFileURL(path).href)).default; }

test('Pi records arguments and final results by default and honors session opt-out', async () => {
  const f = fixture('pi');
  f.run('attach', 'pi');
  const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
  install(f.api);
  install(f.api);
  f.emit('session_start');
  assert.match(f.status(), /REC/);
  const call = { toolCallId: 'abc', toolName: 'bash', parentToolCallId: 'outer' };
  const args = { command: 'pwd', timeout: 3 };
  const result = { content: [{ type: 'text', text: 'demo output\n第二行' }], details: { exitCode: 1 } };
  f.emit('tool_execution_start', { ...call, args, prompt: 'PRIVATE' });
  f.emit('tool_execution_end', { ...call, result, durationMs: 12.5, isError: true, unrelated: 'PRIVATE' });
  const toggle = action => f.commands.get('mnemo').handler(action, f.ctx);
  await toggle('off');
  assert.equal(f.status(), undefined);
  f.emit('tool_execution_start', { ...call, args: { command: 'PRIVATE' } });
  f.emit('tool_execution_end', { ...call, result: 'PRIVATE' });
  f.emit('turn_start');
  f.emit('session_shutdown');
  f.emit('session_start');
  assert.equal(f.events().length, 3);
  f.ctx.sessionManager.getSessionId = () => 'other';
  f.emit('session_start');
  assert.match(f.status(), /REC/);
  f.emit('session_shutdown');
  f.ctx.sessionManager.getSessionId = () => 'pi';
  f.emit('session_start');
  await toggle('on');
  f.emit('turn_start');
  const events = f.events();
  assert.deepEqual(events.map(e => e.type), ['session_start', 'tool_execution_start', 'tool_execution_end', 'session_start', 'session_shutdown', 'capture.resumed', 'turn_start']);
  assert(!JSON.stringify(events).includes('PRIVATE'));
  assert.notEqual(events[0].session_id, events[3].session_id, 'switching Pi conversations must not merge standalone recordings');
  assert.equal(events[3].session_id, events[4].session_id);
  assert.equal(events[0].payload.toolCapture, 'full');
  assert.equal(events[1].payload.parentToolCallId, 'outer');
  assert.deepEqual(events[1].payload.args, args);
  assert.deepEqual(events[2].payload.result, result);
  const [action] = JSON.parse(f.run('--json', 'actions', '--command', 'pwd'));
  assert.equal(action.state, 'result_observed');
  assert.equal(action.reported_duration_ms, 12.5);
  assert.equal(action.tool_error, true);
  assert(!JSON.stringify(action).includes('demo output'));
  const detail = JSON.parse(f.run('--json', 'action', '--input', '--output', action.id));
  assert.deepEqual(detail.input, args);
  assert.equal(detail.output.format, 'text');
  assert.equal(detail.output.text, result.content[0].text);
  assert.equal(detail.output.event_id, events[2].id);
  const bounded = JSON.parse(f.run('--json', 'action', '--output', '--output-limit', '10', action.id));
  assert.equal(bounded.output.truncated, true);
  assert(Buffer.byteLength(bounded.output.text) <= 10);
});

test('Pi keeps source conversations under the explicit launch ID', async () => {
  const f = fixture('launch-pi');
  f.run('attach', 'pi');
  const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
  process.env.MNEMO_SESSION_ID = 'explicit';
  try { install(f.api); } finally { delete process.env.MNEMO_SESSION_ID; }
  f.emit('session_start');
  f.emit('session_shutdown');
  f.ctx.sessionManager.getSessionId = () => 'switched';
  f.emit('session_start');
  assert.deepEqual(f.events().map(e => [e.session_id, e.source_session_id]), [
    ['explicit', 'launch-pi'], ['explicit', 'launch-pi'], ['explicit', 'switched'],
  ]);
});

test('Pi stores user text and reconciles assistant usage without recording replies or images', async () => {
  const f = fixture('messages');
  f.run('attach', 'pi');
  const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
  install(f.api);
  f.emit('session_start');
  const send = message => f.emit('message_end', { message });
  send({ role: 'user', content: 'PROMPT one', timestamp: 100 });
  send({ role: 'user', content: [
    { type: 'text', text: 'PROMPT two', textSignature: 'EXCLUDED' },
    { type: 'image', data: 'EXCLUDED' }, { type: 'text', text: 'line two' },
  ] });
  send({ role: 'user', content: [{ type: 'image', data: 'EXCLUDED' }] });
  send({ role: 'toolResult', content: 'EXCLUDED' });
  send({ role: 'custom', content: 'EXCLUDED' });
  const message = {
    role: 'assistant', provider: 'openai', model: 'requested-alias', responseModel: 'gpt-4.1-mini',
    responseId: 'r1', stopReason: 'toolUse', content: [{ type: 'text', text: 'EXCLUDED' }],
    diagnostics: ['EXCLUDED'], errorMessage: 'EXCLUDED',
    usage: { input: 100, cacheRead: 50, cacheWrite: 0, output: 10, reasoning: 3, totalTokens: 160,
      extra: 'EXCLUDED', cost: { total: 0.001, totalFromProvider: true, extra: 'EXCLUDED' } },
  };
  send(message);
  send(message);
  f.emit('turn_end', { turnIndex: 0, message });
  await f.commands.get('mnemo').handler('off', f.ctx);
  send({ role: 'user', content: 'EXCLUDED' });
  send({ ...message, responseId: 'EXCLUDED' });
  const events = f.events();
  assert(!JSON.stringify(events).includes('EXCLUDED'));
  assert.equal(events[0].payload.capturePrompts, true);
  assert.equal(events[0].payload.captureUsage, true);
  const messages = events.filter(e => e.type === 'message_end').map(e => e.payload.message);
  assert.deepEqual(messages.map(m => m.role), ['user', 'user', 'assistant', 'assistant']);
  assert.equal(messages[0].content, 'PROMPT one');
  assert.deepEqual(messages[1].content, [{ type: 'text', text: 'PROMPT two' }, { type: 'text', text: 'line two' }]);
  const id = events[0].session_id;
  const cost = JSON.parse(f.run('--json', 'cost', '--session', id, '--details'));
  assert.equal(cost.records.length, 1);
  assert.equal(cost.records[0].evidence.length, 2);
  assert.equal(cost.records[0].model, 'gpt-4.1-mini');
  assert.equal(cost.records[0].requested_model, 'requested-alias');
  assert.equal(cost.records[0].usage.reasoning, 3);
  assert.equal(JSON.parse(cost.records[0].reported_cost).totalFromProvider, true);
  assert.equal(cost.summary.coverage.priced, 1);
  assert.deepEqual(cost.summary.known_tokens, { input: '100', cache_read: '50', cache_write: '0', cache_write_1h: '0', output: '10' });
  const summary = JSON.parse(f.run('--json', 'summary', id));
  const report = JSON.parse(f.run('--json', 'report', '--details'));
  assert.deepEqual(summary.usage.summary.known_tokens, cost.summary.known_tokens);
  assert.deepEqual(report.cost.summary.known_tokens, cost.summary.known_tokens);
  assert(!JSON.stringify([cost, summary, report]).includes('PROMPT'));
});

test('Pi prompt and usage controls are independent', async () => {
  for (const key of ['MNEMO_PI_PROMPTS', 'MNEMO_PI_USAGE']) {
    const f = fixture(key);
    f.run('attach', 'pi');
    const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
    process.env[key] = '0';
    try { install(f.api); } finally { delete process.env[key]; }
    f.emit('session_start');
    f.emit('message_end', { message: { role: 'user', content: 'test' } });
    f.emit('message_end', { message: { role: 'assistant', model: 'demo', stopReason: 'aborted' } });
    const events = f.events();
    assert.equal(events.length, 2);
    assert.equal(events[1].payload.message.role, key === 'MNEMO_PI_PROMPTS' ? 'assistant' : 'user');
    if (key === 'MNEMO_PI_PROMPTS') {
      const summary = JSON.parse(f.run('--json', 'summary', events[0].session_id));
      assert.equal(summary.usage.summary.coverage.missing_usage, 1);
      assert(summary.observations.some(o => o.kind === 'interruption'));
    }
  }
});

test('MNEMO_PI_TOOLS=0 omits payloads but preserves error and timing metadata', async () => {
  const f = fixture('metadata');
  f.run('attach', 'pi');
  const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
  process.env.MNEMO_PI_TOOLS = '0';
  try { install(f.api); } finally { delete process.env.MNEMO_PI_TOOLS; }
  f.emit('session_start');
  f.emit('message_end', { message: { role: 'user', content: 'PRIVATE' } });
  f.emit('message_end', { message: { role: 'assistant', provider: 'PRIVATE', usage: { input: 123 } } });
  const call = { toolCallId: 'meta', toolName: 'read' };
  f.emit('tool_execution_start', { ...call, args: { path: 'PRIVATE' } });
  f.emit('tool_execution_end', { ...call, result: 'PRIVATE', isError: false, durationMs: 0 });
  const events = f.events();
  assert.equal(events[0].payload.toolCapture, 'metadata');
  assert(!JSON.stringify(events).includes('PRIVATE'));
  assert(!('args' in events[1].payload));
  assert(!('result' in events[2].payload));
  const detail = JSON.parse(f.run('--json', 'action', '--input', '--output', events[1].id));
  assert.equal(detail.input, undefined);
  assert.equal(detail.output, undefined);
  assert.equal(detail.tool_error, false);
  assert.equal(detail.reported_duration_ms, 0);
});

test('global Pi discovers ancestors, respects legacy consent, and yields to a trusted local install', async () => {
  const f = fixture('auto');
  f.run('attach', '--global', 'pi');
  const install = await load(join(process.env.PI_CODING_AGENT_DIR, 'extensions/mnemo-auto.ts'));
  install(f.api);
  f.ctx.cwd = join(f.cwd, 'nested');
  mkdirSync(f.ctx.cwd);
  f.api.appendEntry('telemetry.capture-off.v1', 'auto');
  f.emit('session_start');
  assert.equal(f.events().length, 0);
  await f.commands.get('mnemo').handler('on', f.ctx);
  f.emit('tool_execution_start', { toolCallId: 'global', toolName: 'read', args: { path: 'sample' } });
  f.emit('tool_execution_end', { toolCallId: 'global', toolName: 'read', result: null, isError: false });
  f.emit('session_shutdown');
  f.run('attach', 'pi');
  f.ctx.cwd = f.cwd;
  f.emit('session_start');
  f.emit('turn_start');
  const events = f.events();
  assert.deepEqual(events.map(e => e.type), ['capture.resumed', 'tool_execution_start', 'tool_execution_end', 'session_shutdown']);
  assert.equal(events[0].payload.toolCapture, 'full');
  assert.deepEqual(events[1].payload.args, { path: 'sample' });
  assert.equal(events[2].payload.result, null);
});

test('omp preserves subagent identity and keeps failed acknowledgements pending', async () => {
  const f = fixture('omp');
  f.run('attach', 'omp');
  const install = await load(join(f.cwd, '.omp/extensions/mnemo.ts'));
  const pending = join(root, 'pending');
  mkdirSync(pending);
  process.env.MNEMO_CAPTURE_STATUS_DIR = pending;
  process.env.MNEMO_SESSION_ID = 'launched';
  install(f.api);
  install(f.api);
  f.emit('message_end', { message: { role: 'assistant', content: 'done' } });
  const [event] = f.events();
  assert.equal(event.session_id, 'launched');
  assert.equal(event.source_session_id, 'omp');
  assert.equal(event.agent_id, 'child');
  assert.equal(event.parent_agent_id, 'parent');
  assert.equal(event.payload.message.content, 'done');
  const call = { toolName: 'bash', toolCallId: 'omp-call' };
  f.emit('tool_execution_start', { ...call, args: { command: 'pwd' } });
  f.emit('tool_execution_end', { ...call, result: { content: [{ type: 'text', text: '/sample' }] }, isError: false });
  const [action] = JSON.parse(f.run('--json', 'actions', '--session', 'launched', '--command', 'pwd'));
  const detail = JSON.parse(f.run('--json', 'action', '--input', '--output', action.id));
  assert.equal(detail.input.command, 'pwd');
  assert.equal(detail.output.text, '/sample');
  assert.equal(detail.tool_error, false);
  assert.deepEqual(readdirSync(pending), []);
  const circular = {};
  circular.self = circular;
  assert.throws(() => f.emit('message_end', { message: circular }), /capture failed/);
  f.emit('turn_end');
  assert.equal(readdirSync(pending).length, 1);
});

test('extensions return before the recorder commits and stay within a bounded latency', async () => {
  const f = fixture('latency');
  f.run('attach', 'pi');
  const install = await load(join(f.cwd, '.pi/extensions/mnemo.ts'));
  install(f.api);
  f.emit('session_start');
  const n = 200;
  const started = process.hrtime.bigint();
  for (let i = 0; i < n; i++) f.emit('turn_start', { turnIndex: i });
  const perEvent = Number(process.hrtime.bigint() - started) / 1e6 / n;
  f.emit('session_shutdown');
  const events = f.events();
  assert.equal(events.length, n + 2);
  assert.deepEqual(events.slice(1, 4).map(e => e.payload.turnIndex), [0, 1, 2], 'receipt order is preserved');
  assert.equal(events[1].source_session_id, 'latency');
  assert.equal(events[1].working_directory, f.cwd);
  // Two fsyncs dominate. On macOS libuv issues F_FULLFSYNC (a drive cache
  // flush, ~3 ms each); elsewhere fsync is sub-millisecond on SSDs. The
  // synchronous recorder process this replaces took ~16 ms and could wait
  // up to 10 s on a locked database; spooling never touches the database.
  const budget = process.platform === 'darwin' ? 12 : 5;
  assert(perEvent < budget, `per-event cost ${perEvent.toFixed(2)} ms`);
  console.log(`# pi spool write: ${perEvent.toFixed(3)} ms/event`);
});

test('opencode records calls, failures from part state, prompts and usage, once each', async () => {
  const f = fixture('opencode');
  f.run('attach', 'opencode');
  const { MnemoPlugin } = await import(pathToFileURL(join(f.cwd, '.opencode/plugins/mnemo.ts')).href);
  const hooks = await MnemoPlugin({ directory: f.cwd, worktree: f.cwd });
  const sessionID = 'oc-1';
  const event = (type, properties) => hooks.event({ event: { type, properties } });
  await event('session.created', { info: { id: sessionID } });
  await hooks['chat.message']({ sessionID, messageID: 'u1', model: { providerID: 'anthropic', modelID: 'claude-opus-5-5' } },
    { message: {}, parts: [{ type: 'text', text: 'PROMPT' }, { type: 'text', text: 'SYNTHETIC', synthetic: true }, { type: 'file', url: 'x' }] });
  await hooks['tool.execute.before']({ tool: 'bash', sessionID, callID: 'c1' }, { args: { command: 'pwd' } });
  await hooks['tool.execute.after']({ tool: 'bash', sessionID, callID: 'c1', args: { command: 'pwd' } },
    { title: 'pwd', output: '/work', metadata: { exit: 0 } });
  await hooks['tool.execute.before']({ tool: 'read', sessionID, callID: 'c2' }, { args: { filePath: '/nope' } });
  const failed = { type: 'tool', tool: 'read', callID: 'c2', id: 'p2', sessionID,
    state: { status: 'error', input: { filePath: '/nope' }, error: 'File not found: /nope', time: { start: 1000, end: 1250 } } };
  await event('message.part.updated', { part: failed });
  await event('message.part.updated', { part: failed }); // repeated update: recorded once
  await event('message.part.updated', { part: { ...failed, state: { ...failed.state, status: 'running' } } });
  const assistant = { id: 'a1', sessionID, role: 'assistant', providerID: 'anthropic', modelID: 'claude-opus-5-5', cost: 0.0123,
    tokens: { input: 100, output: 40, reasoning: 10, cache: { read: 5000, write: 200 } }, time: { created: 1 }, finish: 'stop' };
  await event('message.updated', { info: assistant }); // not completed yet
  await event('message.updated', { info: { ...assistant, time: { created: 1, completed: 2 } } });
  await event('message.updated', { info: { ...assistant, time: { created: 1, completed: 2 } } });
  await event('session.idle', { sessionID });
  const events = f.events();
  assert.deepEqual(events.map(e => e.type), ['session.created', 'chat.message', 'tool.execute.before', 'tool.execute.after',
    'tool.execute.before', 'tool.error', 'assistant.usage', 'session.idle']);
  assert(!JSON.stringify(events).includes('SYNTHETIC'));
  assert.deepEqual(events[1].payload.text, ['PROMPT']);
  assert.equal(events[0].source_session_id, sessionID);
  const actions = JSON.parse(f.run('--json', 'actions'));
  assert.deepEqual(actions.map(a => [a.tool_name, a.state, a.tool_error]), [['bash', 'result_observed', false], ['read', 'result_observed', true]]);
  assert.equal(actions[0].exit_code, 0);
  assert.equal(actions[1].reported_duration_ms, 250);
  const failure = JSON.parse(f.run('--json', 'action', '--output', actions[1].id));
  assert.equal(failure.output.text, 'File not found: /nope');
  const cost = JSON.parse(f.run('--json', 'cost', '--session', events[0].session_id, '--details'));
  assert.equal(cost.records.length, 1);
  const r = cost.records[0];
  assert.equal(r.provider, 'anthropic');
  assert.equal(r.model, 'claude-opus-5-5');
  assert.deepEqual([r.usage.input, r.usage.output, r.usage.reasoning, r.usage.cache_read, r.usage.cache_write], [100, 50, 10, 5000, 200]);
  assert.equal(JSON.parse(r.reported_cost).total, 0.0123);
});

test('opencode capture failures never fail the hook', async () => {
  const f = fixture('opencode-fail');
  f.run('attach', 'opencode');
  const { MnemoPlugin } = await import(pathToFileURL(join(f.cwd, '.opencode/plugins/mnemo.ts')).href);
  const pending = join(root, 'oc-pending');
  mkdirSync(pending);
  process.env.MNEMO_CAPTURE_STATUS_DIR = pending;
  let hooks;
  try { hooks = await MnemoPlugin({ directory: f.cwd }); } finally { delete process.env.MNEMO_CAPTURE_STATUS_DIR; }
  rmSync(join(f.cwd, '.mnemo'), { recursive: true, force: true }); // the recorder disappears
  await hooks['tool.execute.before']({ tool: 'bash', sessionID: 's', callID: 'c' }, { args: { command: 'pwd' } });
  assert.equal(readdirSync(pending).length, 1, 'the failed receipt stays pending for mnemo run');
});

test('opencode stays bounded: evicted repeats are still recorded once', async () => {
  const f = fixture('opencode-bounded');
  f.run('attach', 'opencode');
  process.env.MNEMO_OPENCODE_SEEN_LIMIT = '2';
  let hooks;
  try {
    const { MnemoPlugin } = await import(pathToFileURL(join(f.cwd, '.opencode/plugins/mnemo.ts')).href + '?bounded');
    hooks = await MnemoPlugin({ directory: f.cwd });
  } finally { delete process.env.MNEMO_OPENCODE_SEEN_LIMIT; }
  const usage = (id) => hooks.event({ event: { type: 'message.updated', properties: { info: {
    id, sessionID: 'b', role: 'assistant', providerID: 'openai', modelID: 'gpt-5.5', cost: 0,
    tokens: { input: 1, output: 1, reasoning: 0, cache: { read: 0, write: 0 } }, time: { created: 1, completed: 2 } } } } });
  for (const id of ['m1', 'm2', 'm3', 'm1', 'm2', 'm3']) await usage(id); // m1, m2 evicted, then repeated
  const recorded = f.events().filter(e => e.type === 'assistant.usage');
  assert.equal(recorded.length, 3, 'the recorder deduplicates what the bounded set forgot');
});
