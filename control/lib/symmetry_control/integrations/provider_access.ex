defmodule SymmetryControl.Integrations.ProviderAccess do
  @moduledoc false

  use GenServer

  import Ecto.Query

  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Integrations.ChangeAction
  alias SymmetryControl.Integrations.ProviderAccess.ClaimScope
  alias SymmetryControl.Integrations.ProviderAccess.IntentLifecycle
  alias SymmetryControl.Integrations.ProviderAccess.Policy
  alias SymmetryControl.Integrations.ProviderActionIntent
  alias SymmetryControl.Orchestration.Run
  alias SymmetryControl.Orchestration.Task
  alias SymmetryControl.Repo
  alias SymmetryControl.RequestHash

  @max_recovery_jobs 4
  @default_recovery_interval_ms 5_000
  @default_dispatch_timeout_ms 60_000

  @spec start_link(keyword()) :: GenServer.on_start()
  def start_link(opts \\ []), do: GenServer.start_link(__MODULE__, opts, name: __MODULE__)

  @spec lock_claim_scope(Ecto.UUID.t()) :: {:ok, map() | nil} | {:error, atom()}
  defdelegate lock_claim_scope(run_id), to: ClaimScope

  @doc false
  @spec exact_claim_replay?(Ecto.UUID.t(), map()) :: boolean()
  defdelegate exact_claim_replay?(run_id, request), to: ClaimScope

  @spec issue(map() | nil, Run.t(), Task.t()) :: {:ok, map() | nil} | {:error, atom()}
  defdelegate issue(scope, run, task), to: ClaimScope

  @spec persist_claim_access(Run.t(), map() | nil) :: {:ok, Run.t()} | {:error, atom()}
  defdelegate persist_claim_access(run, provider_access), to: ClaimScope

  @spec replay_claim_access(Run.t(), Task.t()) :: {:ok, map() | nil} | {:error, atom()}
  defdelegate replay_claim_access(run, task), to: ClaimScope

  @spec execute(String.t(), Ecto.UUID.t(), Ecto.UUID.t(), String.t(), map()) ::
          {:ok, map()} | {:error, atom()}
  def execute(token, action_id, resource_id, operation, input)
      when is_binary(token) and is_binary(action_id) and is_binary(resource_id) and is_binary(operation) and is_map(input) do
    with {:ok, action_id} <- Ecto.UUID.cast(action_id),
         {:ok, resource_id} <- Ecto.UUID.cast(resource_id),
         true <- operation in Policy.all_operations() || {:error, :invalid_request},
         {:ok, claims} <- ClaimScope.verify_token(token),
         :ok <- reject_token_content(input, token),
         {:ok, caller_input} <- normalize_caller_input(operation, input) do
      request_body = request_body(resource_id, operation, caller_input)
      request_hash = RequestHash.write(request_body)

      try do
        payload =
          {claims, action_id, resource_id, operation, caller_input, request_hash, request_body}

        GenServer.call(
          __MODULE__,
          {:execute, payload},
          :infinity
        )
      catch
        :exit, _reason -> {:error, :provider_failure}
      end
    else
      :error -> {:error, :invalid_request}
      {:error, reason} -> {:error, reason}
    end
  end

  def execute(_, _, _, _, _), do: {:error, :invalid_request}

  @impl true
  def init(_opts) do
    Process.flag(:trap_exit, true)

    case Postgrex.start_link(postgrex_options()) do
      {:ok, lock_connection} ->
        send(self(), :recovery_sweep)

        {:ok,
         %{
           jobs: %{},
           recovering: MapSet.new(),
           held_locks: MapSet.new(),
           lock_connection: lock_connection
         }}

      {:error, reason} ->
        {:stop, reason}
    end
  end

  @impl true
  def handle_call({:execute, request}, from, state) do
    {:noreply, start_dispatch_job(state, from, {:request, request})}
  end

  def handle_call({:acquire_dispatch_lock, intent_id}, {worker, _tag}, state) do
    key = advisory_key(intent_id)

    if MapSet.member?(state.held_locks, key) do
      {:reply, {:error, :state_conflict}, state}
    else
      case Postgrex.query(
             state.lock_connection,
             "SELECT pg_try_advisory_lock($1, $2)",
             key
           ) do
        {:ok, %Postgrex.Result{rows: [[true]]}} ->
          jobs = Map.update!(state.jobs, worker, &Map.put(&1, :lock_key, key))

          {:reply, :ok, %{state | jobs: jobs, held_locks: MapSet.put(state.held_locks, key)}}

        {:ok, %Postgrex.Result{rows: [[false]]}} ->
          {:reply, {:error, :state_conflict}, state}

        {:error, _reason} ->
          {:reply, {:error, :provider_failure}, state}
      end
    end
  end

  def handle_call({:release_dispatch_lock, key}, {worker, _tag}, state) do
    state = release_dispatch_lock(state, worker, key)
    {:reply, :ok, state}
  end

  @impl true
  def handle_info(:recovery_sweep, state) do
    schedule_recovery_sweep()
    {:noreply, start_recovery_jobs(state)}
  end

  def handle_info(:recover_interrupted_dispatches, state) do
    {:noreply, start_recovery_jobs(state)}
  end

  def handle_info({:provider_action_complete, pid, result}, state) do
    state = release_job_lock(state, pid)

    case pop_job(state, pid) do
      {nil, _jobs} ->
        {:noreply, state}

      {%{from: from}, state} ->
        Process.unlink(pid)
        reply(from, result)
        {:noreply, state}
    end
  end

  def handle_info({:EXIT, pid, reason}, %{lock_connection: pid} = state) do
    {:stop, {:dispatch_lock_connection_lost, reason}, state}
  end

  def handle_info({:EXIT, pid, _reason}, state) do
    state = release_job_lock(state, pid)

    case pop_job(state, pid) do
      {nil, _jobs} ->
        {:noreply, state}

      {job, state} ->
        reply(job.from, {:error, :provider_failure})

        if is_nil(job.intent_id), do: send(self(), :recover_interrupted_dispatches)
        {:noreply, state}
    end
  end

  def handle_info({:dispatch_timeout, pid}, state) do
    if Map.has_key?(state.jobs, pid), do: Process.exit(pid, :kill)
    {:noreply, state}
  end

  @impl true
  def terminate(_reason, state) do
    Enum.each(state.jobs, fn {_pid, job} -> cancel_timer(job.timeout_ref) end)

    state.jobs
    |> Map.keys()
    |> Enum.map(fn pid ->
      reference = Process.monitor(pid)
      Process.exit(pid, :kill)
      {pid, reference}
    end)
    |> Enum.each(fn {pid, reference} ->
      receive do
        {:DOWN, ^reference, :process, ^pid, _reason} -> :ok
      end
    end)

    if Process.alive?(state.lock_connection),
      do: GenServer.stop(state.lock_connection, :normal, :infinity)

    :ok
  end

  defp start_dispatch_job(state, from, work) do
    intent_id = recovery_intent_id(work)

    if is_binary(intent_id) and MapSet.member?(state.recovering, intent_id) do
      state
    else
      do_start_dispatch_job(state, from, work, intent_id)
    end
  end

  defp do_start_dispatch_job(state, from, work, intent_id) do
    owner = self()

    pid =
      spawn_link(fn ->
        result = IntentLifecycle.execute_dispatch_job(work, &with_dispatch_lock/2)
        send(owner, {:provider_action_complete, self(), result})
      end)

    timeout_ref = Process.send_after(self(), {:dispatch_timeout, pid}, dispatch_timeout_ms())

    job = %{
      from: from,
      intent_id: intent_id,
      lock_key: nil,
      recovery?: is_binary(intent_id),
      timeout_ref: timeout_ref
    }

    %{
      state
      | jobs: Map.put(state.jobs, pid, job),
        recovering: maybe_put_recovering(state.recovering, intent_id)
    }
  end

  defp reply(nil, _result), do: :ok
  defp reply(from, result), do: GenServer.reply(from, result)

  defp start_recovery_jobs(state) do
    available = max(@max_recovery_jobs - MapSet.size(state.recovering), 0)
    recovery_started_at = Policy.now()

    if available == 0 do
      state
    else
      try do
        from(intent in ProviderActionIntent,
          join: task in Task,
          on: task.id == intent.task_id,
          join: run in Run,
          on: run.id == intent.run_id,
          left_join: goal in Goal,
          on: goal.id == task.goal_id,
          where:
            (intent.state in ["accepted", "executing"] and
               (is_nil(task.goal_id) or goal.state != "paused" or
                  is_nil(run.lease_expires_at) or
                  run.lease_expires_at <= ^recovery_started_at)) or
              (intent.state == "unknown" and not is_nil(task.goal_id) and
                 fragment("COALESCE(?->>'readback_observed_at', '') = ''", intent.failure)),
          order_by: [asc: intent.inserted_at, asc: intent.id],
          limit: ^available,
          select: intent.id
        )
        |> Repo.all()
        |> Enum.reject(&MapSet.member?(state.recovering, &1))
        |> Enum.reduce(state, fn intent_id, current ->
          start_dispatch_job(current, nil, {:recover, intent_id})
        end)
      rescue
        _error -> state
      end
    end
  end

  defp pop_job(state, pid) do
    case Map.pop(state.jobs, pid) do
      {nil, jobs} ->
        {nil, %{state | jobs: jobs}}

      {job, jobs} ->
        cancel_timer(job.timeout_ref)
        recovering = maybe_delete_recovering(state.recovering, job.intent_id)
        {job, %{state | jobs: jobs, recovering: recovering}}
    end
  end

  defp release_job_lock(state, pid) do
    case state.jobs[pid] do
      %{lock_key: key} when is_list(key) -> release_dispatch_lock(state, pid, key)
      _job -> state
    end
  end

  defp release_dispatch_lock(state, worker, key) do
    case state.jobs[worker] do
      %{lock_key: ^key} = job ->
        _ = Postgrex.query(state.lock_connection, "SELECT pg_advisory_unlock($1, $2)", key)

        state
        |> put_in([:jobs, worker], %{job | lock_key: nil})
        |> Map.update!(:held_locks, &MapSet.delete(&1, key))

      _job ->
        state
    end
  end

  defp recovery_intent_id({:recover, intent_id}), do: intent_id
  defp recovery_intent_id(_work), do: nil
  defp maybe_put_recovering(recovering, nil), do: recovering
  defp maybe_put_recovering(recovering, intent_id), do: MapSet.put(recovering, intent_id)
  defp maybe_delete_recovering(recovering, nil), do: recovering
  defp maybe_delete_recovering(recovering, intent_id), do: MapSet.delete(recovering, intent_id)

  defp cancel_timer(reference) do
    Process.cancel_timer(reference, async: false, info: false)
    :ok
  end

  defp schedule_recovery_sweep do
    case integration_config(:provider_action_recovery_interval_ms, @default_recovery_interval_ms) do
      :infinity ->
        :ok

      interval when is_integer(interval) and interval > 0 ->
        Process.send_after(self(), :recovery_sweep, interval)

      _invalid ->
        Process.send_after(self(), :recovery_sweep, @default_recovery_interval_ms)
    end
  end

  defp dispatch_timeout_ms do
    case integration_config(:provider_action_timeout_ms, @default_dispatch_timeout_ms) do
      timeout when is_integer(timeout) and timeout > 0 -> timeout
      _invalid -> @default_dispatch_timeout_ms
    end
  end

  defp integration_config(key, default) do
    :symmetry_control
    |> Application.get_env(:integrations, [])
    |> Keyword.get(key, default)
  end

  defp advisory_key(intent_id) do
    <<first::signed-32, second::signed-32, _rest::binary>> =
      :crypto.hash(:sha256, Ecto.UUID.dump!(intent_id))

    [first, second]
  end

  defp postgrex_options do
    config = Repo.config()

    url_options =
      case config[:url] do
        url when is_binary(url) -> Ecto.Repo.Supervisor.parse_url(url)
        _url -> []
      end

    config
    |> Keyword.merge(url_options)
    |> Keyword.take([
      :hostname,
      :endpoints,
      :socket_dir,
      :socket,
      :port,
      :database,
      :username,
      :password,
      :parameters,
      :timeout,
      :connect_timeout,
      :handshake_timeout,
      :ping_timeout,
      :ssl,
      :socket_options,
      :prepare,
      :transactions,
      :types,
      :disconnect_on_error_codes,
      :idle_interval,
      :target_server_type
    ])
  end

  defp with_dispatch_lock(intent_id, fun) do
    case GenServer.call(__MODULE__, {:acquire_dispatch_lock, intent_id}, :infinity) do
      :ok ->
        key = advisory_key(intent_id)

        try do
          fun.()
        after
          GenServer.call(__MODULE__, {:release_dispatch_lock, key}, :infinity)
        end

      {:error, reason} ->
        {:error, reason}
    end
  end

  defp normalize_caller_input("resource.sync", input) do
    if map_size(input) == 0, do: {:ok, %{}}, else: {:error, :invalid_request}
  end

  defp normalize_caller_input(operation, input) do
    if Policy.change_operation?(operation) do
      ChangeAction.normalize_caller_input(operation, input)
    else
      {:error, :invalid_request}
    end
  end

  defp reject_token_content(input, token) do
    if contains_token?(input, token),
      do: {:error, :invalid_request},
      else: :ok
  end

  defp contains_token?(value, token) when is_binary(value), do: String.contains?(value, token)

  defp contains_token?(value, token) when is_map(value) do
    Enum.any?(value, fn {key, nested} ->
      contains_token?(key, token) or contains_token?(nested, token)
    end)
  end

  defp contains_token?(value, token) when is_list(value), do: Enum.any?(value, &contains_token?(&1, token))

  defp contains_token?(_value, _token), do: false

  defp request_body(resource_id, operation, input),
    do: %{"resource_id" => resource_id, "operation" => operation, "input" => input}
end
