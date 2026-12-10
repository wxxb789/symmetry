defmodule SymmetryControl.PrReview.Worker do
  @moduledoc """
  Oban job that runs the tool-free reviewer for one durable review request.

  - Transient upstream/reviewer 5xx or transport errors return `{:error, reason}`
    while `PrReview.run_review/2` returns the request state to `pending`, so Oban
    retries actually execute within `max_attempts: 3`.
  - When a prior attempt crashed mid-run (`attempt > 1`), passes `recover_stale: true`
    so stuck `review_dispatched` rows recover and re-run within the bounded budget.
  - Permanent client errors, staleness, or missing configuration settle cleanly and
    return `:ok` (no retry).
  """

  use Oban.Worker,
    queue: :pr_review,
    max_attempts: 3,
    unique: [period: 300, keys: [:request_id]]

  import Ecto.Query

  alias SymmetryControl.PrReview
  alias SymmetryControl.Repo

  @telemetry_handler_id "symmetry-pr-review-oban-exhausted"
  @worker_names [__MODULE__, "SymmetryControl.PrReview.Worker", "Elixir.SymmetryControl.PrReview.Worker"]

  @doc """
  Attaches a durable Oban telemetry listener that transitions permanently discarded /
  exhausted `PrReview.Worker` jobs (including final-attempt crashes discarded by
  `Oban.Plugins.Lifeline`) into `waiting_for_human_runner` + team Inbox fallback (P2-02).
  """
  @spec attach_telemetry() :: :ok
  def attach_telemetry do
    events = [
      [:oban, :job, :exception],
      [:oban, :plugin, :stop]
    ]

    case :telemetry.attach_many(@telemetry_handler_id, events, &__MODULE__.handle_telemetry/4, nil) do
      :ok -> :ok
      {:error, :already_exists} -> :ok
    end
  end

  @doc false
  def handle_telemetry(
        [:oban, :job, :exception],
        _measurements,
        %{
          job: %Oban.Job{
            id: job_id,
            worker: worker,
            args: %{"request_id" => request_id} = args,
            attempt: attempt,
            max_attempts: max
          }
        },
        _config
      )
      when attempt >= max do
    if worker in @worker_names do
      witness = job_witness(job_id, args, attempt)
      _ = PrReview.handle_exhausted_job(request_id, "oban_job_exhausted", witness)
    end

    :ok
  end

  # P2-02: Real Oban Lifeline delegates to `Oban.Lifeline` (so telemetry emits
  # `plugin: Oban.Lifeline`, while tests/wrappers may emit `Oban.Plugins.Lifeline`), and
  # `Oban.Engines.Basic.rescue_jobs/3` returns compact `%{id: id, queue: ..., state: ...}`
  # maps rather than full `%Oban.Job{}` structs! Load the real `Oban.Job` rows by ID to
  # inspect `worker` and `args`, and also accept `%Oban.Job{}` structs directly.
  def handle_telemetry([:oban, :plugin, :stop], _measurements, %{plugin: plugin, discarded_jobs: discarded}, _config)
      when plugin in [Oban.Lifeline, Oban.Plugins.Lifeline] and is_list(discarded) do
    {direct_entries, lookup_job_ids} =
      Enum.reduce(discarded, {[], []}, fn
        %Oban.Job{id: job_id, worker: worker, args: %{"request_id" => request_id} = args, attempt: attempt},
        {entries, job_ids}
        when worker in @worker_names ->
          {[{request_id, job_witness(job_id, args, attempt)} | entries], job_ids}

        %{id: job_id}, {entries, job_ids} when is_integer(job_id) ->
          {entries, [job_id | job_ids]}

        _other, acc ->
          acc
      end)

    db_entries =
      if lookup_job_ids == [] do
        []
      else
        from(j in Oban.Job,
          where:
            j.id in ^lookup_job_ids and
              j.worker in ^["SymmetryControl.PrReview.Worker", "Elixir.SymmetryControl.PrReview.Worker"],
          select: {j.id, j.args, j.attempt}
        )
        |> Repo.all()
        |> Enum.flat_map(fn
          {job_id, %{"request_id" => request_id} = args, attempt} when is_binary(request_id) ->
            [{request_id, job_witness(job_id, args, attempt)}]

          _other ->
            []
        end)
      end

    (direct_entries ++ db_entries)
    |> Enum.uniq()
    |> Enum.each(fn {request_id, witness} ->
      _ = PrReview.handle_exhausted_job(request_id, "oban_lifeline_discarded", witness)
    end)

    :ok
  end

  def handle_telemetry(_event, _measurements, _metadata, _config), do: :ok

  @impl Oban.Worker
  def perform(%Oban.Job{id: job_id, args: %{"request_id" => request_id} = args, attempt: attempt}) do
    base_opts = if is_integer(attempt) and attempt > 1, do: [recover_stale: true], else: []
    opts = Keyword.merge(base_opts, job_witness(job_id, args, attempt))

    case PrReview.run_review(request_id, opts) do
      {:ok, _request} -> :ok
      {:error, reason} -> classify(reason)
    end
  end

  # P2-02: Derive a deterministic per-attempt nonce `<job_nonce>:attempt:<attempt>` (or
  # `oban:<job_id>:attempt:<attempt>`) so each Oban retry/rescue of the SAME job ID carries
  # its own distinct attempt_nonce and an earlier attempt can NEVER match a newer attempt!
  defp job_witness(job_id, args, attempt) do
    eff_attempt = if is_integer(attempt) and attempt >= 1, do: attempt, else: 1
    witness = [oban_attempt: eff_attempt]
    witness = if is_integer(job_id), do: Keyword.put(witness, :oban_job_id, job_id), else: witness

    case Map.get(args || %{}, "job_nonce") do
      nonce when is_binary(nonce) and nonce != "" ->
        Keyword.put(witness, :expected_nonce, "#{nonce}:attempt:#{eff_attempt}")

      _other when is_integer(job_id) ->
        Keyword.put(witness, :expected_nonce, "oban:#{job_id}:attempt:#{eff_attempt}")

      _other ->
        witness
    end
  end

  defp classify(reason) do
    if PrReview.retryable_error?(reason), do: {:error, reason}, else: :ok
  end
end
