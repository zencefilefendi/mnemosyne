// mnemo-adapter=1
// Installed OMP ExtensionAPI: factories are rebound for every subagent runtime.
import { spawn } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import {
  closeSync, fsyncSync, lstatSync, mkdirSync, mkdtempSync, openSync, renameSync, rmdirSync, unlinkSync, writeSync,
} from "node:fs";
import { isAbsolute, join } from "node:path";
import type { ExtensionAPI, ExtensionContext, ExtensionEvent } from "@oh-my-pi/pi-coding-agent";

const attachedProject = ""; // mnemo-project
const attachedExecutable = "mnemo"; // mnemo-executable

// Durable hand-off in the format mnemo-hook writes (spool envelope v2): the
// file is fsynced and atomically renamed before the event returns, so the
// agent never waits on SQLite. A detached drainer commits it.
let lastName = 0n;
function spoolWrite(project: string, envelope: Record<string, string>, payload: string): void {
  const base = join(project, ".mnemo");
  if (!lstatSync(base, { throwIfNoEntry: false })?.isDirectory()) throw new Error("project is not initialized");
  const dir = join(base, "spool");
  try {
    mkdirSync(dir, { mode: 0o700 });
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== "EEXIST") throw error;
  }
  if (!lstatSync(dir).isDirectory()) throw new Error("spool is not a local directory");
  // Names sort in receipt order, also within one millisecond.
  let ns = BigInt(Date.now()) * 1000000n;
  if (ns <= lastName) ns = lastName + 1n;
  lastName = ns;
  const fields: Record<string, string | number> = { v: 2, received_at: new Date(Number(ns / 1000000n)).toISOString() };
  for (const [key, value] of Object.entries(envelope)) if (value) fields[key] = value;
  const data = Buffer.from(JSON.stringify(fields) + "\n" + payload);
  const name = `${ns.toString().padStart(19, "0")}-${randomBytes(8).toString("hex")}.${envelope.harness}.json`;
  const tmp = join(dir, ".tmp-" + randomBytes(8).toString("hex"));
  const fd = openSync(tmp, "wx", 0o600);
  try {
    for (let offset = 0; offset < data.length;) offset += writeSync(fd, data, offset);
    fsyncSync(fd);
  } catch (error) {
    closeSync(fd);
    unlinkSync(tmp);
    throw error;
  }
  closeSync(fd);
  renameSync(tmp, join(dir, name));
  try {
    const handle = openSync(dir, "r");
    try { fsyncSync(handle); } finally { closeSync(handle); }
  } catch {
    // Directory fsync is unsupported on some filesystems; the file is synced.
  }
}

// Start a drainer at most once a second, with a trailing start so the last
// event of a burst is never left waiting. A running drainer holds the lock
// and the new one exits at once; drainers re-scan after releasing it.
function drainer(bin: string) {
  let last = 0;
  let timer: ReturnType<typeof setTimeout> | undefined;
  const start = (project: string) => {
    last = Date.now();
    const env = { ...process.env };
    delete env.MNEMO_SESSION_ID; // A drainer serves every session.
    try {
      spawn(bin, ["--project", project, "drain"], { detached: true, stdio: "ignore", env }).on("error", () => {}).unref();
    } catch {
      // Best effort: the file is durable and the next start commits it.
    }
  };
  return (project: string, now = false) => {
    const wait = 1000 - (Date.now() - last);
    if (now || wait <= 0) {
      if (timer) clearTimeout(timer);
      timer = undefined;
      start(project);
    } else if (!timer) {
      timer = setTimeout(() => { timer = undefined; start(project); }, wait);
      timer.unref?.();
    }
  };
}

// Recorder diagnostics can contain payload-derived text. Escape terminal controls
// and bound UTF-8 bytes before sending the same message to stderr and the UI.
function terminalDiagnostic(value: string, limit = 2048): string {
  let text = "";
  let bytes = 0;
  for (const character of value) {
    const safe = /[\p{Cc}\p{Cf}\u2028\u2029]/u.test(character)
      ? `\\u${character.codePointAt(0)!.toString(16).padStart(4, "0")}` : character;
    const size = Buffer.byteLength(safe);
    if (bytes + size > limit - 3) return text + "...";
    text += safe;
    bytes += size;
  }
  return text;
}

export default function mnemo(pi: ExtensionAPI) {
  // Snapshot routing once: later cwd changes must not redirect observations.
  const key = Symbol.for("mnemo.extension.instances");
  const globals = globalThis as typeof globalThis & { [key: symbol]: WeakSet<object> | undefined };
  const instances = globals[key] ??= new WeakSet<object>();
  if (instances.has(pi)) return;
  const project = process.env.MNEMO_PROJECT || attachedProject;
  const executable = process.env.MNEMO_BIN || attachedExecutable;
  const captureSession = process.env.MNEMO_SESSION_ID || randomUUID();
  const statusDir = process.env.MNEMO_CAPTURE_STATUS_DIR;
  if (!project || !isAbsolute(project) || !isAbsolute(executable)) {
    throw new Error("mnemo requires absolute MNEMO_PROJECT and MNEMO_BIN (or project attach)");
  }
  instances.add(pi);
  const kick = drainer(executable);

  function record(event: ExtensionEvent, ctx: ExtensionContext): void {
    // A pending receipt survives errors caught by OMP.
    // Each event owns its marker, so concurrent subagents cannot clear a failure.
    let pending: string | undefined;
    try {
      if (statusDir) pending = mkdtempSync(join(statusDir, "omp-"));
      spoolWrite(project, {
        harness: "omp", session: captureSession, source_session: ctx.sessionManager.getSessionId(), cwd: ctx.cwd,
        agent: ctx.agent.id, parent_agent: ctx.agent.parentId ?? "",
      }, JSON.stringify(event));
      if (pending) rmdirSync(pending);
      kick(project, event.type === "session_shutdown");
    } catch (error) {
      const type = terminalDiagnostic(event.type, 128);
      const detail = error instanceof Error ? error.message : "unknown recorder error";
      const message = terminalDiagnostic(`mnemo capture failed (${type}): ${detail}`);
      process.stderr.write(message + "\n");
      if (ctx.hasUI) ctx.ui.notify(message, "error");
      throw new Error(message);
    }
  }

  pi.on("session_start", record);
  pi.on("session_before_switch", record);
  pi.on("session_switch", record);
  pi.on("session_before_branch", record);
  pi.on("session_branch", record);
  pi.on("session_before_tree", record);
  pi.on("session_tree", record);
  pi.on("session_before_compact", record);
  pi.on("session.compacting", record);
  pi.on("session_compact", record);
  pi.on("session_shutdown", record);
  // This hook repeats the entire conversation before each request.
  if (process.env.MNEMO_FULL_CONTEXT === "1") pi.on("context", record);
  pi.on("before_provider_request", record);
  pi.on("after_provider_response", record);
  pi.on("before_agent_start", record);
  pi.on("before_subagent_spawn", record);
  pi.on("agent_start", record);
  pi.on("agent_end", record);
  pi.on("session_stop", record);
  pi.on("turn_start", record);
  pi.on("turn_end", record);
  pi.on("message_start", record);
  pi.on("message_end", record);
  // Intentionally omit per-token message_update; finalized messages are complete.
  pi.on("tool_call", record);
  pi.on("tool_result", record);
  pi.on("tool_execution_start", record);
  pi.on("tool_execution_update", record);
  pi.on("tool_execution_end", record);
  pi.on("tool_approval_requested", record);
  pi.on("tool_approval_resolved", record);
  pi.on("auto_compaction_start", record);
  pi.on("auto_compaction_end", record);
  pi.on("auto_retry_start", record);
  pi.on("auto_retry_end", record);
  pi.on("input", record);
  pi.on("user_bash", record);
  pi.on("user_python", record);
}
