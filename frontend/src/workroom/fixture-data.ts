import type { JoinSnapshot, PlanItem, RoomEvent, SequencedFrame, TokenDelta } from "../lib/wire-schemas.ts";

export const FIXTURE_WORKROOM = "0193ad10-0000-7000-8000-00000000f1c7";
export const FIXTURE_WRITER_RUN = "0193ad10-0000-7000-8000-00000000a001";
export const FIXTURE_INSTANCE_ID = "0193ad10-0000-7000-8000-00000000b001";
export const FIXTURE_WORKTREE_ID = "0193ad10-0000-7000-8000-00000000c001";
export const FIXTURE_PLAN: readonly PlanItem[] = [
  { item_key: "posix-inode", title: "Replace path-string hashing with POSIX st_dev + st_ino", state: "done", ordinal: 0 },
  { item_key: "win-vol", title: "Implement Windows VolumeSerialNumber + FileIndex", state: "in_progress", ordinal: 1 },
  { item_key: "bind-mounts", title: "Verify race-free lock acquisition across bind mounts", state: "pending", ordinal: 2 },
];

function mulberry32(seed: number): () => number {
  let a = seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

const WORDS = (
  "worktree writer lock fence generation snapshot replay contiguous sequence reducer channel quarantine redaction " +
  "inode volume serial junction bind mount alias resolve verify receipt fidelity handoff driver relay takeover " +
  "pending synced rejected cut watermark buffer catch-up stream token chunk finalize window anchor measure"
).split(" ");
const HUMANS = [
  { id: "0193ad10-0000-7000-8000-0000000000a1", name: "Alice" },
  { id: "0193ad10-0000-7000-8000-0000000000b2", name: "Bob" },
  { id: "0193ad10-0000-7000-8000-0000000000ff", name: "Han" },
] as const;
const AGENTS = ["codex", "claude_code", "omp"] as const;

const uuidFrom = (prefix: string, value: number): string => `${prefix}${value.toString(16).padStart(12, "0")}`;

/** Deterministic contract-shaped UUIDv7 event id for fixture seq `seq`. */
export function fixtureEventId(seq: number, seed = 1): string {
  return uuidFrom("0193ad11-0000-7000-8000-", seed * 1_000_000 + seq);
}

function sentence(rand: () => number, words: number): string {
  const out: string[] = [];
  for (let i = 0; i < words; i += 1) out.push(WORDS[Math.floor(rand() * WORDS.length)] ?? "lock");
  const text = out.join(" ");
  return `${text.charAt(0).toUpperCase()}${text.slice(1)}.`;
}

function prose(rand: () => number): string {
  const target = 120 + Math.floor(rand() * 780);
  let body = "";
  while (body.length < target) {
    const s = sentence(rand, 6 + Math.floor(rand() * 12));
    body += body.length === 0 ? s : rand() < 0.15 ? `\n\n${s}` : rand() < 0.2 ? ` Use \`${WORDS[Math.floor(rand() * WORDS.length)] ?? "x"}\` here. ${s}` : ` ${s}`;
  }
  return body.slice(0, 900);
}

const CODE_LINES: Record<string, readonly string[]> = {
  ts: [
    "export function reconcile(seq: number, frames: readonly Frame[]): number {",
    "  const pending = new Map<number, Frame>();",
    "  for (const frame of frames) pending.set(frame.seq, frame);",
    "  while (pending.has(seq + 1)) seq += 1;",
    "  return seq;",
    "}",
    "const limit = Math.min(64, pending.size); // bounded buffer",
  ],
  elixir: [
    "def handle_in(\"command\", %{\"client_msg_id\" => id} = params, socket) do",
    "  with {:ok, receipt} <- Workrooms.apply(socket.assigns.room, id, params) do",
    "    {:reply, {:ok, receipt}, socket}",
    "  end",
    "end",
    "Repo.transaction(fn -> Workroom.lock!(room_id) end)",
  ],
  go: [
    "func HostIdentity(gitDir string) (string, error) {",
    "\tvar st syscall.Stat_t",
    "\tif err := syscall.Stat(gitDir, &st); err != nil {",
    "\t\treturn \"\", fmt.Errorf(\"stat git-dir: %w\", err)",
    "\t}",
    "\treturn fmt.Sprintf(\"posix:%x:%x\", st.Dev, st.Ino), nil",
    "}",
  ],
};

function codeBlock(rand: () => number): string {
  const langs = ["ts", "elixir", "go"] as const;
  const lang = langs[Math.floor(rand() * langs.length)] ?? "ts";
  const pool = CODE_LINES[lang] ?? [];
  const lines = 20 + Math.floor(rand() * 61);
  const body: string[] = [];
  for (let i = 0; i < lines; i += 1) body.push(pool[Math.floor(rand() * pool.length)] ?? "");
  return `${sentence(rand, 8)}\n\n\`\`\`${lang}\n${body.join("\n")}\n\`\`\``;
}

function diffBlock(rand: () => number): string {
  const file = `daemon/internal/workspace/identity_${rand() < 0.5 ? "posix" : "windows"}.go`;
  const lines = [`--- a/${file}`, `+++ b/${file}`, "@@ -14,4 +14,6 @@ func HostIdentity", " func HostIdentity(gitDir string) (string, error) {"];
  const removed = 1 + Math.floor(rand() * 3);
  for (let i = 0; i < removed; i += 1) lines.push(`-  clean := filepath.Clean(gitDir) // ${String(i)}`);
  const added = 2 + Math.floor(rand() * 4);
  for (let i = 0; i < added; i += 1) lines.push(`+  resolved, err := filepath.EvalSymlinks(gitDir) // ${String(i)}`);
  lines.push(" }");
  return `Diff receipt for \`${file}\`.\n\n\`\`\`diff\n${lines.join("\n")}\n\`\`\``;
}

/** The contract-valid room event at `seq` for `seed` (pure). */
export function fixtureEvent(seq: number, seed = 1): RoomEvent {
  const rand = mulberry32(seed * 1_000_003 + seq);
  const roll = rand();
  const minute = seq % 60;
  const occurred_at = `2026-12-09T${String(9 + Math.floor(seq / 3600) % 12).padStart(2, "0")}:${String(Math.floor(seq / 60) % 60).padStart(2, "0")}:${String(minute).padStart(2, "0")}Z`;
  const base = {
    schema_version: "symmetry.v2.room_event",
    workroom_id: FIXTURE_WORKROOM,
    seq,
    id: fixtureEventId(seq, seed),
    occurred_at,
  } as const;
  const human = HUMANS[Math.floor(rand() * HUMANS.length)] ?? HUMANS[0];
  const agent = AGENTS[Math.floor(rand() * AGENTS.length)] ?? "codex";
  const runId = uuidFrom("0193ad12-0000-7000-8000-", seq * 2 + seed);
  if (roll < 0.7) {
    const isHuman = rand() < 0.45;
    return {
      ...base,
      kind: "message",
      author_kind: isHuman ? "user" : "agent",
      ...(isHuman ? { author_user_id: human.id } : { author_agent_profile: agent, source_run_id: runId, source_turn_id: `t-${String(seq)}` }),
      payload: { body: prose(rand) },
    };
  }
  if (roll < 0.9) {
    return {
      ...base,
      kind: "message",
      author_kind: "agent",
      author_agent_profile: agent,
      source_run_id: runId,
      source_turn_id: `t-${String(seq)}`,
      payload: { body: codeBlock(rand) },
    };
  }
  const receipt = rand();
  if (receipt < 0.4) {
    return {
      ...base,
      kind: "message",
      author_kind: "agent",
      author_agent_profile: agent,
      source_run_id: runId,
      source_turn_id: `t-${String(seq)}`,
      payload: { body: diffBlock(rand) },
    };
  }
  if (receipt < 0.7) {
    const items: PlanItem[] = FIXTURE_PLAN.map((item, index) => ({
      ...item,
      title: index === 0 ? sentence(rand, 6) : item.title,
      state: index === 0 ? "in_progress" : item.state,
    }));
    return {
      ...base,
      kind: "plan_updated",
      author_kind: "agent",
      author_agent_profile: agent,
      payload: { items, updated_item_key: "win-vol", state: "in_progress" },
    };
  }
  return {
    ...base,
    kind: "switch_receipt",
    author_kind: "system",
    payload: {
      switch_id: uuidFrom("0193ad13-0000-7000-8000-", seq + seed),
      worktree_id: FIXTURE_WORKTREE_ID,
      from_run_id: FIXTURE_WRITER_RUN,
      to_agent_profile: agent,
      stop_proof: {
        run_id: FIXTURE_WRITER_RUN,
        claim_id: uuidFrom("0193ad14-0000-7000-8000-", seq + seed),
        wait_stopped: true,
        os_mechanism: "linux_process_group",
      },
      fidelity: {
        converted: true,
        installed: true,
        loaded: true,
        resumed: true,
        seeded_target_session_id: `target-session-${String(seq)}`,
        observed_native_session_id: `native-${String(seq)}`,
        losses: {
          encrypted_thinking_stripped: 0,
          role_flattened: 0,
          aborted_partial_tool: 0,
          truncated_tool_output: 0,
          fallback_constructed_context: 0,
        },
      },
    },
  };
}

export function fixtureFrames(fromSeq: number, toSeq: number, seed = 1): SequencedFrame[] {
  const frames: SequencedFrame[] = [];
  for (let seq = Math.max(1, fromSeq); seq <= toSeq; seq += 1) frames.push(fixtureEvent(seq, seed));
  return frames;
}

export function fixtureSnapshot(cutSeq: number, windowSize = 100, seed = 1, activeTurns: JoinSnapshot["active_turns"] = []): JoinSnapshot {
  const recent = Math.max(0, Math.min(windowSize, 100));
  return {
    mode: "snapshot",
    room_seq: cutSeq,
    state_version: 1,
    redaction_version: 0,
    recent_events: fixtureFrames(cutSeq - recent + 1, cutSeq, seed),
    finalized_turns: [],
    active_turns: [...activeTurns],
    driver: { driver_user_id: HUMANS[1].id, driver_revision: 3, execution_mode: "interactive", mode_generation: 1 },
    plan: [...FIXTURE_PLAN],
    contract_revision: { revision: 2, body: "Worktree identity writer-lock contract" },
    worktree_claim: {
      instance_id: FIXTURE_INSTANCE_ID,
      worktree_id: FIXTURE_WORKTREE_ID,
      owner_run_id: FIXTURE_WRITER_RUN,
      active_switch_id: null,
      fenced_until_stop_of_run_id: null,
      lock_version: 1,
    },
    gdd_stage: null,
    diff: {
      branch: "main",
      head: "8f4c1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f",
      dirty: true,
      changed_paths: 1,
      patch_preview:
        "--- a/daemon/internal/workspace/identity_posix.go\n+++ b/daemon/internal/workspace/identity_posix.go\n@@ -14,3 +14,4 @@ func HostIdentity\n func HostIdentity(gitDir string) (string, error) {\n-  clean := filepath.Clean(gitDir)\n+  resolved, err := filepath.EvalSymlinks(gitDir)\n }\n",
    },
    active_runs: [{ run_id: FIXTURE_WRITER_RUN, access_mode: "writer", agent_profile: "codex", active_turn_id: "t1", state: "running" }],
    pending_approvals: [],
    artifacts: [],
    latest_switch: null,
  };
}

/** 48-byte chunks of a streaming agent turn that includes closed code fences. */
export function streamChunks(runId: string, turnId: string, count: number, seed = 7): TokenDelta[] {
  const rand = mulberry32(seed);
  let text = "";
  while (text.length < count * 48 + 48) {
    text += rand() < 0.25 ? `\n\n\`\`\`go\n${(CODE_LINES["go"] ?? []).join("\n")}\n\`\`\`\n\n` : `${sentence(rand, 10)} `;
  }
  const chunks: TokenDelta[] = [];
  for (let i = 0; i < count; i += 1) chunks.push({ run_id: runId, turn_id: turnId, chunk_seq: i + 1, text: text.slice(i * 48, i * 48 + 48) });
  return chunks;
}
