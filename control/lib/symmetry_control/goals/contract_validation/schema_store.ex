defmodule SymmetryControl.Goals.ContractValidation.SchemaStore do
  @moduledoc false

  @schema_files %{
    goal_create: "goal-create.schema.json",
    goal_command: "goal-command.schema.json",
    plan_proposal: "plan-proposal.schema.json",
    goal_revision: "goal-revision.schema.json",
    admission: "admission.schema.json",
    context_snapshot: "context-snapshot.schema.json",
    task_result: "task-result.schema.json",
    evidence: "evidence.schema.json",
    evidence_batch: "evidence-batch.schema.json",
    evidence_batch_response: "evidence-batch-response.schema.json",
    evidence_batch_conflict_details: "evidence-batch-conflict-details.schema.json",
    decision: "decision.schema.json",
    usage: "usage.schema.json",
    adapter_capabilities: "adapter-capabilities.schema.json",
    workspace_read: "workspace-read.schema.json",
    connections_read: "connections-read.schema.json",
    chat_read: "chat-read.schema.json"
  }

  @draft7 "http://json-schema.org/draft-07/schema#"
  @cache_prefix {__MODULE__, :resolved_schema}

  def schema_present?(schema_root, kind) do
    schema_root
    |> Path.join(Map.fetch!(@schema_files, kind))
    |> File.regular?()
  end

  def prepare_validation(data, opts) do
    with :ok <- ensure_ex_json_schema(),
         {:ok, schema_root} <- schema_root(opts),
         {:ok, normalized} <- normalize_json_keys(data) do
      {:ok, schema_root, normalized}
    end
  end

  def validate_schema(kind, data, opts) do
    with {:ok, schema_root, normalized} <- prepare_validation(data, opts),
         {:ok, schema} <- resolved_schema(schema_root, kind),
         :ok <- validate_resolved_schema(schema, normalized) do
      {:ok, normalized}
    end
  end

  defp ensure_ex_json_schema do
    if Code.ensure_loaded?(ExJsonSchema.Schema) and Code.ensure_loaded?(ExJsonSchema.Validator) do
      :ok
    else
      {:error, :ex_json_schema_unavailable}
    end
  end

  defp schema_root(opts) do
    case Keyword.fetch(opts, :schema_root) do
      :error -> {:error, :schema_root_required}
      {:ok, root} when not is_binary(root) -> {:error, :schema_root_must_be_absolute}
      {:ok, root} -> validate_absolute_root(root)
    end
  end

  defp validate_absolute_root(root) do
    if Path.type(root) == :absolute do
      {:ok, Path.expand(root)}
    else
      {:error, :schema_root_must_be_absolute}
    end
  end

  defp resolved_schema(schema_root, kind) do
    key = {@cache_prefix, schema_root, kind}

    case :persistent_term.get(key, :missing) do
      :missing ->
        with {:ok, schema} <- load_schema(schema_root, kind),
             {:ok, resolved} <- resolve_schema(schema) do
          :persistent_term.put(key, resolved)
          {:ok, resolved}
        end

      resolved ->
        {:ok, resolved}
    end
  end

  defp validate_resolved_schema(schema, data) do
    case apply(ExJsonSchema.Validator, :validate, [schema, data, [error_formatter: false]]) do
      :ok -> :ok
      {:error, errors} -> {:error, {:validation_failed, errors}}
      other -> {:error, {:validation_failed, other}}
    end
  rescue
    exception -> {:error, {:validation_failed, exception}}
  catch
    kind, reason -> {:error, {:validation_failed, {kind, reason}}}
  end

  defp normalize_json_keys(value) when is_list(value) do
    value
    |> Enum.reduce_while({:ok, []}, fn item, {:ok, normalized} ->
      case normalize_json_keys(item) do
        {:ok, item} -> {:cont, {:ok, [item | normalized]}}
        {:error, _reason} = error -> {:halt, error}
      end
    end)
    |> case do
      {:ok, normalized} -> {:ok, Enum.reverse(normalized)}
      error -> error
    end
  end

  defp normalize_json_keys(value) when is_map(value) do
    Enum.reduce_while(value, {:ok, %{}}, fn {key, item}, {:ok, normalized} ->
      with {:ok, json_key} <- normalize_json_key(key),
           {:ok, normalized_item} <- normalize_json_keys(item) do
        if Map.has_key?(normalized, json_key) do
          {:halt, {:error, {:duplicate_json_key, json_key}}}
        else
          {:cont, {:ok, Map.put(normalized, json_key, normalized_item)}}
        end
      else
        {:error, _reason} = error -> {:halt, error}
      end
    end)
  end

  defp normalize_json_keys(value), do: {:ok, value}

  defp normalize_json_key(key) when is_binary(key), do: {:ok, key}
  defp normalize_json_key(key) when is_atom(key), do: {:ok, Atom.to_string(key)}
  defp normalize_json_key(key), do: {:error, {:invalid_json_key, key}}

  defp load_schema(schema_root, kind) do
    with {:ok, filename} <- Map.fetch(@schema_files, kind),
         {:ok, common} <- read_schema(Path.join(schema_root, "common.schema.json")),
         {:ok, envelope} <- read_schema(Path.join(schema_root, filename)),
         :ok <- ensure_draft7(common, "common.schema.json"),
         :ok <- ensure_draft7(envelope, filename),
         {:ok, materialized} <-
           materialize_schema_for_kind(envelope, common, schema_root, kind),
         :ok <- reject_external_refs(materialized, filename) do
      {:ok, materialized}
    else
      :error -> {:error, {:unknown_schema, kind}}
      {:error, _reason} = error -> error
    end
  end

  defp materialize_schema_for_kind(envelope, common, schema_root, :evidence_batch) do
    evidence_filename = Map.fetch!(@schema_files, :evidence)

    with {:ok, evidence} <- read_schema(Path.join(schema_root, evidence_filename)),
         :ok <- ensure_draft7(evidence, evidence_filename) do
      batch = materialize_schema(envelope, common)
      evidence = materialize_schema(evidence, common)
      {:ok, inline_evidence_schema(batch, evidence)}
    end
  end

  defp materialize_schema_for_kind(envelope, common, _schema_root, _kind), do: {:ok, materialize_schema(envelope, common)}

  defp inline_evidence_schema(batch, evidence) do
    definitions =
      batch
      |> Map.get("definitions", %{})
      |> Map.merge(Map.get(evidence, "definitions", %{}))
      |> Map.put("Evidence", Map.drop(evidence, ["$schema", "$id", "title", "definitions"]))

    batch
    |> Map.put("definitions", definitions)
    |> rewrite_evidence_schema_ref()
  end

  defp rewrite_evidence_schema_ref(%{"$ref" => "evidence.schema.json#"} = value),
    do: Map.put(value, "$ref", "#/definitions/Evidence")

  defp rewrite_evidence_schema_ref(value) when is_map(value) do
    Map.new(value, fn {key, child} -> {key, rewrite_evidence_schema_ref(child)} end)
  end

  defp rewrite_evidence_schema_ref(value) when is_list(value), do: Enum.map(value, &rewrite_evidence_schema_ref/1)

  defp rewrite_evidence_schema_ref(value), do: value

  defp read_schema(path) do
    case File.read(path) do
      {:ok, contents} -> decode_schema_object(contents, path)
      {:error, reason} -> {:error, {:schema_unreadable, path, reason}}
    end
  end

  defp decode_schema_object(contents, path) do
    case Jason.decode(contents) do
      {:ok, schema} when is_map(schema) -> {:ok, schema}
      {:ok, _schema} -> {:error, {:schema_not_an_object, path}}
      {:error, reason} -> {:error, {:schema_json_invalid, path, reason}}
    end
  end

  defp ensure_draft7(%{"$schema" => @draft7}, _filename), do: :ok

  defp ensure_draft7(%{"$schema" => version}, filename), do: {:error, {:unsupported_schema_dialect, filename, version}}

  defp ensure_draft7(_schema, filename), do: {:error, {:schema_dialect_missing, filename}}

  defp reject_external_refs(schema, filename) do
    case external_ref(schema) do
      nil -> :ok
      ref -> {:error, {:external_schema_ref, filename, ref}}
    end
  end

  defp external_ref(value) when is_map(value) do
    case Map.get(value, "$ref") do
      ref when is_binary(ref) ->
        if String.starts_with?(ref, "#"),
          do: Enum.find_value(value, &external_ref_pair/1),
          else: ref

      _ ->
        Enum.find_value(value, &external_ref_pair/1)
    end
  end

  defp external_ref(value) when is_list(value), do: Enum.find_value(value, &external_ref/1)
  defp external_ref(_value), do: nil

  defp external_ref_pair({"$ref", ref}) when is_binary(ref), do: if(String.starts_with?(ref, "#"), do: nil, else: ref)

  defp external_ref_pair({_key, value}), do: external_ref(value)

  defp materialize_schema(envelope, common) do
    definitions =
      common
      |> Map.get("definitions", %{})
      |> Map.merge(Map.get(envelope, "definitions", %{}))

    envelope
    |> Map.put("definitions", definitions)
    |> rewrite_common_refs()
    |> rewrite_pcre2_pattern_escapes()
  end

  defp rewrite_common_refs(value) when is_map(value) do
    Map.new(value, fn
      {"$ref", "common.schema.json#/definitions/" <> definition} ->
        {"$ref", "#/definitions/" <> definition}

      {key, child} ->
        {key, rewrite_common_refs(child)}
    end)
  end

  defp rewrite_common_refs(value) when is_list(value), do: Enum.map(value, &rewrite_common_refs/1)
  defp rewrite_common_refs(value), do: value

  # Draft 7 permits ECMA-262 `\\u0000` patterns, while PCRE2 rejects that
  # escape. Keep the canonical document untouched and adapt only the local
  # validator copy to the equivalent PCRE2 `\\x{0}` form.
  defp rewrite_pcre2_pattern_escapes(value) when is_map(value) do
    Map.new(value, fn
      {"pattern", pattern} when is_binary(pattern) ->
        {"pattern", String.replace(pattern, "\\u0000", "\\x{0}")}

      {key, child} ->
        {key, rewrite_pcre2_pattern_escapes(child)}
    end)
  end

  defp rewrite_pcre2_pattern_escapes(value) when is_list(value), do: Enum.map(value, &rewrite_pcre2_pattern_escapes/1)

  defp rewrite_pcre2_pattern_escapes(value), do: value

  defp resolve_schema(schema) do
    {:ok, apply(ExJsonSchema.Schema, :resolve, [schema])}
  rescue
    exception -> {:error, {:schema_resolution_failed, exception}}
  catch
    kind, reason -> {:error, {:schema_resolution_failed, {kind, reason}}}
  end
end
