/**
 * Goal 0035b — Isolated End-to-End Multi-Daemon Legacy-Fleet Upgrade Rehearsal.
 *
 * Proves the complete sequence on isolated test infrastructure (real PostgreSQL 18,
 * >= 3 real `symmetryd` daemons, real committed-but-uncheckpointed SQLite WAL):
 *   Stage 1: Legacy baseline (`73070bd7`) — legacy Control + legacy `symmetryd` binaries
 *   Stage 2: Compatible bridge (`0035a`+`0035b`, `8c5006fa`) — durable drain across restart + selective blocks
 *   Stage 3: Negative controls + safe drain + read-only attestation + fail-closed cutover gate
 *   Stage 4: Actual final envelope-format candidate HEAD on same PG18 (boots STILL DRAINING,
 *            exits drain after boot, rejects legacy bare receipts without mutation, and settles
 *            + replays valid `{run_id, fence, stop_proof}` envelopes idempotently)
 *
 * Strictly test-only: zero production access, zero tags, zero publishing.
 */

import { Database } from "bun:sqlite";
import { createHash, randomUUID } from "node:crypto";
import { cpSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { assertUuid, check } from "./assert.ts";
import {
  LEGACY_COMMIT,
  RehearsalTopology,
  ensureBuiltImages,
  httpJson,
  instHeaders,
  logStep,
  opHeaders,
  seedActiveWriterRun,
  seedEnrolledDaemon,
  seedOperatorAndFixtureData,
  type DaemonSpec,
} from "./cutover-rehearsal-infra.ts";
import { runChecked, runCommand, startCommand, type CommandOptions } from "./docker.ts";
import { pollUntil } from "./poll.ts";
import { resolvePorts } from "./ports.ts";

const CONTAINER_CONTROL_URL = "http://127.0.0.1:4000";

const SQLITE_SUFFIXES = ["", "-wal", "-shm"] as const;
const snapshotSqliteFiles = (dbPath: string): Record<string, Buffer | null> =>
  Object.fromEntries(SQLITE_SUFFIXES.map((s) => [s, existsSync(`${dbPath}${s}`) ? readFileSync(`${dbPath}${s}`) : null]));
const assertSqliteFilesUnchanged = (dbPath: string, before: Record<string, Buffer | null>, label: string): void => {
  for (const s of SQLITE_SUFFIXES) {
    const p = `${dbPath}${s}`;
    const prev = before[s] ?? null;
    if (prev === null) check(!existsSync(p), `${label} created unexpected SQLite file ${p}`);
    else {
      check(existsSync(p), `${label} removed SQLite file ${p}`);
      check(readFileSync(p).equals(prev), `${label} mutated SQLite file ${p}`);
    }
  }
};

function commitIntoUncheckpointedWal(dbPath: string, writeFn: (writer: Database) => void, tempSnapDir: string): void {
  const reader = new Database(dbPath, { readonly: true });
  reader.exec("BEGIN DEFERRED");
  reader.query("SELECT count(*) FROM enrollment").get();
  const writer = new Database(dbPath);
  writer.exec("PRAGMA wal_autocheckpoint = 0;");
  writeFn(writer);
  mkdirSync(tempSnapDir, { recursive: true });
  for (const s of SQLITE_SUFFIXES) if (existsSync(dbPath + s)) cpSync(dbPath + s, join(tempSnapDir, `state.db${s}`));
  reader.exec("ROLLBACK");
  reader.close();
  writer.close();
  for (const s of SQLITE_SUFFIXES) if (existsSync(join(tempSnapDir, `state.db${s}`))) cpSync(join(tempSnapDir, `state.db${s}`), dbPath + s);
}

async function main(): Promise<void> {
  const started = Date.now();
  const skipBuild = process.env["CUTOVER_SKIP_BUILD"] === "1";
  const tempRoot = mkdtempSync(join(tmpdir(), "symmetry-cutover-rehearsal-"));
  const ports = await resolvePorts();
  const topo = new RehearsalTopology(
    `sym-rehearsal-${String(process.pid)}`,
    join(tempRoot, "certs"),
    ports.control,
    ports.mockControl,
    ports.mockProxy,
  );

  const runCmdOpts = (spec: DaemonSpec): CommandOptions => ({
    env: {
      ...process.env,
      XDG_STATE_HOME: spec.stateDir,
      SYMMETRY_STATE_DB: spec.stateDB,
      SYMMETRY_CONTROL_URL: topo.controlOrigin,
      SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE: "1",
    },
    timeoutMs: 60_000,
  });

  try {
    const { bridgeBin, bridgeCommit, candidateCommit, candidateDirty, imageIds } = await ensureBuiltImages(tempRoot, skipBuild);
    await topo.startInfra(imageIds.bridgeControl);

    // =========================================================================
    // STAGE 1: Legacy baseline (`73070bd7`) with 3 real daemons + PG18 + WAL
    // =========================================================================
    logStep("=== STAGE 1: Legacy baseline (real legacy Control + 3 real legacy symmetryd daemons) ===");
    await topo.bootControl(imageIds.legacyControl, `legacy Control (${LEGACY_COMMIT.slice(0, 12)})`);
    const { op, taskId, workroomId } = await seedOperatorAndFixtureData(topo);

    const daemons: DaemonSpec[] = [1, 2, 3].map((n) => {
      const base = join(tempRoot, `daemon-${String(n)}`);
      return {
        label: `d${String(n)}`,
        hostname: `rehearsal-host-${String(n)}`,
        stateDir: join(base, "state"),
        stateDB: join(base, "state", "symmetry", "v2", "state.db"),
        worktreeDir: join(base, "worktree"),
        containerName: `${topo.project}-d${String(n)}`,
        containerStateDir: "/var/lib/symmetry",
        containerStateDB: "/var/lib/symmetry/symmetry/v2/state.db",
        containerWorktreeDir: "/srv/worktree",
        instanceId: "",
        instanceToken: "",
        localWorktreeId: "",
        controlWorktreeId: "",
      };
    });

    for (const d of daemons) {
      await seedEnrolledDaemon(topo, op.userId, d, imageIds.legacyDaemon);
    }
    const [d1, d2, d3] = daemons as [DaemonSpec, DaemonSpec, DaemonSpec];

    // Pre-existing legacy bare `worktree_claims.last_stop_proof` row on d3.
    const legacyBareRun = await seedActiveWriterRun(topo, workroomId, taskId, d3, 1, 0);
    const bareClaimResp = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.worktree_claim",
        local_worktree_id: d3.localWorktreeId,
        owner_run_id: legacyBareRun.runId,
        owner_session_id: "sess-d3-legacy-bare",
        access_mode: "writer",
        launch_id: "launch-d3-legacy-bare",
        receipt_id: "rcpt-d3-legacy-bare",
        claim_id: legacyBareRun.claimId,
        generation: 1,
        runtime_epoch: 0,
      }),
    });
    check(bareClaimResp.status === 200, `legacy bare claim failed: ${String(bareClaimResp.status)} ${bareClaimResp.text}`);

    const bareStopProof = {
      schema_version: "symmetry.v2.worktree_release",
      local_worktree_id: d3.localWorktreeId,
      owner_run_id: legacyBareRun.runId,
      owner_session_id: "sess-d3-legacy-bare",
      launch_id: "launch-d3-legacy-bare",
      claim_id: legacyBareRun.claimId,
      generation: 1,
      runtime_epoch: 0,
      stop_proof: {
        wait_stopped: true,
        os_mechanism: "linux_process_group",
        launch_id: "launch-d3-legacy-bare",
        receipt_id: "rcpt-d3-legacy-bare",
      },
    };
    const bareRelResp = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims/release`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify(bareStopProof),
    });
    check(bareRelResp.status === 200, `legacy bare release failed: ${String(bareRelResp.status)} ${bareRelResp.text}`);
    await topo.psql(`UPDATE runs SET state = 'succeeded', updated_at = now() WHERE id = '${legacyBareRun.runId}'::uuid`);

    const bareProofJson = await topo.psql(
      `SELECT last_stop_proof::text FROM worktree_claims WHERE instance_id = '${d3.instanceId}'::uuid AND worktree_id = '${d3.controlWorktreeId}'::uuid`,
    );
    check(bareProofJson !== "" && !bareProofJson.includes('"fence"'), `expected legacy bare last_stop_proof, got: ${bareProofJson}`);

    // Acquire active writer claim on d1, then write committed-but-uncheckpointed SQLite WAL stop receipt + lock.
    const d1Run = await seedActiveWriterRun(topo, workroomId, taskId, d1, 1, 0);
    const d1ClaimResp = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d1.instanceId}/worktree-claims`, {
      method: "POST",
      headers: instHeaders(d1.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.worktree_claim",
        local_worktree_id: d1.localWorktreeId,
        owner_run_id: d1Run.runId,
        owner_session_id: "sess-d1-wal",
        access_mode: "writer",
        launch_id: "launch-d1-wal",
        receipt_id: "rcpt-d1-wal",
        claim_id: d1Run.claimId,
        generation: 1,
        runtime_epoch: 0,
      }),
    });
    check(d1ClaimResp.status === 200, `d1 legacy claim failed: ${String(d1ClaimResp.status)} ${d1ClaimResp.text}`);

    const d1MainBefore = readFileSync(d1.stateDB);
    commitIntoUncheckpointedWal(
      d1.stateDB,
      (d1Writer) => {
        d1Writer.run(
          `INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at)
           VALUES (?, ?, 'sess-d1-wal', 'launch-d1-wal', 'rcpt-d1-wal', ?, 1, 0, 'stopped', 'claimed', ?, ?)`,
          [d1.localWorktreeId, d1Run.runId, d1Run.claimId, new Date().toISOString(), new Date().toISOString()],
        );
        d1Writer.run(
          `INSERT INTO worktree_releases (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
           VALUES (?, ?, 'sess-d1-wal', 'launch-d1-wal', 'rcpt-d1-wal', ?, 1, 0, ?, 41001, ?, NULL, 1)`,
          [d1.localWorktreeId, d1Run.runId, d1Run.claimId, "linux_process_group", new Date().toISOString()],
        );
      },
      join(tempRoot, "d1-wal-snap"),
    );
    check(d1MainBefore.equals(readFileSync(d1.stateDB)), "d1 pending release leaked into main state.db instead of staying in -wal");
    check(readFileSync(`${d1.stateDB}-wal`).includes(Buffer.from(d1Run.runId)), "d1 committed release not found in uncheckpointed -wal");

    // Seed a real pending writer claim + worktree_release on d2 as well (in addition to d1's
    // uncheckpointed WAL release) so d2 ALSO drains via the supported `symmetryd recover` +
    // authenticated terminal settlement path, while the intentionally unrecoverable lock-only
    // state is tested on an isolated copy of d3's SQLite DB without ever hand-deleting rows
    // from a live daemon's state.db.
    const d2Run = await seedActiveWriterRun(topo, workroomId, taskId, d2, 1, 0);
    const d2ClaimResp = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d2.instanceId}/worktree-claims`, {
      method: "POST",
      headers: instHeaders(d2.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.worktree_claim",
        local_worktree_id: d2.localWorktreeId,
        owner_run_id: d2Run.runId,
        owner_session_id: "sess-d2-recover",
        access_mode: "writer",
        launch_id: "launch-d2-recover",
        receipt_id: "rcpt-d2-recover",
        claim_id: d2Run.claimId,
        generation: 1,
        runtime_epoch: 0,
      }),
    });
    check(d2ClaimResp.status === 200, `d2 legacy claim failed: ${String(d2ClaimResp.status)} ${d2ClaimResp.text}`);
    const d2Db = new Database(d2.stateDB);
    d2Db.run(
      `INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at)
       VALUES (?, ?, 'sess-d2-recover', 'launch-d2-recover', 'rcpt-d2-recover', ?, 1, 0, 'stopped', 'claimed', ?, ?)`,
      [d2.localWorktreeId, d2Run.runId, d2Run.claimId, new Date().toISOString(), new Date().toISOString()],
    );
    d2Db.run(
      `INSERT INTO worktree_releases (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
       VALUES (?, ?, 'sess-d2-recover', 'launch-d2-recover', 'rcpt-d2-recover', ?, 1, 0, 'linux_process_group', 41002, ?, NULL, 1)`,
      [d2.localWorktreeId, d2Run.runId, d2Run.claimId, new Date().toISOString()],
    );
    d2Db.close();

    // =========================================================================
    // STAGE 2: Upgrade Control to compatibility bridge (`0035a`+`0035b`) & Drain
    // =========================================================================
    logStep("=== STAGE 2: Upgrade Control to compatibility bridge (0035a+0035b) & enter durable drain ===");
    await topo.bootControl(imageIds.bridgeControl, `bridge Control (${bridgeCommit.slice(0, 12)})`);

    const enterResp = await httpJson(`${topo.controlOrigin}/api/v2/cutover/drain`, {
      method: "POST",
      headers: opHeaders(op, topo.controlOrigin, true),
      body: JSON.stringify({ reason: "0035b multi-daemon rehearsal" }),
    });
    check(enterResp.status === 200, `enter drain failed: ${String(enterResp.status)} ${enterResp.text}`);
    const drainId = assertUuid(String(enterResp.json["drain_id"] ?? ""), "drain_id");
    const drainEpoch = Number(enterResp.json["drain_epoch"]);
    check(drainEpoch === 1, `expected drain_epoch=1, got ${String(drainEpoch)}`);

    await topo.restartControl();
    const statusAfterRestart = await httpJson(`${topo.controlOrigin}/api/v2/cutover/drain`, {
      headers: opHeaders(op, topo.controlOrigin, false),
    });
    check(
      statusAfterRestart.status === 200 &&
        statusAfterRestart.json["state"] === "draining" &&
        statusAfterRestart.json["drain_id"] === drainId &&
        Number(statusAfterRestart.json["drain_epoch"]) === drainEpoch,
      `drain did not persist across Control restart: ${statusAfterRestart.text}`,
    );

    const blockedAdmit = await httpJson(`${topo.controlOrigin}/api/v2/workrooms/${workroomId}/admit`, {
      method: "POST",
      headers: instHeaders(d2.instanceToken),
      body: JSON.stringify({}),
    });
    check(blockedAdmit.status === 409 && blockedAdmit.json["error"] === "cutover_drain_active", `admit not blocked: ${blockedAdmit.text}`);

    const blockedClaim = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d2.instanceId}/worktree-claims`, {
      method: "POST",
      headers: instHeaders(d2.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.worktree_claim",
        local_worktree_id: d2.localWorktreeId,
        owner_run_id: randomUUID(),
        owner_session_id: "sess-blocked-claim",
        access_mode: "writer",
        launch_id: "launch-blocked-claim",
        receipt_id: "rcpt-blocked-claim",
        claim_id: randomUUID(),
        generation: 1,
        runtime_epoch: 0,
      }),
    });
    check(blockedClaim.status === 409 && blockedClaim.json["error"] === "cutover_drain_active", `worktree claim not blocked: ${blockedClaim.text}`);

    const blockedSwitch = await httpJson(`${topo.controlOrigin}/api/v2/tasks/${taskId}/switch`, {
      method: "POST",
      headers: opHeaders(op, topo.controlOrigin, true),
      body: JSON.stringify({
        from_run_id: d1Run.runId,
        to_agent_profile: "claude_code",
        expected_driver_revision: 1,
      }),
    });
    check(blockedSwitch.status === 409 && blockedSwitch.json["error"] === "cutover_drain_active", `switch not blocked: ${blockedSwitch.text}`);

    // Also verify real `symmetryd enroll` (with real mock-Entra device-code approval) is blocked
    // with `cutover_drain_active` after Control restart.
    logStep("verifying instance enrollment is blocked during active drain after Control restart");
    await topo.mock.setPersona("alice");
    const blockedEnrollDir = join(tempRoot, "blocked-enroll");
    mkdirSync(blockedEnrollDir, { recursive: true });
    const enrollProc = startCommand(
      "docker",
      [
        "run", "--rm",
        "--network", `container:${topo.controlContainer}`,
        "--user", "0:0",
        "-v", `${blockedEnrollDir}:/var/lib/symmetry`,
        "-v", `${topo.certDir}:/e2e-certs:ro`,
        "-e", "XDG_STATE_HOME=/var/lib/symmetry",
        "-e", "SYMMETRY_STATE_DB=/var/lib/symmetry/state.db",
        "-e", "SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1",
        "-e", "SSL_CERT_FILE=/e2e-certs/ca-certificates.crt",
        "--entrypoint", "symmetryd",
        imageIds.legacyDaemon,
        "enroll", "--control", CONTAINER_CONTROL_URL, "--hostname", "blocked-during-drain",
      ],
      { timeoutMs: 60_000 },
    );
    await topo.mock.waitForPendingDeviceCode(30_000);
    await topo.mock.approveDeviceCode("alice");
    const enrollResult = await enrollProc.wait();
    check(
      enrollResult.code !== 0 && `${enrollResult.stdout}\n${enrollResult.stderr}`.includes("cutover_drain_active"),
      `expected enrollment blocked with cutover_drain_active, got code=${String(enrollResult.code)} out=${enrollResult.stdout} err=${enrollResult.stderr}`,
    );

    // =========================================================================
    // STAGE 3: Negative controls, safe drain, attestation & cutover gate
    // =========================================================================
    logStep("=== STAGE 3: Negative controls (WAL, lock-only, missing, unknown, wrong-scope, stale-epoch, restart/mutation invalidation) ===");
    const attDir = join(tempRoot, "attestations");
    mkdirSync(attDir, { recursive: true });
    const invFile = join(tempRoot, "inventory.json");

    const invResp1 = await httpJson(`${topo.controlOrigin}/api/v2/cutover/inventory`, {
      headers: opHeaders(op, topo.controlOrigin, false),
    });
    check(invResp1.status === 200 && invResp1.json["control_drained"] === false, `expected control_drained=false: ${invResp1.text}`);
    check(Number(invResp1.json["instance_count"]) === 3, `expected 3 instances in inventory: ${invResp1.text}`);
    writeFileSync(invFile, JSON.stringify(invResp1.json, null, 2));
    // Preserve the Control-residual inventory snapshot to prove cutover gate blocks on Control residuals
    // even if all 3 daemons are otherwise cleanly attested.
    const residualInvFile = join(tempRoot, "inventory-with-residual.json");
    writeFileSync(residualInvFile, JSON.stringify(invResp1.json, null, 2));

    // Negative control A: d1 uncheckpointed WAL pending release fails read-only attestation & leaves WAL untouched.
    const d1SnapBeforeAtt = snapshotSqliteFiles(d1.stateDB);
    const d1AttFail = await runCommand(
      bridgeBin,
      ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", d1.stateDB],
      runCmdOpts(d1),
    );
    check(d1AttFail.code !== 0 && d1AttFail.stdout.includes("pending_worktree_releases"), `d1 WAL attest should fail: ${d1AttFail.stdout} ${d1AttFail.stderr}`);
    assertSqliteFilesUnchanged(d1.stateDB, d1SnapBeforeAtt, "d1 WAL read-only attestation");

    // Negative control B: isolated lock-only copy fails closed and reports BOTH launch_state and state
    // without mutating the copy or deleting any rows.
    const lockOnlyDB = join(tempRoot, "lock-only", "state.db");
    mkdirSync(join(tempRoot, "lock-only"), { recursive: true });
    cpSync(d3.stateDB, lockOnlyDB);
    const loDb = new Database(lockOnlyDB);
    loDb.run(
      `INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, launch_state, state, claimed_at, updated_at)
       VALUES (?, ?, 'sess-d3-lockonly', 'launch-d3-lockonly', 'rcpt-d3-lockonly', ?, 1, 0, 'starting', 'claimed', ?, ?)`,
      [d3.localWorktreeId, randomUUID(), randomUUID(), new Date().toISOString(), new Date().toISOString()],
    );
    loDb.close();
    const loSnapBefore = snapshotSqliteFiles(lockOnlyDB);
    const lockOnlyAttFail = await runCommand(
      bridgeBin,
      ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", lockOnlyDB],
      { timeoutMs: 30_000 },
    );
    check(
      lockOnlyAttFail.code !== 0 &&
        lockOnlyAttFail.stdout.includes("local_worktree_locks_present") &&
        lockOnlyAttFail.stdout.includes('"launch_state": "starting"') &&
        lockOnlyAttFail.stdout.includes('"state": "claimed"'),
      `lock-only attest missing launch_state/state diagnostics: ${lockOnlyAttFail.stdout}`,
    );
    assertSqliteFilesUnchanged(lockOnlyDB, loSnapBefore, "lock-only read-only attestation");

    // Negative control C: empty-scope, nonempty wrong-scope, unacknowledged release, acknowledged
    // uncheckpointed WAL evidence-pending release (`ready_for_release = 0`), and missing DB copies
    // all fail closed without mutating DB/WAL/SHM bytes or creating absent files.
    const badScopeDB = join(tempRoot, "wrong-scope", "state.db");
    mkdirSync(join(tempRoot, "wrong-scope"), { recursive: true });
    cpSync(d2.stateDB, badScopeDB);
    const wsDb = new Database(badScopeDB);
    wsDb.run("UPDATE enrollment SET scope = '' WHERE id = 1");
    wsDb.close();
    const wsSnapBefore = snapshotSqliteFiles(badScopeDB);
    const wsAtt = await runCommand(bridgeBin, ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", badScopeDB], {
      timeoutMs: 30_000,
    });
    check(wsAtt.code !== 0 && wsAtt.stdout.includes("enrollment_scope_empty"), `wrong-scope attest should fail: ${wsAtt.stdout}`);
    assertSqliteFilesUnchanged(badScopeDB, wsSnapBefore, "empty-scope read-only attestation");

    const mismatchScopeDB = join(tempRoot, "mismatch-scope", "state.db");
    mkdirSync(join(tempRoot, "mismatch-scope"), { recursive: true });
    cpSync(d2.stateDB, mismatchScopeDB);
    const msDb = new Database(mismatchScopeDB);
    msDb.run("UPDATE enrollment SET scope = '00000000000000000000000000000000' WHERE id = 1");
    msDb.close();
    const msSnapBefore = snapshotSqliteFiles(mismatchScopeDB);
    const msAtt = await runCommand(bridgeBin, ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", mismatchScopeDB], {
      timeoutMs: 30_000,
    });
    check(msAtt.code !== 0 && msAtt.stdout.includes("enrollment_scope_mismatch"), `mismatched-scope attest should fail: ${msAtt.stdout}`);
    assertSqliteFilesUnchanged(mismatchScopeDB, msSnapBefore, "mismatched-scope read-only attestation");

    // Negative control C3a: unacknowledged worktree_releases row (`acknowledged_at = NULL`, `ready_for_release = 0`).
    const unackPendingDB = join(tempRoot, "unack-pending", "state.db");
    mkdirSync(join(tempRoot, "unack-pending"), { recursive: true });
    cpSync(d3.stateDB, unackPendingDB);
    const upDb = new Database(unackPendingDB);
    upDb.run(
      `INSERT INTO worktree_releases (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
       VALUES (?, ?, 'sess-up', 'launch-up', 'rcpt-up', ?, 1, 0, 'linux_process_group', 999, ?, NULL, 0)`,
      [d3.localWorktreeId, randomUUID(), randomUUID(), new Date().toISOString()],
    );
    upDb.close();
    const upSnapBefore = snapshotSqliteFiles(unackPendingDB);
    const upAtt = await runCommand(bridgeBin, ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", unackPendingDB], {
      timeoutMs: 30_000,
    });
    check(
      upAtt.code !== 0 &&
        upAtt.stdout.includes("pending_worktree_releases") &&
        upAtt.stdout.includes("evidence_pending_worktree_releases"),
      `unacknowledged evidence-pending attest should fail with both blockers: ${upAtt.stdout}`,
    );
    assertSqliteFilesUnchanged(unackPendingDB, upSnapBefore, "unacknowledged release read-only attestation");

    // Negative control C3b: acknowledged (`acknowledged_at != NULL`) committed-but-uncheckpointed
    // SQLite WAL row with `ready_for_release = 0` — isolates the `ready_for_release != 1` guard
    // and proves `evidence_pending_worktree_releases` (not `pending_worktree_releases`) blocks cutover
    // while leaving DB, WAL, and SHM bytes untouched.
    const evidencePendingDB = join(tempRoot, "evidence-pending-wal", "state.db");
    mkdirSync(join(tempRoot, "evidence-pending-wal"), { recursive: true });
    cpSync(d3.stateDB, evidencePendingDB);
    const epMainBefore = readFileSync(evidencePendingDB);
    const epRunId = randomUUID();
    const epNow = new Date().toISOString();
    commitIntoUncheckpointedWal(
      evidencePendingDB,
      (epWriter) => {
        epWriter.run(
          `INSERT INTO worktree_releases (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
           VALUES (?, ?, 'sess-ep-wal', 'launch-ep-wal', 'rcpt-ep-wal', ?, 1, 0, 'linux_process_group', 41009, ?, ?, 0)`,
          [d3.localWorktreeId, epRunId, randomUUID(), epNow, epNow],
        );
      },
      join(tempRoot, "ep-wal-snap"),
    );
    check(epMainBefore.equals(readFileSync(evidencePendingDB)), "acknowledged ready_for_release=0 row leaked into main state.db instead of staying in -wal");
    check(readFileSync(`${evidencePendingDB}-wal`).includes(Buffer.from(epRunId)), "acknowledged ready_for_release=0 row not found in uncheckpointed -wal");

    const epSnapBefore = snapshotSqliteFiles(evidencePendingDB);
    const epAtt = await runCommand(bridgeBin, ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", evidencePendingDB], {
      timeoutMs: 30_000,
    });
    check(epAtt.code !== 0, `acknowledged ready_for_release=0 WAL attest must fail closed: ${epAtt.stdout} ${epAtt.stderr}`);
    const epAttJson = JSON.parse(epAtt.stdout) as {
      passed?: boolean;
      counts?: { unacknowledged_releases?: number; evidence_pending_releases?: number };
      blockers?: Array<{ code?: string }>;
    };
    const epBlockerCodes = (epAttJson.blockers ?? []).map((b) => b.code);
    check(
      epAttJson.passed === false &&
        epAttJson.counts?.unacknowledged_releases === 0 &&
        epAttJson.counts?.evidence_pending_releases === 1 &&
        epBlockerCodes.includes("evidence_pending_worktree_releases") &&
        !epBlockerCodes.includes("pending_worktree_releases"),
      `acknowledged WAL ready_for_release=0 must fail specifically with evidence_pending_worktree_releases (not pending_worktree_releases): ${epAtt.stdout}`,
    );
    assertSqliteFilesUnchanged(evidencePendingDB, epSnapBefore, "evidence-pending WAL read-only attestation");

    const missingDBPath = join(tempRoot, "missing-db", "state.db");
    const missingSnapBefore = snapshotSqliteFiles(missingDBPath);
    const missingDBAtt = await runCommand(bridgeBin, ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", missingDBPath], {
      timeoutMs: 30_000,
    });
    check(missingDBAtt.code !== 0 && missingDBAtt.stdout.includes("state_db_missing"), `missing state.db attest should fail: ${missingDBAtt.stdout}`);
    assertSqliteFilesUnchanged(missingDBPath, missingSnapBefore, "missing state.db read-only attestation");

    // Runbook Step 2 ordering check: verify `scope_verified: true` via read-only attestation
    // BEFORE invoking legacy `symmetryd recover` on both d1 and d2!
    for (const d of [d1, d2]) {
      const preRecoverAtt = await runCommand(
        bridgeBin,
        ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", d.stateDB],
        runCmdOpts(d),
      );
      check(
        preRecoverAtt.code !== 0 && preRecoverAtt.stdout.includes('"scope_verified": true'),
        `pre-recover read-only attestation for ${d.label} must prove scope_verified=true before recover: ${preRecoverAtt.stdout}`,
      );
    }

    // Drain d1 and d2 using the ACTUAL legacy `symmetryd recover` against bridge Control during active drain
    // (zero manual SQL DELETE against live daemon DBs).
    logStep("draining d1 & d2 via legacy `symmetryd recover` against bridge Control during active drain");
    const d1Recover = await topo.daemonExec(
      imageIds.legacyDaemon,
      d1,
      ["recover", "--state", d1.containerStateDB, "--control", CONTAINER_CONTROL_URL],
      60_000,
    );
    check(
      d1Recover.code === 0 && d1Recover.stdout.includes("replayed 1 worktree release"),
      `expected d1 recover to replay 1 release: code=${String(d1Recover.code)} stdout=${d1Recover.stdout} stderr=${d1Recover.stderr}`,
    );
    const d2Recover = await topo.daemonExec(
      imageIds.legacyDaemon,
      d2,
      ["recover", "--state", d2.containerStateDB, "--control", CONTAINER_CONTROL_URL],
      60_000,
    );
    check(
      d2Recover.code === 0 && d2Recover.stdout.includes("replayed 1 worktree release"),
      `expected d2 recover to replay 1 release: code=${String(d2Recover.code)} stdout=${d2Recover.stdout} stderr=${d2Recover.stderr}`,
    );

    const termTransitionId = randomUUID();
    const d1Term = await httpJson(`${topo.controlOrigin}/api/v2/runs/${d1Run.runId}/terminal/${termTransitionId}`, {
      method: "PUT",
      headers: instHeaders(d1.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.terminal_transition",
        claim_id: d1Run.claimId,
        generation: 1,
        runtime_epoch: 0,
        transition_id: termTransitionId,
        state: "stopped",
        outcome: { exit_code: 0 },
      }),
    });
    check(d1Term.status === 200, `d1 terminal settlement during drain failed: ${String(d1Term.status)} ${d1Term.text}`);

    const d2TermId = randomUUID();
    const d2Term = await httpJson(`${topo.controlOrigin}/api/v2/runs/${d2Run.runId}/terminal/${d2TermId}`, {
      method: "PUT",
      headers: instHeaders(d2.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.terminal_transition",
        claim_id: d2Run.claimId,
        generation: 1,
        runtime_epoch: 0,
        transition_id: d2TermId,
        state: "stopped",
        outcome: { exit_code: 0 },
      }),
    });
    check(d2Term.status === 200, `d2 terminal settlement during drain failed: ${String(d2Term.status)} ${d2Term.text}`);

    const invResp2 = await httpJson(`${topo.controlOrigin}/api/v2/cutover/inventory`, {
      headers: opHeaders(op, topo.controlOrigin, false),
    });
    check(invResp2.status === 200 && invResp2.json["control_drained"] === true, `expected control_drained=true: ${invResp2.text}`);
    writeFileSync(invFile, JSON.stringify(invResp2.json, null, 2));

    const attFiles: string[] = [];
    for (const d of daemons) {
      const out = join(attDir, `${d.label}.json`);
      await runChecked(
        bridgeBin,
        ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", d.stateDB, "--out", out],
        runCmdOpts(d),
      );
      attFiles.push(out);
    }

    // Negative control D: offline/missing daemon (2/3 attestations) fails closed.
    const missingGate = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--inventory", invFile,
      "--attestation", attFiles[0]!,
      "--attestation", attFiles[1]!,
      "--control", CONTAINER_CONTROL_URL,
    ], { timeoutMs: 30_000 });
    check(missingGate.code !== 0 && missingGate.stdout.includes("missing_instance_attestation"), `offline/missing daemon should fail gate: ${missingGate.stdout}`);

    // Negative control D2: Control-side residual blocks cutover gate even when all 3 daemons are cleanly attested.
    const controlResidualGate = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--inventory", residualInvFile,
      "--attestations-dir", attDir,
      "--control", CONTAINER_CONTROL_URL,
    ], { timeoutMs: 30_000 });
    check(
      controlResidualGate.code !== 0 && controlResidualGate.stdout.includes("control_residual_worktree_claims"),
      `Control residual must block cutover gate even with 3/3 clean daemons: ${controlResidualGate.stdout}`,
    );

    // Negative control E: stale drain_id attestation fails closed.
    const staleAttFile = join(tempRoot, "stale-d3.json");
    await runChecked(
      bridgeBin,
      ["cutover", "attest", "--drain-id", randomUUID(), "--control", CONTAINER_CONTROL_URL, "--state", d3.stateDB, "--out", staleAttFile],
      runCmdOpts(d3),
    );
    const staleGate = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--inventory", invFile,
      "--attestation", attFiles[0]!,
      "--attestation", attFiles[1]!,
      "--attestation", staleAttFile,
      "--control", CONTAINER_CONTROL_URL,
    ], { timeoutMs: 30_000 });
    check(staleGate.code !== 0 && staleGate.stdout.includes("stale_attestation_drain_id"), `stale drain_id should fail gate: ${staleGate.stdout}`);

    // Negative control E2: unknown / unattributed instance attestation fails closed.
    const unknownStateDB = join(tempRoot, "unknown-daemon", "state.db");
    mkdirSync(join(tempRoot, "unknown-daemon"), { recursive: true });
    cpSync(d3.stateDB, unknownStateDB);
    const unknownInstId = randomUUID();
    const unknownDb = new Database(unknownStateDB);
    unknownDb.run("UPDATE enrollment SET instance_id = ?, scope = ? WHERE id = 1", [
      unknownInstId,
      createHash("sha256").update(`${CONTAINER_CONTROL_URL}\0${unknownInstId}`).digest("hex").slice(0, 32),
    ]);
    unknownDb.close();
    const unknownAttFile = join(tempRoot, "unknown-att.json");
    await runChecked(
      bridgeBin,
      ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", unknownStateDB, "--out", unknownAttFile],
      { timeoutMs: 30_000 },
    );
    const unknownGate = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--inventory", invFile,
      "--attestation", attFiles[0]!,
      "--attestation", attFiles[1]!,
      "--attestation", attFiles[2]!,
      "--attestation", unknownAttFile,
      "--control", CONTAINER_CONTROL_URL,
    ], { timeoutMs: 30_000 });
    check(unknownGate.code !== 0 && unknownGate.stdout.includes("unknown_instance"), `unknown instance should fail gate: ${unknownGate.stdout}`);

    // Negative control E3: unacknowledged outbox row on a daemon fails attestation without mutating outbox.
    const outboxCopyDB = join(tempRoot, "outbox-daemon", "state.db");
    mkdirSync(join(tempRoot, "outbox-daemon"), { recursive: true });
    cpSync(d3.stateDB, outboxCopyDB);
    const obDb = new Database(outboxCopyDB);
    obDb.run(
      `INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at)
       VALUES ('switch-rehearsal-1', 'switch_completion', X'7B7D', ?, 1, NULL)`,
      [new Date().toISOString()],
    );
    obDb.close();
    const outboxSnapBefore = snapshotSqliteFiles(outboxCopyDB);
    const outboxAtt = await runCommand(
      bridgeBin,
      ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", outboxCopyDB],
      { timeoutMs: 30_000 },
    );
    check(outboxAtt.code !== 0 && outboxAtt.stdout.includes("pending_outbox_effects"), `pending outbox should fail attest: ${outboxAtt.stdout}`);
    assertSqliteFilesUnchanged(outboxCopyDB, outboxSnapBefore, "outbox read-only attestation");

    // Positive gate verdict: 3/3 attested, 0 Control residuals, 0 daemon residuals -> PASS.
    const verdictFile = join(tempRoot, "verdict-pass.json");
    const passGate = await runChecked(bridgeBin, [
      "cutover", "gate",
      "--inventory", invFile,
      "--attestations-dir", attDir,
      "--control", CONTAINER_CONTROL_URL,
      "--live-reverify",
      "--out", verdictFile,
    ], { timeoutMs: 30_000 });
    check(passGate.stdout.includes('"passed": true'), `expected passing gate verdict: ${passGate.stdout}`);

    // Negative control F: post-readiness daemon restart (in-container bridge `serve`) between
    // readiness and cutover invalidates both live re-attestation AND the earlier gate verdict!
    logStep("proving post-readiness daemon restart & state change invalidate earlier gate verdict");
    await runCommand("docker", ["rm", "-f", d2.containerName], { timeoutMs: 15_000 });
    await runChecked(
      "docker",
      [
        "run", "-d", "--name", d2.containerName,
        "--network", `container:${topo.controlContainer}`,
        "--user", "0:0",
        "-v", `${d2.stateDir}:${d2.containerStateDir}`,
        "-v", `${d2.worktreeDir}:${d2.containerWorktreeDir}`,
        "-e", `XDG_STATE_HOME=${d2.containerStateDir}`,
        "-e", `SYMMETRY_STATE_DB=${d2.containerStateDB}`,
        "-e", `SYMMETRY_CONTROL_URL=${CONTAINER_CONTROL_URL}`,
        "-e", "SYMMETRY_ALLOW_PLAINTEXT_FILE_STORE=1",
        imageIds.bridgeDaemon,
        "serve", "--state", d2.containerStateDB, "--interval", "60s",
      ],
      { timeoutMs: 30_000 },
    );
    try {
      await pollUntil({
        what: "d2 post-readiness serve start",
        timeoutMs: 30_000,
        intervalMs: 250,
        probe: async () => {
          const res = await runCommand("docker", ["exec", d2.containerName, "symmetryd", "status", "--state", d2.containerStateDB], { timeoutMs: 10_000 });
          return res.code === 0 && res.stdout.includes("resident: running") ? true : null;
        },
      });
      // In-container read-only attest MUST observe resident_serve_running while serve is live!
      const liveAttWhileRunning = await runCommand(
        "docker",
        ["exec", d2.containerName, "symmetryd", "cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", d2.containerStateDB],
        { timeoutMs: 30_000 },
      );
      check(
        liveAttWhileRunning.code !== 0 && liveAttWhileRunning.stdout.includes("resident_serve_running"),
        `live serve must fail cutover attest with resident_serve_running: ${liveAttWhileRunning.stdout}`,
      );
    } finally {
      await runCommand("docker", ["stop", "-t", "15", d2.containerName], { timeoutMs: 30_000 });
      await runCommand("docker", ["rm", "-f", d2.containerName], { timeoutMs: 15_000 });
    }
    // Even after d2 stops cleanly again, `serve` incremented `meta.serve_boot_generation`
    // (changing DBMetadata.Fingerprint), so re-verifying against the earlier readiness verdict MUST fail closed!
    const invalidatedAfterRestart = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--attestations-dir", attDir,
      "--control", CONTAINER_CONTROL_URL,
      "--inventory-url", topo.controlOrigin,
      "--control-cookie", op.sessionCookie,
      "--prior-verdict", verdictFile,
      "--live-reverify",
    ], { timeoutMs: 30_000 });
    check(
      invalidatedAfterRestart.code !== 0 &&
        invalidatedAfterRestart.stdout.includes("post_attestation_state_changed") &&
        invalidatedAfterRestart.stdout.includes("prior_verdict_daemon_state_changed"),
      `post-readiness restart/state change must invalidate earlier verdict: ${invalidatedAfterRestart.stdout}`,
    );

    // Write refreshed attestations to a fresh directory (`--out` never overwrites existing receipts).
    const attDirFinal = join(tempRoot, "attestations-final");
    mkdirSync(attDirFinal, { recursive: true });
    for (const d of daemons) {
      await runChecked(
        bridgeBin,
        ["cutover", "attest", "--drain-id", drainId, "--control", CONTAINER_CONTROL_URL, "--state", d.stateDB, "--out", join(attDirFinal, `${d.label}.json`)],
        runCmdOpts(d),
      );
    }
    // Even after re-attesting d2 cleanly, passing the OLD verdictFile as --prior-verdict MUST still fail
    // because d2's DB fingerprint changed since readiness (prior_verdict_daemon_state_changed)!
    const priorInvalidatedEvenWithFreshAtt = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--attestations-dir", attDirFinal,
      "--control", CONTAINER_CONTROL_URL,
      "--inventory-url", topo.controlOrigin,
      "--control-cookie", op.sessionCookie,
      "--prior-verdict", verdictFile,
      "--live-reverify",
    ], { timeoutMs: 30_000 });
    check(
      priorInvalidatedEvenWithFreshAtt.code !== 0 && priorInvalidatedEvenWithFreshAtt.stdout.includes("prior_verdict_daemon_state_changed"),
      `prior readiness verdict must remain invalidated after d2 restart: ${priorInvalidatedEvenWithFreshAtt.stdout}`,
    );
    // Fresh clean gate verdict (new readiness baseline after re-attestation) passes,
    // verified directly against live bridge Control inventory (`--control-cookie`).
    const finalVerdictFile = join(tempRoot, "verdict-final.json");
    await runChecked(bridgeBin, [
      "cutover", "gate",
      "--control", CONTAINER_CONTROL_URL,
      "--inventory-url", topo.controlOrigin,
      "--control-cookie", op.sessionCookie,
      "--attestations-dir", attDirFinal,
      "--live-reverify",
      "--out", finalVerdictFile,
    ], { timeoutMs: 30_000 });

    // Runbook Step 3 final pre-cutover authorization check: pass `--prior-verdict`
    // against live bridge Control + `--live-reverify` and verify it PASSES before Stage 4A boot!
    const authorizedCutoverVerdict = join(tempRoot, "verdict-authorized.json");
    const preCutoverPass = await runChecked(bridgeBin, [
      "cutover", "gate",
      "--control", CONTAINER_CONTROL_URL,
      "--inventory-url", topo.controlOrigin,
      "--control-cookie", op.sessionCookie,
      "--attestations-dir", attDirFinal,
      "--prior-verdict", finalVerdictFile,
      "--live-reverify",
      "--out", authorizedCutoverVerdict,
    ], { timeoutMs: 30_000 });
    check(preCutoverPass.stdout.includes('"passed": true'), `final --prior-verdict authorization check must pass before Stage 4A: ${preCutoverPass.stdout}`);

    // =========================================================================
    // STAGE 4: Production cutover sequence — boot the ACTUAL final envelope
    // candidate HEAD commit WHILE STILL DRAINING on the SAME PG18, confirm
    // drain persists across upgrade, exit drain AFTER boot, then verify bare
    // legacy rejection (409, zero mutation) + envelope store/replay/mismatch!
    // =========================================================================
    logStep(`=== STAGE 4: Boot final envelope candidate (${candidateCommit.slice(0, 12)}) STILL DRAINING on SAME PG18 ===`);
    await topo.bootControl(imageIds.candidateControl, `final envelope candidate (${candidateCommit.slice(0, 12)})`);

    // Confirm drain persisted across the upgrade to the envelope candidate (zero admission gap!).
    const drainOnEnvelope = await httpJson(`${topo.controlOrigin}/api/v2/cutover/drain`, {
      headers: opHeaders(op, topo.controlOrigin, false),
    });
    check(
      drainOnEnvelope.status === 200 &&
        drainOnEnvelope.json["state"] === "draining" &&
        drainOnEnvelope.json["drain_id"] === drainId,
      `drain did not persist across upgrade to combined envelope candidate: ${drainOnEnvelope.text}`,
    );
    const blockedOnEnvelopeWhileDraining = await httpJson(`${topo.controlOrigin}/api/v2/workrooms/${workroomId}/admit`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify({}),
    });
    check(
      blockedOnEnvelopeWhileDraining.status === 409 && blockedOnEnvelopeWhileDraining.json["error"] === "cutover_drain_active",
      `combined envelope candidate did not keep blocking admissions before drain exit: ${blockedOnEnvelopeWhileDraining.text}`,
    );

    // Now exit drain AFTER booting the envelope Control release (exact runbook Step 4 order!).
    const exitResp = await httpJson(`${topo.controlOrigin}/api/v2/cutover/drain/exit`, {
      method: "POST",
      headers: opHeaders(op, topo.controlOrigin, true),
      body: JSON.stringify({ drain_id: drainId }),
    });
    check(exitResp.status === 200 && exitResp.json["state"] === "inactive", `exit drain failed: ${exitResp.text}`);
    // Prove that after Control exits drain, re-running the gate with `--control-cookie`
    // fails closed even when local daemon DBs and attestation files are completely unchanged!
    const postExitLiveGate = await runCommand(bridgeBin, [
      "cutover", "gate",
      "--control", CONTAINER_CONTROL_URL,
      "--inventory-url", topo.controlOrigin,
      "--control-cookie", op.sessionCookie,
      "--attestations-dir", attDirFinal,
      "--prior-verdict", finalVerdictFile,
      "--live-reverify",
    ], { timeoutMs: 30_000 });
    check(
      postExitLiveGate.code !== 0 &&
        (postExitLiveGate.stdout.includes("cutover_drain_inactive") || postExitLiveGate.stderr.includes("cutover_drain_inactive")),
      `gate with live Control fetch must fail closed after Control exits drain: ${postExitLiveGate.stdout} ${postExitLiveGate.stderr}`,
    );

    // 4a. Legacy bare replay fails closed (409 worktree_claim_conflict, row unchanged).
    const fullClaimSnapshotSQL =
      `SELECT row_to_json(c)::text FROM worktree_claims c WHERE c.instance_id = '${d3.instanceId}'::uuid AND c.worktree_id = '${d3.controlWorktreeId}'::uuid`;
    const bareRowBefore = await topo.psql(fullClaimSnapshotSQL);
    const bareReplayOn444 = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims/release`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify(bareStopProof),
    });
    check(
      bareReplayOn444.status === 409 && bareReplayOn444.json["error"] === "worktree_claim_conflict",
      `expected 409 worktree_claim_conflict for legacy bare replay on #444, got ${String(bareReplayOn444.status)} ${bareReplayOn444.text}`,
    );
    const bareRowAfter = await topo.psql(fullClaimSnapshotSQL);
    check(bareRowBefore === bareRowAfter, `legacy bare worktree_claims row changed on rejected replay: ${bareRowBefore} -> ${bareRowAfter}`);

    // 4b. Post-upgrade acquire -> stop -> release stores `{run_id, fence, stop_proof}` envelope (200),
    // exact idempotent replay returns 200 without mutating the row, and mismatched field returns 409.
    const postRun = await seedActiveWriterRun(topo, workroomId, taskId, d3, 2, 1);
    const postClaim = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify({
        schema_version: "symmetry.v2.worktree_claim",
        local_worktree_id: d3.localWorktreeId,
        owner_run_id: postRun.runId,
        owner_session_id: "sess-d3-post444",
        access_mode: "writer",
        launch_id: "launch-d3-post444",
        receipt_id: "rcpt-d3-post444",
        claim_id: postRun.claimId,
        generation: 2,
        runtime_epoch: 1,
      }),
    });
    check(postClaim.status === 200, `post-upgrade acquire on #444 failed: ${String(postClaim.status)} ${postClaim.text}`);

    const postReleaseBody = {
      schema_version: "symmetry.v2.worktree_release",
      local_worktree_id: d3.localWorktreeId,
      owner_run_id: postRun.runId,
      owner_session_id: "sess-d3-post444",
      launch_id: "launch-d3-post444",
      claim_id: postRun.claimId,
      generation: 2,
      runtime_epoch: 1,
      stop_proof: {
        wait_stopped: true,
        os_mechanism: "linux_process_group",
        launch_id: "launch-d3-post444",
        receipt_id: "rcpt-d3-post444",
      },
    };
    const postRelease1 = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims/release`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify(postReleaseBody),
    });
    check(postRelease1.status === 200, `post-upgrade release on #444 failed: ${String(postRelease1.status)} ${postRelease1.text}`);

    const envelopeRow1 = await topo.psql(fullClaimSnapshotSQL);
    const parsedClaim1 = JSON.parse(envelopeRow1) as {
      owner_run_id: string | null;
      owner_fence: unknown;
      fenced_until_stop_of_run_id: string | null;
      last_stop_proof: {
        run_id?: string;
        fence?: {
          claim_id?: string;
          generation?: number;
          runtime_epoch?: number;
          owner_session_id?: string;
          launch_id?: string;
          receipt_id?: string;
        };
        stop_proof?: { wait_stopped?: boolean; os_mechanism?: string; launch_id?: string; receipt_id?: string };
      } | null;
    };
    check(
      parsedClaim1.owner_run_id === null &&
        parsedClaim1.owner_fence === null &&
        parsedClaim1.fenced_until_stop_of_run_id === null &&
        parsedClaim1.last_stop_proof?.run_id === postRun.runId &&
        parsedClaim1.last_stop_proof?.fence?.claim_id === postRun.claimId &&
        parsedClaim1.last_stop_proof?.fence?.generation === 2 &&
        parsedClaim1.last_stop_proof?.fence?.runtime_epoch === 1 &&
        parsedClaim1.last_stop_proof?.fence?.owner_session_id === "sess-d3-post444" &&
        parsedClaim1.last_stop_proof?.fence?.launch_id === "launch-d3-post444" &&
        parsedClaim1.last_stop_proof?.fence?.receipt_id === "rcpt-d3-post444" &&
        parsedClaim1.last_stop_proof?.stop_proof?.wait_stopped === true &&
        parsedClaim1.last_stop_proof?.stop_proof?.os_mechanism === "linux_process_group" &&
        parsedClaim1.last_stop_proof?.stop_proof?.launch_id === "launch-d3-post444" &&
        parsedClaim1.last_stop_proof?.stop_proof?.receipt_id === "rcpt-d3-post444",
      `post-upgrade candidate did not persist expected {run_id, fence, stop_proof} envelope values: ${envelopeRow1}`,
    );

    const postRelease2 = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims/release`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify(postReleaseBody),
    });
    check(postRelease2.status === 200, `exact idempotent replay on #444 failed: ${String(postRelease2.status)} ${postRelease2.text}`);
    const envelopeRow2 = await topo.psql(fullClaimSnapshotSQL);
    check(envelopeRow1 === envelopeRow2, `idempotent replay mutated worktree_claims row: ${envelopeRow1} -> ${envelopeRow2}`);

    const mismatchedBody = structuredClone(postReleaseBody);
    mismatchedBody.stop_proof.receipt_id = "rcpt-d3-tampered";
    const postReleaseMismatch = await httpJson(`${topo.controlOrigin}/api/v2/instances/${d3.instanceId}/worktree-claims/release`, {
      method: "POST",
      headers: instHeaders(d3.instanceToken),
      body: JSON.stringify(mismatchedBody),
    });
    check(
      postReleaseMismatch.status === 409 && postReleaseMismatch.json["error"] === "worktree_claim_conflict",
      `mismatched envelope replay should return 409, got ${String(postReleaseMismatch.status)} ${postReleaseMismatch.text}`,
    );
    const envelopeRow3 = await topo.psql(fullClaimSnapshotSQL);
    check(envelopeRow1 === envelopeRow3, `mismatched replay mutated worktree_claims row: ${envelopeRow1} -> ${envelopeRow3}`);

    const verdictPrefix = candidateDirty ? "DEV-DIRTY-PASS (NON-ACCEPTANCE)" : "PASS";
    const candidateTag = candidateDirty ? `${candidateCommit}-dirty` : candidateCommit;
    logStep(
      `${verdictPrefix} in ${String(Date.now() - started)}ms — legacy=${LEGACY_COMMIT} (${imageIds.legacyControl}) -> bridge=${bridgeCommit} (${imageIds.bridgeControl}) -> candidate=${candidateTag} (${imageIds.candidateControl}) (3/3 daemons, real PG18, uncheckpointed WAL, post-upgrade drain exit, all negative controls & final candidate envelope assertions verified)`,
    );
  } finally {
    await topo.cleanup().catch(() => undefined);
    rmSync(tempRoot, { recursive: true, force: true });
  }
}

await main();
