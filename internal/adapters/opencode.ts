// mnemo-adapter=1
// opencode plugin (opencode 1.19): tool calls, failures, prompts and model
// usage, spooled durably for the recorder. Hooks are awaited by opencode, so
// each one only writes a file; a detached drainer does the database work.
import { spawn } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import {
  closeSync, fsyncSync, lstatSync, mkdirSync, mkdtempSync, openSync, renameSync, rmdirSync, unlinkSync, writeSync,
} from "node:fs";
import { isAbsolute, join } from "node:path";

const attachedProject = ""; // mnemo-project
const attachedExecutable = "mnemo"; // mnemo-executable
const seenLimit = Number(process.env.MNEMO_OPENCODE_SEEN_LIMIT) || 10000;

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

type Ctx = { directory: string; worktree?: string };

export const MnemoPlugin = async (ctx: Ctx) => {
  const project = process.env.MNEMO_PROJECT || attachedProject;
  const bin = process.env.MNEMO_BIN || attachedExecutable;
  if (!isAbsolute(project) || !isAbsolute(bin)) throw new Error("mnemo: invalid recorder path");
  const statusDir = process.env.MNEMO_CAPTURE_STATUS_DIR;
  const launch = process.env.MNEMO_SESSION_ID;
  const kick = drainer(bin);
  // One capture execution per opencode session tree: subagent sessions join
  // their parent's execution.
  const executions = new Map<string, string>();
  const parents = new Map<string, string>();
  const execution = (sessionID: string): string => {
    if (launch) return launch;
    const parent = parents.get(sessionID);
    if (parent) return execution(parent);
    let id = executions.get(sessionID);
    if (!id) executions.set(sessionID, id = randomUUID());
    return id;
  };
  // Results and usage already recorded, bounded for long-lived servers: the
  // oldest keys go first. The recorder's source event IDs remain the
  // authority on duplicates; this only spares it the obvious repeats.
  const seen = new Set<string>();
  const remember = (key: string) => {
    seen.add(key);
    if (seen.size > seenLimit) seen.delete(seen.values().next().value as string);
  };
  const record = (sessionID: string, event: Record<string, unknown>) => {
    if (!sessionID) return;
    // opencode awaits plugin hooks, and a hook that throws can fail the
    // tool call itself: capture may fail, but it must never steer the agent.
    // A failure is reported on stderr and, under mnemo run, stays visible as
    // a pending receipt that makes the launcher report incomplete capture.
    let pending: string | undefined;
    try {
      if (statusDir) pending = mkdtempSync(join(statusDir, "opencode-"));
      spoolWrite(project, { harness: "opencode", session: execution(sessionID), source_session: sessionID, cwd: ctx.directory },
        JSON.stringify({ ...event, sessionID }));
      if (pending) rmdirSync(pending);
      kick(project, event.type === "session.deleted");
    } catch {
      process.stderr.write(`mnemo: failed to record ${String(event.type)}\n`);
    }
  };
  return {
    event: async ({ event }: { event: { type: string; properties: any } }) => {
      const p = event.properties || {};
      switch (event.type) {
        case "session.created": {
          const info = p.info || {};
          if (info.parentID) parents.set(info.id, info.parentID);
          record(info.id, { type: event.type, parentID: info.parentID || undefined });
          return;
        }
        case "session.idle":
        case "session.compacted":
          record(p.sessionID, { type: event.type });
          return;
        case "session.deleted":
          record(p.info?.id, { type: event.type });
          return;
        case "session.error":
          record(p.sessionID, { type: event.type, error: p.error?.name });
          return;
        case "message.part.updated": {
          // Failed tools never reach tool.execute.after: their part does.
          const part = p.part || {};
          if (part.type !== "tool" || part.state?.status !== "error") return;
          // The task tool announces part.id as its call ID.
          const callID = part.tool === "task" ? part.id : part.callID;
          if (seen.has("error:" + callID)) return;
          remember("error:" + callID);
          record(part.sessionID, { type: "tool.error", tool: part.tool, callID, input: part.state.input,
            error: part.state.error, time: part.state.time });
          return;
        }
        case "message.updated": {
          // Allowlist usage metadata: never message content.
          const m = p.info || {};
          if (m.role !== "assistant" || !m.time?.completed || seen.has("usage:" + m.id)) return;
          remember("usage:" + m.id);
          record(m.sessionID, { type: "assistant.usage", eventId: "usage:" + m.id, messageID: m.id,
            providerID: m.providerID, modelID: m.modelID, tokens: m.tokens, cost: m.cost, finish: m.finish,
            error: m.error?.name });
          return;
        }
      }
    },
    "chat.message": async (input: any, output: any) => {
      const text = (output?.parts || []).filter((part: any) => part.type === "text" && !part.synthetic).map((part: any) => part.text);
      record(input.sessionID, { type: "chat.message", messageID: input.messageID, model: input.model, text });
    },
    "tool.execute.before": async (input: any, output: any) => {
      record(input.sessionID, { type: "tool.execute.before", tool: input.tool, callID: input.callID, args: output?.args });
    },
    "tool.execute.after": async (input: any, output: any) => {
      record(input.sessionID, { type: "tool.execute.after", tool: input.tool, callID: input.callID, args: input.args,
        title: output?.title, output: output?.output, metadata: output?.metadata });
    },
  };
};
