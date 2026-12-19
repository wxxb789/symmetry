defmodule SymmetryControl.RunFenceConformanceTest do
  use ExUnit.Case, async: false

  import Ecto.Query

  alias Ecto.Adapters.SQL.Sandbox
  alias SymmetryControl.Accounts
  alias SymmetryControl.Accounts.Credential
  alias SymmetryControl.Clock
  alias SymmetryControl.Repo
  alias SymmetryControl.Runs
  alias SymmetryControl.Workrooms.Admission

  @traces_dir Path.expand("../../specs/quint/traces", __DIR__)
  @active_states ["claimed", "running", "stopping"]
  @required_errors ~w(ownership_lost lease_expired terminal_grace_expired idempotency_conflict
                      terminal_already_settled credential_revoked)

  test "replays every checked-in Run Fence witness trace through the production seams" do
    seen =
      Enum.reduce(discover_traces!(), MapSet.new(), fn {name, document}, acc ->
        :ok = Sandbox.checkout(Repo)

        try do
          MapSet.union(acc, replay_trace!(name, document))
        after
          Sandbox.checkin(Repo)
        end
      end)

    for code <- @required_errors do
      assert code in seen, "replayed traces never asserted #{code}; seen=#{inspect(MapSet.to_list(seen))}"
    end
  end

  @doc false
  def discover_traces! do
    files = @traces_dir |> Path.join("*.itf.json") |> Path.wildcard() |> Enum.sort()
    if files == [], do: raise("no checked-in Run Fence traces found under #{@traces_dir}")
    Enum.map(files, fn path -> {Path.basename(path), decode_trace!(File.read!(path))} end)
  end

  @doc false
  def decode_trace!(json) do
    case Jason.decode!(json) do
      %{"states" => states} = document when is_list(states) -> document
      _other -> raise("trace is not an ITF document with states")
    end
  end

  @doc false
  def replay_traces!(traces) when is_list(traces) do
    if traces == [], do: raise("Run Fence trace set is empty")
    Enum.reduce(traces, MapSet.new(), fn {name, document}, seen ->
      MapSet.union(seen, replay_trace!(name, document))
    end)
  end

  @doc false
  def replay_trace!(name, %{"states" => states}) when is_list(states) and length(states) > 1 do
    decoded = Enum.map(states, &decode_itf_state/1)
    {_ctx, seen} = run_steps(name, init_context(name), decoded)
    seen
  end

  def replay_trace!(name, _document), do: raise("trace #{name} has no steps")

  defp run_steps(trace_name, ctx, states) do
    states
    |> Enum.with_index()
    |> Enum.drop(1)
    |> Enum.reduce({ctx, MapSet.new()}, fn {state, step}, {ctx, seen} ->
      before_state = Enum.at(states, step - 1)
      observation = state["lastStep"]
      unless is_map(observation), do: raise("trace #{trace_name} step #{step}: missing lastStep observation")
      action = observation["stepAction"]
      unless is_binary(action) and action != "", do: raise("trace #{trace_name} step #{step}: missing step action")
      {ctx, outcome, error} = dispatch!(ctx, action, observation, before_state, state, step)
      validate_outcome!(trace_name, step, action, observation, outcome, error)
      assert_post_state!(ctx, trace_name, step, observation, state)
      {ctx, if(error == "", do: seen, else: MapSet.put(seen, error))}
    end)
  end

  defp init_context(trace_name) do
    user = SymmetryControl.AuthFixtures.user(%{})
    {instance1, _token1} = SymmetryControl.AuthFixtures.instance(user)
    {instance2, _token2} = SymmetryControl.AuthFixtures.instance(user)
    project = SymmetryControl.GraphFixtures.project()
    workroom_id = SymmetryControl.GraphFixtures.workroom(project)
    %{
      name: trace_name,
      user: user,
      workroom_id: workroom_id,
      instances: %{"inst1" => instance1, "inst2" => instance2},
      requests: %{}, runs: %{}, claims: %{}, tokens: %{},
      wrong_claim: Ecto.UUID.generate()
    }
  end

  defp dispatch!(ctx, action, observation, before_state, state, step) do
    case action do
      "admit_next" -> admit_next!(ctx, observation, step)
      "crash_requeue" -> crash_requeue!(ctx, observation, step)
      "advance_clock" -> {ctx, "accepted", ""}
      "daemon_restart" -> daemon_restart!(ctx, observation, state, step)
      "revoke_instance" -> revoke_instance!(ctx, observation, step)
      "progress" -> progress!(ctx, observation, before_state, step)
      "terminal" -> terminal!(ctx, observation, before_state, step)
      "wait_at_bound" -> {ctx, "accepted", ""}
      other -> raise("trace #{ctx.name} step #{step}: unrecognized step action #{inspect(other)}")
    end
  end

  defp admit_next!(ctx, observation, step) do
    run_id = required_string!(ctx, observation, "runId", step)
    {request_id, ctx} = ensure_request!(ctx, run_id)
    instance = instance_info!(ctx, instance_of(run_id), step)
    credential = instance_credential(ctx, instance)

    result =
      case Admission.admit_next(ctx.workroom_id, credential, %{request_id: request_id}) do
        {:ok, admitted} ->
        record = %{
          run_id: admitted["run_id"], claim_id: admitted["claim_id"], generation: admitted["generation"],
          raw_token: admitted["run_token"], request_id: request_id, instance: instance
        }
        previous = Map.get(ctx.runs, run_id, %{latest: nil, generations: %{}})
        ctx = %{
          ctx
          | runs: Map.put(ctx.runs, run_id, %{latest: record, generations: Map.put(previous.generations, record.generation, record)}),
            claims: Map.put(ctx.claims, model_claim_name(run_id, record.generation), record.claim_id),
            tokens: Map.put(ctx.tokens, model_token_name(run_id, record.generation), record.raw_token)
        }
        {ctx, :accepted}
        {:error, reason} ->
          {ctx, {:error, reason}}
      end
    case result do
      {ctx, :accepted} -> {ctx, "accepted", ""}
      {ctx, {:error, reason}} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end

  defp crash_requeue!(ctx, observation, step) do
    run_id = required_string!(ctx, observation, "runId", step)
    record = latest_run!(ctx, run_id, step)
    request_id = Map.fetch!(ctx.requests, run_id)
    Repo.update_all(from(r in "runs", where: r.id == type(^record.run_id, :binary_id)), set: [state: "stopped"])
    Repo.update_all(from(e in "execution_requests", where: e.id == type(^request_id, :binary_id)), set: [state: "pending"])
    {ctx, "accepted", ""}
  end

  defp daemon_restart!(ctx, observation, state, step) do
    instance_name = required_string!(ctx, observation, "instanceId", step)
    new_epoch = get_in(state, ["currentEpoch", instance_name])
    instance = instance_info!(ctx, instance_name, step)
    run_ids = Repo.all(from(r in "runs", where: r.instance_id == type(^instance.id, :binary_id), select: r.id))
    if run_ids != [], do: Repo.update_all(from(l in "leases", where: l.run_id in ^run_ids), set: [runtime_epoch: new_epoch])
    {ctx, "accepted", ""}
  end

  defp revoke_instance!(ctx, observation, step) do
    instance_name = required_string!(ctx, observation, "instanceId", step)
    instance = instance_info!(ctx, instance_name, step)
    case Accounts.revoke_instance(instance.id, ctx.user.id) do
      :ok -> {ctx, "accepted", ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end

  defp progress!(ctx, observation, before_state, step) do
    run_id = required_string!(ctx, observation, "runId", step)
    record = latest_run!(ctx, run_id, step)
    fence = required_map!(ctx, observation, "fence", step)
    align_lease!(before_state, run_id, record.run_id, step)
    attrs = %{
      claim_id: map_claim!(ctx, fence["claimId"], step),
      generation: fence["generation"],
      runtime_epoch: fence["runtimeEpoch"],
      observed_room_seq: 1
    }
    credential = credential_for!(ctx, observation, fence, record, step)
    result = Runs.record_progress(record.run_id, attrs, credential)
    case result do
      :ok -> {ctx, "accepted", ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end

  defp terminal!(ctx, observation, before_state, step) do
    run_id = required_string!(ctx, observation, "runId", step)
    record = latest_run!(ctx, run_id, step)
    fence = required_map!(ctx, observation, "fence", step)
    transition_id = transition_id!(observation["tid"], step)
    body = %{
      "schema_version" => "symmetry.v2.terminal_transition",
      "generation" => fence["generation"],
      "claim_id" => map_claim!(ctx, fence["claimId"], step),
      "transition_id" => transition_id,
      "runtime_epoch" => fence["runtimeEpoch"],
      "state" => terminal_state!(observation["digest"], step)
    }
    align_lease!(before_state, run_id, record.run_id, step)
    credential = credential_for!(ctx, observation, fence, record, step)
    result = Runs.settle_terminal(record.run_id, transition_id, body, credential)
    case result do
      {:ok, {status, _receipt}} -> {ctx, Atom.to_string(status), ""}
      {:error, reason} -> {ctx, "rejected", Atom.to_string(reason)}
    end
  end

  defp credential_for!(ctx, observation, fence, record, step) do
    case observation["credentialKind"] do
      "run_token" ->
        %Credential{
          kind: :run_token, id: record.run_id, instance_id: record.instance.id,
          user_id: ctx.user.id, raw_token: map_token!(ctx, fence["leaseToken"], step)
        }
      "instance_token" ->
        instance = instance_info!(ctx, required_string!(ctx, fence, "instanceId", step), step)
        instance_credential(ctx, instance)
      other ->
        raise("trace #{ctx.name} step #{step}: unrecognized credentialKind #{inspect(other)}")
    end
  end

  defp instance_credential(ctx, instance) do
    %Credential{kind: :instance_token, id: instance.id, instance_id: instance.id, user_id: ctx.user.id}
  end

  defp ensure_request!(ctx, run_id) do
    case Map.get(ctx.requests, run_id) do
      nil ->
        request_id =
          Admission.insert_request!(%{
            workroom_id: ctx.workroom_id, task_id: nil, root_request_id: nil, kind: "chat_turn", stage: nil,
            disposition: "wake", access_mode: "readonly", target_agent_profile: "codex",
            cause_event_seq: System.unique_integer([:positive]), epoch_id: 0, reconcile_attempt: 0,
            seed_payload: nil, state: "pending"
          })
        {request_id, %{ctx | requests: Map.put(ctx.requests, run_id, request_id)}}
      request_id ->
        {request_id, ctx}
    end
  end

  defp align_lease!(before_state, logical_run, run_id, step) do
    clock = before_state["clock"]
    model_run = get_in(before_state, ["runs", logical_run]) || raise("step #{step}: trace has no run state")
    lease_expires_at = model_run["leaseExpiresAt"]
    unless is_integer(clock) and is_integer(lease_expires_at) do
      raise("step #{step}: trace clock or leaseExpiresAt is not an integer")
    end
    # Map the model's minute clock onto wall time; +5s keeps exact boundaries stable.
    expires_at = DateTime.add(Clock.now(), (lease_expires_at - clock) * 60 + 5, :second)
    Repo.update_all(from(l in "leases", where: l.run_id == type(^run_id, :binary_id)), set: [expires_at: expires_at])
  end

  defp validate_outcome!(name, step, action, observation, outcome, error) do
    expected_outcome = observation["outcome"]
    expected_error = observation["error"]
    unless outcome == expected_outcome and error == expected_error do
      raise("trace #{name} step #{step} action=#{action}: expected outcome=#{inspect(expected_outcome)} " <>
              "error=#{inspect(expected_error)} got outcome=#{inspect(outcome)} error=#{inspect(error)}")
    end
  end

  defp assert_post_state!(ctx, name, step, observation, state) do
    run_id = observation["runId"]
    model_runs = state["runs"] || %{}
    if is_binary(run_id) and Map.has_key?(model_runs, run_id) do
      model = Map.fetch!(model_runs, run_id)
      phase = model["phase"]
      row = if phase == "Pending", do: nil, else: fetch_run!(latest_run!(ctx, run_id, step).run_id)
      case phase do
        "Pending" ->
          check_pending!(ctx, name, step, run_id)
        "Active" ->
          unless row.generation == model["generation"] and row.state in @active_states and is_nil(row.terminal_transition_id) do
            raise("trace #{name} step #{step}: active run row mismatch #{inspect(row)}")
          end
        "Settled" ->
          expected_tid = transition_id!(model["terminalTransitionId"], step)
          expected_state = terminal_state!(model["terminalBodyDigest"], step)
          unless row.generation == model["generation"] and row.terminal_transition_id == expected_tid and
                   row.state == expected_state and is_binary(row.terminal_body_sha256) do
            raise("trace #{name} step #{step}: settled run row mismatch #{inspect(row)}")
          end
        other ->
          raise("trace #{name} step #{step}: unknown model phase #{inspect(other)}")
      end
    end
    instance_name = observation["instanceId"] || if(is_binary(run_id), do: instance_of(run_id))
    if instance_name do
      instance = instance_info!(ctx, instance_name, step)
      revoked? = Repo.one!(from(i in "instances", where: i.id == type(^instance.id, :binary_id), select: not is_nil(i.revoked_at)))
      model_revoked? = MapSet.member?(state["revokedInstances"] || MapSet.new(), instance_name)
      if revoked? != model_revoked? do
        raise("trace #{name} step #{step}: instance #{instance_name} revoked=#{revoked?} model=#{model_revoked?}")
      end
    end
  end

  defp check_pending!(ctx, name, step, run_id) do
    case Map.get(ctx.requests, run_id) do
      nil ->
        :ok
      request_id ->
        query = from(r in "runs", where: r.execution_request_id == type(^request_id, :binary_id) and r.state in ^@active_states)
        active = Repo.aggregate(query, :count)
        if active != 0, do: raise("trace #{name} step #{step}: run should be pending but #{active} active rows exist")
    end
  end

  defp fetch_run!(run_id) do
    Repo.one!(from(r in "runs", where: r.id == type(^run_id, :binary_id),
      select: map(r, [:id, :generation, :state, :terminal_transition_id, :terminal_body_sha256])))
  end

  defp latest_run!(ctx, run_id, step) do
    case get_in(ctx.runs, [run_id, :latest]) do
      nil -> raise("trace #{ctx.name} step #{step}: no admitted run for #{run_id}")
      record -> record
    end
  end

  defp instance_info!(ctx, instance_name, step) do
    case Map.get(ctx.instances, instance_name) do
      nil -> raise("trace #{ctx.name} step #{step}: unknown instance #{inspect(instance_name)}")
      info -> info
    end
  end

  defp map_claim!(ctx, "wrong-claim", _step), do: ctx.wrong_claim
  defp map_claim!(ctx, name, step) when is_binary(name) do
    Map.get(ctx.claims, name) || raise("trace #{ctx.name} step #{step}: unknown model claim id #{inspect(name)}")
  end
  defp map_token!(_ctx, "wrong-token", _step), do: "wrong-token"
  defp map_token!(ctx, name, step) when is_binary(name) do
    Map.get(ctx.tokens, name) || raise("trace #{ctx.name} step #{step}: unknown model lease token #{inspect(name)}")
  end

  defp instance_of("r1"), do: "inst1"
  defp instance_of("r2"), do: "inst2"
  defp model_claim_name(run_id, generation), do: "c" <> String.last(run_id) <> generation_letter(generation)
  defp model_token_name(run_id, generation), do: "t" <> String.last(run_id) <> generation_letter(generation)
  defp generation_letter(1), do: "a"
  defp generation_letter(2), do: "b"
  defp generation_letter(_other), do: "c"

  defp transition_id!("t1", _step), do: "terminal-t1"
  defp transition_id!("t2", _step), do: "terminal-t2"
  defp transition_id!(other, step), do: raise("step #{step}: unknown terminal id #{inspect(other)}")

  defp terminal_state!("d1", _step), do: "succeeded"
  defp terminal_state!("d2", _step), do: "failed"
  defp terminal_state!(other, step), do: raise("step #{step}: unknown body digest #{inspect(other)}")

  defp required_string!(ctx, map, key, step) do
    case Map.get(map, key) do
      value when is_binary(value) and value != "" -> value
      other -> raise("trace #{ctx.name} step #{step}: #{key} must be a non-empty string, got #{inspect(other)}")
    end
  end

  defp required_map!(ctx, map, key, step) do
    case Map.get(map, key) do
      value when is_map(value) -> value
      other -> raise("trace #{ctx.name} step #{step}: #{key} must be a map, got #{inspect(other)}")
    end
  end

  defp decode_itf_state(state) when is_map(state) do
    Map.new(state, fn {key, value} -> {key, decode_itf(value)} end)
  end

  defp decode_itf(%{"#bigint" => value}) when is_binary(value), do: String.to_integer(value)
  defp decode_itf(%{"#set" => values}) when is_list(values), do: MapSet.new(Enum.map(values, &decode_itf/1))
  defp decode_itf(%{"#map" => pairs}) when is_list(pairs) do
    Map.new(pairs, fn [key, value] -> {decode_itf(key), decode_itf(value)} end)
  end
  defp decode_itf(%{"#tup" => values}) when is_list(values), do: Enum.map(values, &decode_itf/1)
  defp decode_itf(%{"tag" => tag, "value" => _value}) when is_binary(tag), do: tag
  defp decode_itf(list) when is_list(list), do: Enum.map(list, &decode_itf/1)
  defp decode_itf(map) when is_map(map), do: Map.new(map, fn {key, value} -> {key, decode_itf(value)} end)
  defp decode_itf(value), do: value
end
