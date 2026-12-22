defmodule SymmetryControl.RunFenceConformanceTest do
  use ExUnit.Case, async: false
  import Ecto.Query
  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.{Accounts, AuthFixtures, Clock, GraphFixtures, Repo, Runs}
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Workrooms.{Admission, Driver, Messages, Steering, Switches}
  alias SymmetryControl.Worktrees.WriterLock
  @traces_dir Path.expand("../../specs/quint/traces", __DIR__)
  @active_states ["claimed", "running", "stopping"]
  @seeded_target "seeded-claude-target"
  @required_errors ~w(ownership_lost lease_expired terminal_grace_expired idempotency_conflict terminal_already_settled
                      credential_revoked worktree_claimed switch_in_progress switch_already_active stop_not_proven unproven_stop)
  test "replays every checked-in run-authority witness trace through the production seams" do
    seen = replay_traces!(discover_traces!(), isolate: true)
    for code <- @required_errors, do: assert(code in seen, "replayed traces never asserted #{code}; seen=#{inspect(MapSet.to_list(seen))}")
    closed = Path.expand("../../contracts/generated/errors.json", __DIR__) |> File.read!() |> Jason.decode!() |> Map.fetch!("codes") |> Map.keys()
    for code <- seen, do: assert(code in closed, "replayed error code #{code} is not in contracts/generated/errors.json")
  end
  def discover_traces! do
    files = @traces_dir |> Path.join("*.itf.json") |> Path.wildcard() |> Enum.sort()
    if files == [], do: raise("no checked-in run-authority traces found under #{@traces_dir}")
    Enum.map(files, fn path -> {Path.basename(path), decode_trace!(File.read!(path))} end)
  end
  def decode_trace!(json) do
    case Jason.decode!(json) do
      %{"states" => states} = document when is_list(states) -> document
      _other -> raise("trace is not an ITF document with states")
    end
  end
  def replay_traces!(traces, opts \\ []) when is_list(traces) do
    if traces == [], do: raise("run-authority trace set is empty")
    isolate? = Keyword.get(opts, :isolate, false)
    Enum.reduce(traces, MapSet.new(), fn {name, document}, seen ->
      if(isolate?, do: (:ok = Sandbox.checkout(Repo); try do replay_trace!(name, document) after Sandbox.checkin(Repo) end), else: replay_trace!(name, document))
      |> then(&MapSet.union(seen, &1))
    end)
  end
  def replay_trace!(name, %{"states" => states}) when is_list(states) and length(states) > 1 do
    {_ctx, seen} = run_steps(name, init_context(name), Enum.map(states, &decode_itf_state/1))
    seen
  end
  def replay_trace!(name, _document), do: raise("trace #{name} has no steps")
  defp run_steps(trace_name, ctx, states) do
    states |> Enum.with_index() |> Enum.drop(1) |> Enum.reduce({ctx, MapSet.new()}, fn {state, step}, {ctx, seen} ->
      observation = state["lastStep"]
      unless is_map(observation), do: raise("trace #{trace_name} step #{step}: missing lastStep observation")
      action = observation["stepAction"]
      unless is_binary(action) and action != "", do: raise("trace #{trace_name} step #{step}: missing step action")
      {ctx, outcome, error} = dispatch!(ctx, action, observation, Enum.at(states, step - 1), state, step)
      validate_outcome!(trace_name, step, action, observation, outcome, error)
      assert_post_state!(ctx, trace_name, step, observation, state)
      {ctx, if(error == "", do: seen, else: MapSet.put(seen, error))}
    end)
  end
  defp init_context(trace_name) do
    user = AuthFixtures.user(%{}); {instance1, _token1} = AuthFixtures.instance(user); {instance2, _token2} = AuthFixtures.instance(user)
    project = GraphFixtures.project(); worktree = GraphFixtures.worktree(instance1)
    peer_worktree = GraphFixtures.worktree(instance2)
    task = GraphFixtures.task(project, user, %{host_instance_id: instance1.id, worktree_id: worktree, execution_mode: "gdd"})
    peer_task = GraphFixtures.task(project, user, %{host_instance_id: instance2.id, worktree_id: peer_worktree, execution_mode: "gdd"})
    room = GraphFixtures.workroom(project, %{task_id: task, max_agent_hops: 3})
    peer_room = GraphFixtures.workroom(project, %{task_id: peer_task, max_agent_hops: 3})
    %{name: trace_name, user: user, workroom_id: room, task_id: task, worktree_id: worktree, instances: %{"inst1" => instance1, "inst2" => instance2},
      peer_workroom_id: peer_room, peer_task_id: peer_task, peer_worktree_id: peer_worktree,
      requests: %{}, runs: %{}, claims: %{}, tokens: %{}, switches: %{}, proofs: %{}, wrong_claim: Ecto.UUID.generate()}
  end
  defp dispatch!(ctx, action, observation, before_state, state, step) do
    case action do
      "admit_next" -> admit_next!(ctx, observation, step, "readonly")
      "admit_writer" -> admit_next!(ctx, observation, step, "writer")
      "admit_reader" -> admit_next!(ctx, observation, step, "readonly")
      "crash_requeue" -> crash_requeue!(ctx, observation, step)
      "advance_clock" -> advance_clock!(ctx, state, step)
      "daemon_restart" -> daemon_restart!(ctx, observation, state, step)
      "revoke_instance" -> revoke_instance!(ctx, observation, step)
      "progress" -> progress!(ctx, observation, before_state, step)
      "terminal" -> terminal!(ctx, observation, before_state, step)
      "publish_reply" -> publish_reply!(ctx, observation, step)
      "hold_stale_reply" -> hold_stale_reply!(ctx, observation, step)
      "release_claim" -> release_claim!(ctx, observation, step)
      "pause_take_over" -> pause_take_over!(ctx, observation, step)
      "relay_reserve" -> relay_reserve!(ctx, observation, step)
      "relay_release" -> relay_release!(ctx, observation, step)
      "initiate_switch" -> initiate_switch!(ctx, observation, step)
      "complete_switch" -> complete_switch!(ctx, observation, step)
      "record_stop_proof" -> record_stop_proof!(ctx, observation, step)
      "switch_disconnect" -> assert_switch_blocked!(ctx, observation, state, step)
      "switch_timeout" -> assert_switch_blocked!(ctx, observation, state, step)
      "wait_at_bound" -> {ctx, "accepted", ""}
      other -> raise("trace #{ctx.name} step #{step}: unrecognized step action #{inspect(other)}")
    end
  end
  defp admit_next!(ctx, observation, step, mode) do
    run_id = required_string!(ctx, observation, "runId", step)
    switch_target? = run_id == "r2" and Map.get(ctx, :expect_switch_target, false)
    {request_id, ctx} = if(switch_target?, do: {Map.get(ctx, :wake_request_id) || raise("trace #{ctx.name} step #{step}: missing switch wake request for r2"), ctx}, else: ensure_request!(ctx, run_id, mode))
    instance = instance_info!(ctx, observation["instanceId"] || instance_of(run_id), step)
    attrs = %{request_id: request_id, launch_id: "launch-" <> run_id, receipt_id: "rcpt-" <> run_id}
    room_id = if(run_id == "r4", do: ctx.peer_workroom_id, else: ctx.workroom_id)
    case Admission.admit_next(room_id, instance_credential(instance), attrs) do
      {:ok, admitted} ->
        generation = admitted["generation"]
        entry = %{run_id: admitted["run_id"], instance: instance, claim_id: admitted["claim_id"], generation: generation, run_token: admitted["run_token"]}
        if switch_target? do
          unless(admitted["execution_request_id"] == request_id and admitted["target_agent_profile"] == ctx.expected_profile and get_in(admitted, ["seed_payload", "switch_id"]) == ctx.expected_switch_id and get_in(admitted, ["seed_payload", "seeded_target_session_id"]) == ctx.expected_seed,
            do: raise("trace #{ctx.name} step #{step}: target B wake/seed mismatch #{inspect(admitted)}"))
        end
        ctx = Map.merge(ctx, %{runs: Map.put(ctx.runs, run_id, entry), claims: Map.put(ctx.claims, model_claim_name(run_id, generation), admitted["claim_id"]),
          tokens: Map.put(ctx.tokens, model_token_name(run_id, generation), admitted["run_token"])})
        {ctx, "accepted", ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end
  defp advance_clock!(ctx, state, step) do
    for {logical_run, entry} <- ctx.runs, get_in(state, ["runs", logical_run, "phase"]) == "Active", do: align_lease!(state, logical_run, entry.run_id, step)
    {ctx, "accepted", ""}
  end
  defp crash_requeue!(ctx, observation, step) do
    run_id = required_string!(ctx, observation, "runId", step)
    record = latest_run!(ctx, run_id, step); request_id = Map.fetch!(ctx.requests, run_id)
    Repo.update_all(from(r in "runs", where: r.id == type(^record.run_id, :binary_id)), set: [state: "stopped"])
    Repo.update_all(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id)), set: [state: "pending"])
    {ctx, "accepted", ""}
  end
  defp daemon_restart!(ctx, observation, state, step) do
    name = required_string!(ctx, observation, "instanceId", step); new_epoch = get_in(state, ["currentEpoch", name])
    instance = instance_info!(ctx, name, step)
    run_ids = Repo.all(from(r in "runs", where: r.instance_id == type(^instance.id, :binary_id) and is_nil(r.terminal_transition_id), select: r.id))
    if run_ids != [], do: Repo.update_all(from(l in "leases", where: l.run_id in ^run_ids), set: [runtime_epoch: new_epoch])
    {ctx, "accepted", ""}
  end
  defp revoke_instance!(ctx, observation, step) do
    instance = instance_info!(ctx, required_string!(ctx, observation, "instanceId", step), step)
    case Accounts.revoke_instance(instance.id, ctx.user.id) do :ok -> {ctx, "accepted", ""}; {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)} end
  end
  defp progress!(ctx, observation, before_state, step) do
    run_id = required_string!(ctx, observation, "runId", step); record = latest_run!(ctx, run_id, step)
    fence = required_map!(ctx, observation, "fence", step)
    align_lease!(before_state, run_id, record.run_id, step)
    attrs = %{claim_id: map_claim!(ctx, fence["claimId"], step), generation: fence["generation"], runtime_epoch: fence["runtimeEpoch"], observed_room_seq: 1}
    case Runs.record_progress(record.run_id, attrs, credential_for!(ctx, observation, fence, record, step)) do :ok -> {ctx, "accepted", ""}; {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)} end
  end
  defp terminal!(ctx, observation, before_state, step) do
    run_id = required_string!(ctx, observation, "runId", step); record = latest_run!(ctx, run_id, step)
    fence = required_map!(ctx, observation, "fence", step); transition_id = transition_id!(observation["tid"], step)
    align_lease!(before_state, run_id, record.run_id, step)
    body = %{"schema_version" => "symmetry.v2.terminal_transition", "generation" => fence["generation"], "claim_id" => map_claim!(ctx, fence["claimId"], step),
      "transition_id" => transition_id, "runtime_epoch" => fence["runtimeEpoch"], "state" => terminal_state!(observation["digest"], step)}
    case Runs.settle_terminal(record.run_id, transition_id, body, credential_for!(ctx, observation, fence, record, step)) do
      {:ok, {status, _receipt}} -> {ctx, Atom.to_string(status), ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end
  defp credential_for!(ctx, observation, fence, record, step) do
    case observation["credentialKind"] do
      "run_token" -> run_credential(record, map_token!(ctx, fence["leaseToken"], step))
      "instance_token" -> instance_credential(instance_info!(ctx, required_string!(ctx, fence, "instanceId", step), step))
      other -> raise("trace #{ctx.name} step #{step}: unrecognized credentialKind #{inspect(other)}")
    end
  end
  defp run_credential(entry, raw_token), do: %Credential{kind: :run_token, id: entry.run_id, instance_id: entry.instance.id, user_id: entry.instance.owner_user_id, raw_token: raw_token}
  defp instance_credential(instance), do: %Credential{kind: :instance_token, id: instance.id, instance_id: instance.id, user_id: instance.owner_user_id, record: instance}
  defp ensure_request!(ctx, run_id, mode) do
    case Map.get(ctx.requests, run_id) do
      nil ->
        room_id = if(run_id == "r4", do: ctx.peer_workroom_id, else: ctx.workroom_id)
        task_id = if(run_id == "r4", do: ctx.peer_task_id, else: ctx.task_id)
        request_id = Admission.insert_request!(%{workroom_id: room_id, task_id: if(mode == "writer", do: task_id), root_request_id: nil, kind: "chat_turn",
          stage: nil, disposition: "wake", access_mode: mode, target_agent_profile: "codex", cause_event_seq: System.unique_integer([:positive]),
          epoch_id: 0, reconcile_attempt: 0, seed_payload: nil, state: "pending"})
        {request_id, %{ctx | requests: Map.put(ctx.requests, run_id, request_id)}}
      request_id -> {request_id, ctx}
    end
  end
  defp align_lease!(before_state, logical_run, run_id, step) do
    clock = before_state["clock"]
    model_run = get_in(before_state, ["runs", logical_run]) || raise("step #{step}: trace has no run state")
    lease_expires_at = model_run["leaseExpiresAt"]
    unless is_integer(clock) and is_integer(lease_expires_at), do: raise("step #{step}: trace clock or leaseExpiresAt is not an integer")
    expires_at = DateTime.add(Clock.now(), (lease_expires_at - clock) * 60 + 5, :second)
    Repo.update_all(from(l in "leases", where: l.run_id == type(^run_id, :binary_id)), set: [expires_at: expires_at])
  end
  defp publish_reply!(ctx, observation, step) do
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    with {:ok, _} <- start_turn(entry, "turn-publish"),
         {:ok, _} <- Messages.publish_reply(ctx.workroom_id, entry.run_id, run_credential(entry, entry.run_token), Map.merge(run_attrs(entry), %{turn_id: "turn-publish", body: "conformance publish"})),
         do: {ctx, "accepted", ""}, else: ({:error, reason} -> {ctx, "rejected", Atom.to_string(reason)})
  end
  defp hold_stale_reply!(ctx, observation, step) do
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    with {:ok, _} <- start_turn(entry, "turn-hold"),
         {:ok, _} <- Messages.post_message(ctx.workroom_id, GraphFixtures.user_credential(ctx.user), %{body: "conformance newer", client_msg_id: "hold-#{System.unique_integer([:positive])}"}),
         {:ok, _} <- Messages.hold_stale_reply(ctx.workroom_id, entry.run_id, run_credential(entry, entry.run_token), Map.merge(run_attrs(entry), %{turn_id: "turn-hold", body: "conformance held"})),
         do: {ctx, "accepted", ""}, else: ({:error, reason} -> {ctx, "rejected", Atom.to_string(reason)})
  end
  defp start_turn(entry, turn_id), do: Steering.start_turn(entry.run_id, run_credential(entry, entry.run_token), Map.merge(run_attrs(entry), %{turn_id: turn_id, steer_mode: "native_mid_turn", seed_room_seq: 0, redaction_version: 0}))
  defp run_attrs(entry), do: %{claim_id: entry.claim_id, generation: entry.generation, runtime_epoch: 0}
  defp release_claim!(ctx, observation, step) do
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    instance = instance_info!(ctx, observation["instanceId"] || "inst1", step)
    claim = WriterLock.fetch(instance.id, ctx.worktree_id) || raise("trace #{ctx.name} step #{step}: no claim")
    fence = claim.owner_fence || raise("trace #{ctx.name} step #{step}: claim has no owner fence")
    proof = stop_proof(fence, observation)
    attrs = %{run_id: entry.run_id, claim_id: fence["claim_id"], generation: proof["generation"], runtime_epoch: fence["runtime_epoch"],
      owner_session_id: fence["owner_session_id"], launch_id: fence["launch_id"], receipt_id: fence["receipt_id"], stop_proof: proof}
    case WriterLock.release!(ctx.worktree_id, instance_credential(instance), attrs) do {:ok, _} -> {ctx, "accepted", ""}; {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)} end
  end
  defp pause_take_over!(ctx, _observation, _step) do
    task = Repo.one!(from t in "tasks", where: t.id == type(^ctx.task_id, :binary_id), select: %{driver_revision: t.driver_revision, mode_generation: t.mode_generation})
    case Driver.pause_take_over(ctx.task_id, GraphFixtures.user_credential(ctx.user), %{expected_driver_revision: task.driver_revision, expected_mode_generation: task.mode_generation}) do {:ok, _} -> {ctx, "accepted", ""}; {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)} end
  end
  defp relay_reserve!(ctx, _observation, _step) do
    now = Clock.now()
    id = Ecto.UUID.generate()
    Repo.insert_all("worktree_relay_transfers", [%{id: Ecto.UUID.dump!(id), task_id: Ecto.UUID.dump!(ctx.task_id), workroom_id: Ecto.UUID.dump!(ctx.workroom_id),
      source_instance_id: Ecto.UUID.dump!(ctx.instances["inst1"].id), source_worktree_id: Ecto.UUID.dump!(ctx.worktree_id),
      target_instance_id: Ecto.UUID.dump!(ctx.instances["inst2"].id), candidate_oid: String.duplicate("a", 40), file_manifest_sha256: String.duplicate("b", 64),
      manifest: %{}, excluded_paths: [], state: "reserved", expires_at: DateTime.shift(now, hour: 1), inserted_at: now, updated_at: now}])
    {Map.put(ctx, :relay_id, id), "accepted", ""}
  end
  defp relay_release!(ctx, _observation, _step) do
    Repo.update_all(from(t in "worktree_relay_transfers", where: t.id == type(^ctx.relay_id, :binary_id)), set: [state: "aborted", updated_at: Clock.now()]); {ctx, "accepted", ""}
  end
  defp initiate_switch!(ctx, observation, step) do
    key = required_string!(ctx, observation, "switchId", step); profile = required_string!(ctx, observation, "toProfile", step)
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    revision = Repo.one!(from t in "tasks", where: t.id == type(^ctx.task_id, :binary_id), select: t.driver_revision)
    case Switches.initiate(ctx.task_id, GraphFixtures.user_credential(ctx.user), %{from_run_id: entry.run_id, to_agent_profile: profile, expected_driver_revision: revision}) do
      {:ok, initiated} ->
        ctx = %{ctx | switches: Map.put(ctx.switches, key, initiated.switch_id)}
        {Map.put(ctx, :switch_profiles, Map.put(Map.get(ctx, :switch_profiles, %{}), key, profile)), "accepted", ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end
  defp complete_switch!(ctx, observation, step) do
    key = required_string!(ctx, observation, "switchId", step)
    switch_id = Map.get(ctx.switches, key) || raise("trace #{ctx.name} step #{step}: unknown switch #{key}")
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    claim = WriterLock.fetch(ctx.instances["inst1"].id, ctx.worktree_id) || raise("trace #{ctx.name} step #{step}: no claim")
    proof = Map.get(ctx.proofs, key) || synthetic_proof(claim.owner_fence || raise("trace #{ctx.name} step #{step}: no owner fence"))
    fidelity = %{"converted" => true, "installed" => false, "loaded" => false, "resumed" => nil, "seeded_target_session_id" => @seeded_target,
      "losses" => %{"encrypted_thinking_stripped" => 0, "role_flattened" => 0, "aborted_partial_tool" => 0, "truncated_tool_output" => 0, "fallback_constructed_context" => 0}}
    outcome = observation["switchOutcome"] || "completed"
    body = %{"schema_version" => "symmetry.v2.switch_completion", "switch_id" => switch_id, "worktree_id" => ctx.worktree_id, "from_run_id" => entry.run_id,
      "outcome" => outcome, "stop_proof" => proof, "fidelity" => fidelity}
    case Switches.complete(switch_id, instance_credential(ctx.instances["inst1"]), body) do
      {:ok, completed} ->
        wake = completed.wake_request_id
        if outcome == "completed" and not (is_binary(wake) and wake != ""), do: raise("trace #{ctx.name} step #{step}: completed switch returned no wake_request_id")
        ctx = if outcome == "completed", do: Map.merge(ctx, %{expect_switch_target: true, wake_request_id: wake, expected_seed: @seeded_target,
          expected_switch_id: switch_id, expected_profile: Map.fetch!(Map.get(ctx, :switch_profiles, %{}), key), requests: Map.put(ctx.requests, "r2", wake)}), else: ctx
        {ctx, "accepted", ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end
  defp record_stop_proof!(ctx, observation, step) do
    key = required_string!(ctx, observation, "switchId", step)
    switch_id = Map.get(ctx.switches, key) || raise("trace #{ctx.name} step #{step}: unknown switch #{key}")
    entry = latest_run!(ctx, required_string!(ctx, observation, "runId", step), step)
    claim = WriterLock.fetch(ctx.instances["inst1"].id, ctx.worktree_id) || raise("trace #{ctx.name} step #{step}: no claim")
    proof = stop_proof(claim.owner_fence || raise("trace #{ctx.name} step #{step}: no owner fence"), observation)
    body = %{"schema_version" => "symmetry.v2.switch_receipt", "switch_id" => switch_id, "worktree_id" => ctx.worktree_id, "from_run_id" => entry.run_id,
      "stop_proof" => proof, "fidelity" => %{"converted" => false, "installed" => false, "loaded" => false, "losses" => []}}
    case Runs.record_stop_proof(switch_id, body, instance_credential(ctx.instances["inst1"])) do
      {:ok, {status, _receipt}} ->
        ctx = if status == :accepted, do: Map.put(ctx, :proofs, Map.put(ctx.proofs, key, proof)), else: ctx
        {ctx, Atom.to_string(status), ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end
  defp assert_switch_blocked!(ctx, observation, state, step) do
    key = required_string!(ctx, observation, "switchId", step)
    switch_id = Map.get(ctx.switches, key) || raise("trace #{ctx.name} step #{step}: unknown switch #{key}")
    logical = required_string!(ctx, observation, "runId", step); entry = latest_run!(ctx, logical, step)
    align_lease!(state, logical, entry.run_id, step)
    claim = WriterLock.fetch(ctx.instances["inst1"].id, ctx.worktree_id) || raise("trace #{ctx.name} step #{step}: no claim")
    h_state = Repo.one!(from h in "agent_switch_handoffs", where: h.switch_id == type(^switch_id, :binary_id), select: h.state)
    unless(claim.active_switch_id == switch_id and claim.fenced_until_stop_of_run_id == entry.run_id and claim.owner_run_id == entry.run_id and h_state == "pending",
      do: raise("trace #{ctx.name} step #{step}: switch claim is not blocked across disconnect/timeout"))
    {ctx, "accepted", ""}
  end
  defp synthetic_proof(fence), do: %{"wait_stopped" => true, "os_mechanism" => "windows_job_object", "claim_id" => fence["claim_id"], "generation" => fence["generation"], "runtime_epoch" => fence["runtime_epoch"], "owner_session_id" => fence["owner_session_id"], "launch_id" => fence["launch_id"], "receipt_id" => fence["receipt_id"]}
  defp stop_proof(fence, observation) do
    wait_stopped = if(is_boolean(observation["proofWaitStopped"]), do: observation["proofWaitStopped"], else: raise("missing proofWaitStopped"))
    gen = if(is_integer(observation["proofGeneration"]) and observation["proofGeneration"] > 0, do: observation["proofGeneration"], else: raise("invalid proofGeneration"))
    Map.merge(synthetic_proof(fence), %{"wait_stopped" => wait_stopped, "generation" => gen})
  end
  defp validate_outcome!(name, step, action, observation, outcome, error) do
    expected = {observation["outcome"], observation["error"]}
    unless({outcome, error} == expected,
      do: raise("trace #{name} step #{step} action=#{action}: expected outcome=#{inspect(elem(expected, 0))} error=#{inspect(elem(expected, 1))} got outcome=#{inspect(outcome)} error=#{inspect(error)}"))
  end
  defp assert_post_state!(ctx, name, step, observation, state) do
    run_id = observation["runId"]
    model_runs = state["runs"] || %{}
    if is_binary(run_id) and Map.has_key?(model_runs, run_id) do
      model = Map.fetch!(model_runs, run_id)
      case model["phase"] do
        "Pending" -> check_pending!(ctx, name, step, run_id)
        "Active" ->
          row = fetch_run!(latest_run!(ctx, run_id, step).run_id)
          current_epoch = Map.get(state["currentEpoch"] || %{}, instance_of(run_id), model["runtimeEpoch"])
          progressed_ok? = if(model["progressed"], do: row.advisory_progress_seq > 0, else: row.advisory_progress_seq == 0)
          unless row.generation == model["generation"] and row.state in @active_states and is_nil(row.terminal_transition_id) and row.lease_runtime_epoch == current_epoch and progressed_ok? do
            raise("trace #{name} step #{step}: active run row mismatch #{inspect(row)}")
          end
        "Settled" ->
          row = fetch_run!(latest_run!(ctx, run_id, step).run_id)
          expected_tid = transition_id!(model["terminalTransitionId"], step)
          expected_state = terminal_state!(model["terminalBodyDigest"], step)
          unless row.generation == model["generation"] and row.terminal_transition_id == expected_tid and row.state == expected_state and is_binary(row.terminal_body_sha256) and row.lease_runtime_epoch == model["runtimeEpoch"] do
            raise("trace #{name} step #{step}: settled run row mismatch #{inspect(row)}")
          end
        other -> raise("trace #{name} step #{step}: unknown model phase #{inspect(other)}")
      end
    end
    instance_name = observation["instanceId"] || if(is_binary(run_id), do: instance_of(run_id))
    if instance_name do
      instance = instance_info!(ctx, instance_name, step)
      revoked? = Repo.one!(from(i in "instances", where: i.id == type(^instance.id, :binary_id), select: not is_nil(i.revoked_at)))
      model_revoked? = MapSet.member?(state["revokedInstances"] || MapSet.new(), instance_name)
      if revoked? != model_revoked?, do: raise("trace #{name} step #{step}: instance #{instance_name} revoked=#{revoked?} model=#{model_revoked?}")
    end
    check_claim!(ctx, name, step, state)
    check_handoffs!(ctx, name, step, state)
    check_pausing!(ctx, name, step, state)
  end
  defp check_claim!(ctx, name, step, state) do
    model_claim = get_in(state, ["claims", "wt1"])
    if is_map(model_claim) do
      actual = WriterLock.fetch(ctx.instances["inst1"].id, ctx.worktree_id) || %{owner_run_id: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil}
      unless(actual.owner_run_id == run_ref(ctx, model_claim["ownerRunId"], step) and actual.active_switch_id == switch_ref(ctx, model_claim["activeSwitchId"], step) and actual.fenced_until_stop_of_run_id == run_ref(ctx, model_claim["fencedUntilStopOfRunId"], step),
        do: raise("trace #{name} step #{step}: claim row mismatch #{inspect(actual)}"))
    end
    peer_claim = get_in(state, ["claims", "wt2"])
    if is_map(peer_claim) do
      actual_peer = WriterLock.fetch(ctx.instances["inst2"].id, ctx.peer_worktree_id) || %{owner_run_id: nil, active_switch_id: nil, fenced_until_stop_of_run_id: nil}
      unless(actual_peer.owner_run_id == run_ref(ctx, peer_claim["ownerRunId"], step),
        do: raise("trace #{name} step #{step}: peer claim row mismatch #{inspect(actual_peer)}"))
    end
  end
  defp check_handoffs!(ctx, name, step, state) do
    if is_map(state["handoffs"]) do
      for {key, model} <- state["handoffs"], is_map(model), model["state"] != "" do
        actual = Repo.one!(from h in "agent_switch_handoffs", where: h.switch_id == type(^switch_ref(ctx, key, step), :binary_id), select: h.state)
        unless actual == model["state"], do: raise("trace #{name} step #{step}: handoff #{key} state #{actual} != #{model["state"]}")
      end
    end
  end
  defp check_pausing!(ctx, name, step, state) do
    if Map.has_key?(state, "pausingRunId") do
      raw = Repo.one!(from t in "tasks", where: t.id == type(^ctx.task_id, :binary_id), select: t.pausing_until_stop_of_run_id)
      expected = case state["pausingRunId"] do "" -> nil; rid -> latest_run!(ctx, rid, step).run_id end
      unless uuid_string(raw) == expected, do: raise("trace #{name} step #{step}: pausing run #{inspect(uuid_string(raw))} != #{inspect(expected)}")
    end
  end
  defp run_ref(_ctx, "", _step), do: nil
  defp run_ref(ctx, run_id, step), do: latest_run!(ctx, run_id, step).run_id
  defp switch_ref(_ctx, "", _step), do: nil
  defp switch_ref(ctx, key, step), do: Map.get(ctx.switches, key) || raise("trace #{ctx.name} step #{step}: unknown switch #{key}")
  defp check_pending!(ctx, name, step, run_id) do
    case Map.get(ctx.requests, run_id) do
      nil -> :ok
      request_id ->
        query = from(r in "runs", where: r.execution_request_id == type(^request_id, :binary_id) and r.state in ^@active_states)
        if Repo.aggregate(query, :count) != 0, do: raise("trace #{name} step #{step}: run should be pending but active rows exist")
    end
  end
  defp fetch_run!(run_id) do
    Repo.one!(from(r in "runs", join: l in "leases", on: l.run_id == r.id, where: r.id == type(^run_id, :binary_id),
      select: %{id: r.id, generation: r.generation, state: r.state, terminal_transition_id: r.terminal_transition_id,
                terminal_body_sha256: r.terminal_body_sha256, advisory_progress_seq: r.advisory_progress_seq, lease_runtime_epoch: l.runtime_epoch}))
  end
  defp latest_run!(ctx, run_id, step), do: Map.get(ctx.runs, run_id) || raise("trace #{ctx.name} step #{step}: no admitted run for #{run_id}")
  defp instance_info!(ctx, name, step), do: Map.get(ctx.instances, name) || raise("trace #{ctx.name} step #{step}: unknown instance #{inspect(name)}")
  defp map_claim!(ctx, "wrong-claim", _step), do: ctx.wrong_claim
  defp map_claim!(ctx, name, step) when is_binary(name), do: Map.get(ctx.claims, name) || raise("trace #{ctx.name} step #{step}: unknown model claim id #{inspect(name)}")
  defp map_token!(_ctx, "wrong-token", _step), do: "wrong-token"
  defp map_token!(ctx, name, step) when is_binary(name), do: Map.get(ctx.tokens, name) || raise("trace #{ctx.name} step #{step}: unknown model lease token #{inspect(name)}")
  defp instance_of(run_id) when run_id in ["r1", "r2", "r3", "r5"], do: "inst1"
  defp instance_of("r4"), do: "inst2"
  defp model_claim_name(run_id, generation), do: "c" <> String.last(run_id) <> generation_letter(generation)
  defp model_token_name(run_id, generation), do: "t" <> String.last(run_id) <> generation_letter(generation)
  defp generation_letter(1), do: "a"
  defp generation_letter(2), do: "b"
  defp generation_letter(_other), do: "c"
  defp uuid_string(nil), do: nil
  defp uuid_string(v) when is_binary(v) and byte_size(v) == 16, do: Ecto.UUID.load!(v)
  defp uuid_string(v) when is_binary(v), do: v
  defp transition_id!("t1", _step), do: "terminal-t1"
  defp transition_id!("t2", _step), do: "terminal-t2"
  defp transition_id!(other, step), do: raise("step #{step}: unknown terminal id #{inspect(other)}")
  defp terminal_state!("d1", _step), do: "succeeded"
  defp terminal_state!("d2", _step), do: "failed"
  defp terminal_state!(other, step), do: raise("step #{step}: unknown body digest #{inspect(other)}")
  defp required_string!(ctx, map, key, step) do
    case Map.get(map, key) do v when is_binary(v) and v != "" -> v; v -> raise("trace #{ctx.name} step #{step}: #{key} must be a non-empty string, got #{inspect(v)}") end
  end
  defp required_map!(ctx, map, key, step) do
    case Map.get(map, key) do v when is_map(v) -> v; v -> raise("trace #{ctx.name} step #{step}: #{key} must be a map, got #{inspect(v)}") end
  end
  defp decode_itf_state(state) when is_map(state), do: Map.new(state, fn {key, value} -> {key, decode_itf(value)} end)
  defp decode_itf(%{"#bigint" => value}) when is_binary(value), do: String.to_integer(value)
  defp decode_itf(%{"#set" => values}) when is_list(values), do: MapSet.new(Enum.map(values, &decode_itf/1))
  defp decode_itf(%{"#map" => pairs}) when is_list(pairs), do: Map.new(pairs, fn [key, value] -> {decode_itf(key), decode_itf(value)} end)
  defp decode_itf(%{"#tup" => values}) when is_list(values), do: Enum.map(values, &decode_itf/1)
  defp decode_itf(%{"tag" => tag, "value" => _value}) when is_binary(tag), do: tag
  defp decode_itf(list) when is_list(list), do: Enum.map(list, &decode_itf/1)
  defp decode_itf(map) when is_map(map), do: Map.new(map, fn {key, value} -> {key, decode_itf(value)} end)
  defp decode_itf(value), do: value
end
