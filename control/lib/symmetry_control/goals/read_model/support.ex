defmodule SymmetryControl.Goals.ReadModel.Support do
  @moduledoc false

  @terminal_goal_states ["achieved", "cancelled"]
  @nonterminal_task_states [
    "queued",
    "assigned",
    "claimed",
    "running",
    "waiting_for_input",
    "paused",
    "cancelling"
  ]
  @terminal_task_states ["completed", "failed", "cancelled"]
  @accounting_terminal_run_states @terminal_task_states ++ ["expired"]
  @context_limit 32_000
  @task_result_schema_version "symmetry.task_result.v1"

  def terminal_goal_states, do: @terminal_goal_states
  def nonterminal_task_states, do: @nonterminal_task_states
  def terminal_task_states, do: @terminal_task_states
  def accounting_terminal_run_states, do: @accounting_terminal_run_states
  def context_limit, do: @context_limit

  def planning_task?(task, current_revision) do
    map_value(task, :goal_revision) == current_revision and map_value(task, :purpose) == "plan" and
      is_nil(map_value(task, :work_item_id)) and is_nil(map_value(task, :validation_of_task_id))
  end

  def goal_task?(task), do: not is_nil(map_value(task, :goal_id))

  def external_blocker?(blocker) when is_map(blocker), do: value(blocker, :kind) == "external"

  def external_blocker?(value) when is_binary(value) do
    String.contains?(String.downcase(value), "external") or
      value in ["waiting_external", "external_action"]
  end

  def external_blocker?(_value), do: false

  # Native terminal payloads wrap the schema-validated TaskResult. Keep the
  # legacy direct result shape readable, but never fall back to outer fields
  # when a malformed typed envelope was supplied.
  def semantic_task_result(result) when is_map(result) do
    case task_result_payload(result) do
      {:wrapped, task_result} ->
        if(value(task_result, :schema_version) == @task_result_schema_version, do: task_result)

      :direct ->
        result
    end
  end

  defp task_result_payload(result) do
    cond do
      Map.has_key?(result, :task_result) -> {:wrapped, Map.get(result, :task_result)}
      Map.has_key?(result, "task_result") -> {:wrapped, Map.get(result, "task_result")}
      true -> :direct
    end
  end

  def matching_receipt_field(payload, response, key) when is_map(payload) and is_map(response) do
    case value(payload, key) do
      nil ->
        :error

      field ->
        if value(response, key) == field, do: {:ok, field}, else: :error
    end
  end

  def matching_receipt_field(_payload, _response, _key), do: :error

  def blocker_projection(blocker) when is_map(blocker), do: sanitize(blocker, 4_000)
  def blocker_projection(blocker), do: present(blocker)

  def map_value(map, key, default \\ nil)
  def map_value(nil, _key, default), do: default

  def map_value(map, key, default) when is_map(map) do
    case Map.fetch(map, key) do
      {:ok, nil} -> default
      {:ok, value} -> value
      :error -> Map.get(map, Atom.to_string(key), default)
    end
  end

  def map_value(_map, _key, default), do: default

  def value(map, key, default \\ nil), do: map_value(map, key, default)

  def list_value(map, key) do
    case map_value(map, key, []) do
      value when is_list(value) -> value
      nil -> []
      value -> [value]
    end
  end

  def maybe_put(map, _key, nil), do: map
  def maybe_put(map, _key, ""), do: map
  def maybe_put(map, key, value), do: Map.put(map, key, value)

  def present(value) when is_binary(value) and value != "", do: value
  def present(_value), do: nil

  def truncate(value, limit) when is_binary(value), do: String.slice(value, 0, limit)
  def truncate(value, _limit), do: value

  def valid_digest?(value), do: is_binary(value) and byte_size(value) == 32

  def digest(nil), do: nil
  def digest(<<_::binary-size(32)>> = value), do: "sha256:" <> Base.encode16(value, case: :lower)
  def digest(value) when is_binary(value), do: truncate(value, 200)
  def digest(value), do: value

  def same_uuid?(left, right) when is_binary(left) and is_binary(right) do
    case {Ecto.UUID.dump(left), Ecto.UUID.dump(right)} do
      {{:ok, left}, {:ok, right}} -> left == right
      _ -> false
    end
  end

  def same_uuid?(_left, _right), do: false

  def pick(map, keys) do
    Enum.reduce(keys, %{}, fn key, acc ->
      atom_key = event_key(key)

      case Map.fetch(map, atom_key) do
        {:ok, value} ->
          Map.put(acc, atom_key, value)

        :error ->
          case Map.fetch(map, key) do
            {:ok, value} -> Map.put(acc, atom_key, value)
            :error -> acc
          end
      end
    end)
  end

  defp event_key("kind"), do: :kind
  defp event_key("reason"), do: :reason
  defp event_key("summary"), do: :summary
  defp event_key("blocker"), do: :blocker
  defp event_key("result_kind"), do: :result_kind
  defp event_key("outcome_id"), do: :outcome_id
  defp event_key("work_item_id"), do: :work_item_id
  defp event_key("task_id"), do: :task_id
  defp event_key("run_id"), do: :run_id
  defp event_key("generation"), do: :generation
  defp event_key("state"), do: :state
  defp event_key("goal_revision"), do: :goal_revision
  defp event_key("decision_id"), do: :decision_id
  defp event_key("revision"), do: :revision
  defp event_key("status"), do: :status
  defp event_key("code"), do: :code
  defp event_key("current_version"), do: :current_version
  defp event_key("current_revision"), do: :current_revision
  defp event_key("allowed_actions"), do: :allowed_actions
  defp event_key("details"), do: :details
  defp event_key("next_wake_at"), do: :next_wake_at
  defp event_key("settlement"), do: :settlement
  defp event_key("result_id"), do: :result_id
  defp event_key("proposed_next_action"), do: :proposed_next_action
  defp event_key("proposed_next_action_status"), do: :proposed_next_action_status
  defp event_key("subject_hash"), do: :subject_hash
  defp event_key("evidence_refs"), do: :evidence_refs
  defp event_key("disposition"), do: :disposition
  defp event_key("purpose"), do: :purpose
  defp event_key("source_identity"), do: :source_identity
  defp event_key("candidate_identity"), do: :candidate_identity
  defp event_key("deferred_identity"), do: :deferred_identity
  defp event_key("admission_key"), do: :admission_key

  def sanitize(value, limit) when is_binary(value), do: truncate(value, limit)

  def sanitize(value, _limit) when is_number(value) or is_boolean(value) or is_nil(value), do: value

  def sanitize(value, limit) when is_list(value) do
    value
    |> Enum.take(100)
    |> Enum.map(&sanitize(&1, div(limit, 2)))
  end

  def sanitize(value, limit) when is_map(value) do
    value
    |> Enum.reject(fn {key, _value} -> forbidden_key?(key) end)
    |> Enum.take(200)
    |> Map.new(fn {key, child} ->
      child = sanitize(child, div(limit, 2))
      {key, if(microusd_key?(key), do: microusd_wire_value(child), else: child)}
    end)
  end

  def sanitize(value, _limit), do: value |> inspect() |> truncate(500)

  def microusd_wire_value(value) when is_integer(value), do: Integer.to_string(value)
  def microusd_wire_value(value), do: value

  defp microusd_key?(key) do
    key
    |> to_string()
    |> String.ends_with?("_microusd")
  end

  defp forbidden_key?(key) do
    key = canonical_key(key)

    Enum.any?(
      [
        "credential",
        "password",
        "secret",
        "token",
        "bearer",
        "authorization",
        "apikey",
        "privatekey",
        "rawtranscript",
        "transcript",
        "prompt",
        "sessionfilename",
        "localhandle"
      ],
      &String.contains?(key, &1)
    )
  end

  defp canonical_key(key) do
    key
    |> to_string()
    |> String.downcase()
    |> String.replace("_", "")
    |> String.replace("-", "")
  end
end
