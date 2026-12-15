// atel-adapter=1
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { lstatSync, mkdtempSync, readFileSync, rmdirSync } from "node:fs";
import { dirname, isAbsolute, join } from "node:path";
import type { ExtensionAPI, ExtensionContext } from "@earendil-works/pi-coding-agent";

const attachedProject = ""; // atel-project
const attachedExecutable = "atel"; // atel-executable
const instances = Symbol.for("atel.pi.instances");

// Discovery never creates a directory or follows a recorder symlink.
function discover(cwd: string): string {
  for (let root = cwd; isAbsolute(root); root = dirname(root)) {
    const dir = join(root, ".atel");
    const marker = lstatSync(dir, { throwIfNoEntry: false });
    if (marker && !marker.isDirectory()) return "";
    const db = marker && lstatSync(join(dir, "events.sqlite"), { throwIfNoEntry: false });
    if (db) return db.isFile() ? root : "";
    if (dirname(root) === root) break;
  }
  return "";
}

function localAdapter(cwd: string): boolean {
  const path = join(cwd, ".pi", "extensions", "atel.ts");
  return !!lstatSync(path, { throwIfNoEntry: false })?.isFile() &&
    readFileSync(path, "utf8").startsWith("// atel-adapter=1\n");
}

export default function atel(pi: ExtensionAPI) {
  const auto = !attachedProject;
  if (!auto) {
    const globals = globalThis as typeof globalThis & { [instances]?: WeakSet<object> };
    const seen = globals[instances] ??= new WeakSet<object>();
    if (seen.has(pi)) return;
    seen.add(pi);
  }
  const statusDir = process.env.ATEL_CAPTURE_STATUS_DIR;
  if (auto && statusDir) return; // atel run supplies its own extension.
  let project = auto ? "" : process.env.ATEL_PROJECT || attachedProject;
  const bin = auto ? attachedExecutable : process.env.ATEL_BIN || attachedExecutable;
  if ((!auto && !isAbsolute(project)) || !isAbsolute(bin)) throw new Error("atel: invalid recorder path");
  const launchSession = !auto && process.env.ATEL_SESSION_ID;
  let session = launchSession || randomUUID();
  const captureTools = process.env.ATEL_PI_TOOLS !== "0";
  // Preserve the original metadata-only switch unless explicitly overridden.
  const capturePrompts = process.env.ATEL_PI_PROMPTS === undefined ? captureTools : process.env.ATEL_PI_PROMPTS === "1";
  const captureUsage = process.env.ATEL_PI_USAGE === undefined ? captureTools : process.env.ATEL_PI_USAGE === "1";
  const capture = { toolCapture: captureTools ? "full" : "metadata", capturePrompts, captureUsage };
  const offMarker = "atel.capture-off.v1";
  const onMarker = "atel.capture-on.v1";
  let disabled = false;
  function record(ctx: ExtensionContext, event: Record<string, unknown>) {
    if (!project || disabled) return;
    try {
      ingest(ctx, event);
    } catch (error) {
      if (ctx.mode === "tui") ctx.ui.setStatus("atel", "atel: capture error");
      throw error;
    }
    if (ctx.mode === "tui" && event.type === "session_start") {
      ctx.ui.setStatus("atel", "● atel REC");
    }
  }
  function ingest(ctx: ExtensionContext, event: Record<string, unknown>) {
    const pending = statusDir && mkdtempSync(join(statusDir, "pi-"));
    const result = spawnSync(bin, ["--project", project, "ingest", "--harness", "pi", "--session", session,
      "--source-session", ctx.sessionManager.getSessionId(), "--cwd", ctx.cwd], {
      input: JSON.stringify(event), stdio: ["pipe", "ignore", "ignore"], timeout: 10000,
    });
    if (result.error || result.status !== 0) {
      process.stderr.write(`atel: failed to record ${event.type}\n`);
      throw new Error(`atel: failed to record ${event.type}`);
    }
    if (pending) rmdirSync(pending);
  }
  pi.on("session_start", (e, ctx) => {
    if (auto) {
      project = discover(ctx.cwd);
      // Existing project installs already subscribe to the same events.
      if (project && ctx.isProjectTrusted() && localAdapter(ctx.cwd)) project = "";
    }
    if (!project) return;
    // Pi can reuse this instance across /new and /resume. Only an explicit
    // atel launch owns an execution ID across those lifecycle boundaries.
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
    pi.registerCommand("atel", {
      description: "Control recording for this session: /atel on|off",
      handler: async (args, commandCtx) => {
        const action = args.trim();
        if (action === "on") {
          if (disabled) {
            // Confirm delivery before persisting the opt-in or showing REC.
            ingest(commandCtx, { type: "capture.resumed", ...capture });
            pi.appendEntry(onMarker, sourceSession);
            disabled = false;
            if (commandCtx.mode === "tui") commandCtx.ui.setStatus("atel", "● atel REC");
          }
          commandCtx.ui.notify("Atel is on for this session.", "info");
          return;
        }
        if (action !== "off") {
          commandCtx.ui.notify("Usage: /atel on|off", "info");
          return;
        }
        if (!disabled) {
          disabled = true;
          commandCtx.ui.setStatus("atel", undefined);
          pi.appendEntry(offMarker, sourceSession);
        }
        commandCtx.ui.notify("Atel is off for this session.", "info");
      },
    });
    record(ctx, { type: e.type, reason: e.reason, ...capture });
  });
  pi.on("session_shutdown", (e, ctx) => {
    try {
      record(ctx, { type: e.type, reason: e.reason });
    } finally {
      if (project && ctx.mode === "tui") ctx.ui.setStatus("atel", undefined);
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
