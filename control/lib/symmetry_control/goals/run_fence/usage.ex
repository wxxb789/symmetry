defmodule SymmetryControl.Goals.RunFence.Usage do
  @moduledoc false

  import Ecto.Query
  import SymmetryControl.Goals.EventsReceipts, only: [enqueue_wakeup!: 2]

  import SymmetryControl.Goals.Internal,
    only: [
      now: 1,
      nullable_microusd: 2,
      nullable_safe_integer: 2,
      nullable_string: 2,
      only_known_keys?: 2,
      optional_uuid: 2,
      required_string: 2,
      required_uuid: 2,
      rollback: 1,
      stamp_insert: 2,
      stamp_update: 2,
      value: 2
    ]

  alias SymmetryControl.Goals.Budget
  alias SymmetryControl.Goals.Goal
  alias SymmetryControl.Goals.RunFence.Evidence
  alias SymmetryControl.Goals.RunUsage
  alias SymmetryControl.Repo

  @doc false
  def parse_attrs(usage, run_id) do
    allowed = [
      "schema_version",
      "usage_id",
      "run_id",
      "usage_key",
      "provider",
      "model",
      "input_tokens",
      "output_tokens",
      "cached_input_tokens",
      "cost_microusd",
      "cost_basis",
      "price_version",
      "supersedes_id",
      "observed_at"
    ]

    with true <- only_known_keys?(usage, allowed),
         "symmetry.usage.v1" <- value(usage, :schema_version),
         {:ok, id} <- required_uuid(usage, :usage_id),
         ^run_id <- value(usage, :run_id),
         {:ok, usage_key} <- required_string(usage, :usage_key),
         {:ok, provider} <- required_string(usage, :provider),
         {:ok, model} <- required_string(usage, :model),
         {:ok, input_tokens} <- nullable_safe_integer(usage, :input_tokens),
         {:ok, output_tokens} <- nullable_safe_integer(usage, :output_tokens),
         {:ok, cached_input_tokens} <- nullable_safe_integer(usage, :cached_input_tokens),
         {:ok, cost_microusd} <- nullable_microusd(usage, :cost_microusd),
         {:ok, cost_basis} <- required_string(usage, :cost_basis),
         true <- cost_basis in ["reported", "estimated", "unknown"],
         {:ok, price_version} <- nullable_string(usage, :price_version),
         {:ok, supersedes_id} <- optional_uuid(usage, :supersedes_id),
         {:ok, observed_at} <- Evidence.required_datetime(usage, :observed_at),
         false <- same_uuid?(id, supersedes_id),
         true <- valid_usage_cost?(cost_basis, cost_microusd) do
      {:ok,
       %{
         id: id,
         run_id: run_id,
         usage_key: usage_key,
         provider: provider,
         model: model,
         input_tokens: input_tokens,
         output_tokens: output_tokens,
         cached_input_tokens: cached_input_tokens,
         cost_microusd: cost_microusd,
         cost_basis: cost_basis,
         price_version: price_version,
         supersedes_id: supersedes_id,
         observed_at: observed_at
       }}
    else
      _ -> {:error, :invalid_request}
    end
  end

  @doc false
  def record_locked!(goal, task, run, usage_attrs, opts) do
    case Repo.one(
           from(row in RunUsage,
             where: row.run_id == ^run.id and row.usage_key == ^usage_attrs.usage_key,
             lock: "FOR UPDATE"
           )
         ) do
      nil ->
        ensure_usage_supersedes_run!(usage_attrs, run)

        changeset =
          %RunUsage{id: usage_attrs.id}
          |> RunUsage.changeset(Map.drop(usage_attrs, [:id, :observed_at]))
          |> stamp_insert(usage_attrs.observed_at)

        case Repo.insert(changeset) do
          {:ok, row} ->
            reconcile_reservation_and_arm!(goal, task, opts)

            {:created, usage_receipt(row)}

          {:error, _changeset} ->
            row =
              Repo.one(
                from(row in RunUsage,
                  where: row.run_id == ^run.id and row.usage_key == ^usage_attrs.usage_key,
                  lock: "FOR UPDATE"
                )
              ) || rollback(:idempotency_conflict)

            if usage_matches?(row, usage_attrs) do
              {:replayed, usage_receipt(row)}
            else
              rollback(:idempotency_conflict)
            end
        end

      row ->
        if usage_matches?(row, usage_attrs) do
          {:replayed, usage_receipt(row)}
        else
          rollback(:idempotency_conflict)
        end
    end
  end

  defp usage_matches?(row, attrs) do
    row.id == attrs.id and row.provider == attrs.provider and row.model == attrs.model and
      row.input_tokens == attrs.input_tokens and row.output_tokens == attrs.output_tokens and
      row.cached_input_tokens == attrs.cached_input_tokens and
      row.cost_microusd == attrs.cost_microusd and
      row.cost_basis == attrs.cost_basis and row.price_version == attrs.price_version and
      row.supersedes_id == attrs.supersedes_id and row.inserted_at == attrs.observed_at
  end

  defp usage_receipt(row) do
    %{
      usage: %{
        id: row.id,
        run_id: row.run_id,
        usage_key: row.usage_key,
        cost_microusd: microusd_wire_value(row.cost_microusd),
        cost_basis: row.cost_basis
      }
    }
  end

  defp microusd_wire_value(nil), do: nil
  defp microusd_wire_value(value) when is_integer(value), do: Integer.to_string(value)

  defp ensure_usage_supersedes_run!(%{supersedes_id: nil}, _run), do: :ok

  defp ensure_usage_supersedes_run!(%{supersedes_id: supersedes_id}, run) do
    parent =
      Repo.one(
        from(usage in RunUsage,
          where: usage.id == ^supersedes_id and usage.run_id == ^run.id,
          lock: "FOR UPDATE"
        )
      )

    if !parent, do: rollback(:invalid_request)
  end

  defp reconcile_reservation_and_arm!(goal, task, opts) do
    Budget.reconcile_reservation!(goal, task, opts)

    if goal.state == "active" do
      current = now(opts)

      updated =
        goal
        |> Goal.transition_changeset(%{state: "active", next_wake_at: current})
        |> stamp_update(current)
        |> Repo.update!()

      enqueue_wakeup!(updated, current)
    end
  end

  defp valid_usage_cost?("unknown", nil), do: true

  defp valid_usage_cost?(basis, amount) when basis in ["reported", "estimated"] and is_integer(amount), do: true

  defp valid_usage_cost?(_, _), do: false

  defp same_uuid?(_left, nil), do: false

  defp same_uuid?(left, right) when is_binary(left) and is_binary(right) do
    case {Ecto.UUID.dump(left), Ecto.UUID.dump(right)} do
      {{:ok, left}, {:ok, right}} -> left == right
      _ -> false
    end
  end

  defp same_uuid?(_left, _right), do: false
end
