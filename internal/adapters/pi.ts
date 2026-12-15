// mnemo-adapter=1
import { spawn } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import {
  closeSync, fsyncSync, lstatSync, mkdirSync, mkdtempSync, openSync, readFileSync, renameSync, rmdirSync, unlinkSync, writeSync,
} from "node:fs";
import { dirname, isAbsolute, join } from "node:path";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const attachedProject = ""; // mnemo-project
const attachedExecutable = "mnemo"; // mnemo-executable
const instances = Symbol.for("mnemo.pi.instances");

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

// Discovery never creates a directory or follows a recorder symlink.
function discover(cwd: string): string {
  for (let root = cwd; isAbsolute(root); root = dirname(root)) {
    const dir = join(root, ".mnemo");
    const marker = lstatSync(dir, { throwIfNoEntry: false });
    if (marker && !marker.isDirectory()) return "";
    const db = marker && lstatSync(join(dir, "events.sqlite"), { throwIfNoEntry: false });
    if (db) return db.isFile() ? root : "";
    if (dirname(root) === root) break;
  }
  return "";
}

function localAdapter(cwd: string): boolean {
  const path = join(cwd, ".pi", "extensions", "mnemo.ts");
  return !!lstatSync(path, { throwIfNoEntry: false })?.isFile() &&
    readFileSync(path, "utf8").startsWith("// mnemo-adapter=1\n");
}

export default function mnemo(pi: ExtensionAPI) {
  const auto = !attachedProject;
  if (!auto) {
    const globals = globalThis as typeof globalThis & { [instances]?: WeakSet<object> };
    const seen = globals[instances] ??= new WeakSet<object>();
    if (seen.has(pi)) return;
    seen.add(pi);
  }
  const statusDir = process.env.MNEMO_CAPTURE_STATUS_DIR;
  if (auto && statusDir) return; // mnemo run supplies its own extension.
  let project = auto ? "" : process.env.MNEMO_PROJECT || attachedProject;
  const bin = auto ? attachedExecutable : process.env.MNEMO_BIN || attachedExecutable;
  if ((!auto && !isAbsolute(project)) || !isAbsolute(bin)) throw new Error("mnemo: invalid recorder path");
  const launchSession = !auto && process.env.MNEMO_SESSION_ID;
  let session = launchSession || randomUUID();
  const captureTools = process.env.MNEMO_PI_TOOLS !== "0";
  // Preserve the original metadata-only switch unless explicitly overridden.
  const capturePrompts = process.env.MNEMO_PI_PROMPTS === undefined ? captureTools : process.env.MNEMO_PI_PROMPTS === "1";
  const captureUsage = process.env.MNEMO_PI_USAGE === undefined ? captureTools : process.env.MNEMO_PI_USAGE === "1";
  const capture = { toolCapture: captureTools ? "full" : "metadata", capturePrompts, captureUsage };
  const offMarker = "mnemo.capture-off.v1";
  const onMarker = "mnemo.capture-on.v1";
  let disabled = false;
  const kick = drainer(bin);
  function record(ctx: ExtensionContext, event: Record<string, unknown>) {
    if (!project || disabled) return;
    try {
      ingest(ctx, event);
    } catch (error) {
      if (ctx.mode === "tui") ctx.ui.setStatus("mnemo", "mnemo: capture error");
      throw error;
    }
    if (ctx.mode === "tui" && event.type === "session_start") {
      ctx.ui.setStatus("mnemo", "● mnemo REC");
    }
  }
  function ingest(ctx: ExtensionContext, event: Record<string, unknown>) {
    const pending = statusDir && mkdtempSync(join(statusDir, "pi-"));
    try {
      spoolWrite(project, { harness: "pi", session, source_session: ctx.sessionManager.getSessionId(), cwd: ctx.cwd },
        JSON.stringify(event));
    } catch (error) {
      process.stderr.write(`mnemo: failed to record ${event.type}\n`);
      throw new Error(`mnemo: failed to record ${event.type}`, { cause: error });
    }
    if (pending) rmdirSync(pending);
    kick(project, event.type === "session_shutdown");
  }
  pi.on("session_start", (e, ctx) => {
    if (auto) {
      project = discover(ctx.cwd);
      // Existing project installs already subscribe to the same events.
      if (project && ctx.isProjectTrusted() && localAdapter(ctx.cwd)) project = "";
    }
    if (!project) return;
    // Pi can reuse this instance across /new and /resume. Only an explicit
    // mnemo launch owns an execution ID across those lifecycle boundaries.
    if (!launchSession) session = randomUUID();
    const sourceSession = ctx.sessionManager.getSessionId();
    // A reused extension instance must not carry another session's choice.
    disabled = false;
    for (const entry of ctx.sessionManager.getEntries()) {
      if (entry.type !== "custom" || entry.data !== sourceSession) continue;
      // Preserve recording consent when resuming a pre-rename session.
      if (entry.customType === offMarker || entry.customType === "telemetry.capture-off.v1") disabled = true;
      if (entry.customType === onMarker || entry.customType === "telemetry.capture-on.v1") disabled = false;
    }
    // Only the recorder that owns this session registers the command.
    pi.registerCommand("mnemo", {
      description: "Control recording for this session: /mnemo on|off",
      handler: async (args, commandCtx) => {
        const action = args.trim();
        if (action === "on") {
          if (disabled) {
            // Confirm delivery before persisting the opt-in or showing REC.
            ingest(commandCtx, { type: "capture.resumed", ...capture });
            pi.appendEntry(onMarker, sourceSession);
            disabled = false;
            if (commandCtx.mode === "tui") commandCtx.ui.setStatus("mnemo", "● mnemo REC");
          }
          commandCtx.ui.notify("Mnemo is on for this session.", "info");
          return;
        }
        if (action !== "off") {
          commandCtx.ui.notify("Usage: /mnemo on|off", "info");
          return;
        }
        if (!disabled) {
          disabled = true;
          commandCtx.ui.setStatus("mnemo", undefined);
          pi.appendEntry(offMarker, sourceSession);
        }
        commandCtx.ui.notify("Mnemo is off for this session.", "info");
      },
    });
    record(ctx, { type: e.type, reason: e.reason, ...capture });
  });
  pi.on("session_shutdown", (e, ctx) => {
    try {
      record(ctx, { type: e.type, reason: e.reason });
    } finally {
      if (project && ctx.mode === "tui") ctx.ui.setStatus("mnemo", undefined);
    }
  });
  pi.on("turn_start", (e, ctx) => record(ctx, { type: e.type, turnIndex: e.turnIndex }));
  pi.on("turn_end", (e, ctx) => record(ctx, { type: e.type, turnIndex: e.turnIndex }));
  // Observe finalized messages once, not raw input commands, stream deltas,
  // provider requests, or the copy of the final response in turn_end.
  pi.on("message_end", (e, ctx) => {
    if (!project || disabled) return;
    const m = e.message;
    if (m.role === "user" && capturePrompts) {
      const content = typeof m.content === "string" ? m.content : m.content
        .filter(part => part.type === "text")
        .map(part => ({ type: "text", text: part.text }));
      if (content.length === 0) return;
      record(ctx, { type: e.type, message: { role: m.role, content, timestamp: m.timestamp } });
    } else if (m.role === "assistant" && captureUsage) {
      // Do not persist assistant content, diagnostics, error text, or headers.
      // Keep a completion even when the provider did not supply counters.
      const u = m.usage;
      const cost = u?.cost;
      record(ctx, { type: e.type, message: {
        role: m.role, provider: m.provider, api: m.api, model: m.model,
        responseModel: m.responseModel, responseId: m.responseId, stopReason: m.stopReason,
        timestamp: m.timestamp, durationMs: m.durationMs,
        usage: u && {
          input: u.input, output: u.output, cacheRead: u.cacheRead, cacheWrite: u.cacheWrite,
          cacheWrite1h: u.cacheWrite1h, reasoning: u.reasoning, imageOutput: u.imageOutput,
          totalTokens: u.totalTokens,
          cost: cost && {
            input: cost.input, output: cost.output, cacheRead: cost.cacheRead, cacheWrite: cost.cacheWrite,
            total: cost.total, totalFromProvider: cost.totalFromProvider,
          },
        },
      } });
    }
  });
  // Allowlist fields rather than forwarding the entire host event. Omitted
  // payloads must remain distinguishable from an explicit JSON null result.
  pi.on("tool_execution_start", (e, ctx) => record(ctx, {
    type: e.type, toolCallId: e.toolCallId, toolName: e.toolName, parentToolCallId: e.parentToolCallId,
    args: captureTools ? e.args : undefined,
  }));
  pi.on("tool_execution_end", (e, ctx) => record(ctx, {
    type: e.type, toolCallId: e.toolCallId, toolName: e.toolName, parentToolCallId: e.parentToolCallId,
    isError: e.isError, durationMs: e.durationMs, result: captureTools ? e.result : undefined,
  }));
}
