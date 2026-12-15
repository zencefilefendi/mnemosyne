// mnemo-adapter=1
// Installed OMP ExtensionAPI: factories are rebound for every subagent runtime.
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { mkdtempSync, rmdirSync } from "node:fs";
import { isAbsolute, join } from "node:path";
import type { ExtensionAPI, ExtensionContext, ExtensionEvent } from "@oh-my-pi/pi-coding-agent";

const attachedProject = ""; // mnemo-project
const attachedExecutable = "mnemo"; // mnemo-executable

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

  function record(event: ExtensionEvent, ctx: ExtensionContext): void {
    const args = ["--project", project, "ingest", "--harness", "omp", "--session", captureSession,
      "--source-session", ctx.sessionManager.getSessionId(), "--cwd", ctx.cwd,
      "--agent", ctx.agent.id];
    if (ctx.agent.parentId) args.push("--parent-agent", ctx.agent.parentId);
    // A pending receipt survives errors caught by OMP and recorder timeouts.
    // Each event owns its marker, so concurrent subagents cannot clear a failure.
    let pending: string | undefined;
    try {
      if (statusDir) pending = mkdtempSync(join(statusDir, "omp-"));
      // message_end notifications are detached by OMP: a synchronous child is
      // deliberate so exit cannot overtake the durable commit acknowledgement.
      const result = spawnSync(executable, args, {
        input: JSON.stringify(event), encoding: "utf8", timeout: 10000,
        maxBuffer: 1024 * 1024, stdio: ["pipe", "ignore", "pipe"], shell: false,
      });
      if (result.error || result.status !== 0) {
        const error = result.error ? `, error ${result.error.code || "spawn error"}` : "";
        const stderr = result.stderr ? `; recorder stderr: ${result.stderr.slice(0, 2048)}` : "";
        throw new Error(`status ${result.status}, signal ${result.signal}${error}${stderr}`);
      }
      if (pending) rmdirSync(pending);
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
