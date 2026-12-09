defmodule SymmetryControl.Contracts do
  @moduledoc """
  Canonical Draft 7 wire contract boundary for every v2 client.

  The pipeline is always: strict raw-JSON scan, JSON decode, then Draft 7
  validation against `contracts/v2`. Callers must treat a scan failure as
  `400 malformed_wire_json` and never fall back to a lenient decoder.
  """

  alias ExJsonSchema.Schema.Root
  alias SymmetryControl.Contracts.RawJson

  @schema_suffix ".schema.json"

  @type wire_error :: :invalid_utf8 | :invalid_json | :duplicate_key | :unsafe_integer | :trailing_data | :schema_invalid

  @spec decode(atom() | String.t(), binary(), Path.t() | nil) ::
          {:ok, map()} | {:error, wire_error(), String.t()}
  def decode(schema_name, body, contracts_dir \\ nil) when is_binary(body) do
    with :ok <- scan_raw(body),
         {:ok, data} <- decode_json(body),
         :ok <- validate(schema_name, data, contracts_dir) do
      {:ok, data}
    end
  end

  defp scan_raw(body) do
    case RawJson.scan(body) do
      :ok -> :ok
      {:error, {code, message}} -> {:error, code, message}
    end
  end

  defp decode_json(body) do
    case Jason.decode(body) do
      {:ok, data} -> {:ok, data}
      {:error, error} -> {:error, :invalid_json, Exception.message(error)}
    end
  end

  @spec validate(atom() | String.t(), term(), Path.t() | nil) :: :ok | {:error, :schema_invalid, String.t()}
  def validate(schema_name, data, contracts_dir \\ nil) do
    key = schema_key(schema_name)

    case contracts_dir |> schemas!() |> Map.fetch(key) do
      {:ok, resolved} ->
        case validate_resolved(resolved, data) do
          :ok -> :ok
          {:error, errors} -> {:error, :schema_invalid, format_errors(errors)}
        end

      :error ->
        {:error, :schema_invalid, "unknown contract #{key}"}
    end
  end

  # `ex_json_schema` 0.11.5 counts grapheme clusters for `minLength`/`maxLength` instead of
  # Unicode code points as required by JSON Schema Draft 7. Strip those two keywords before
  # handing the schema to `ExJsonSchema` and enforce exact code-point lengths here so Elixir,
  # Go, and JS/Valibot agree on combining marks for both `minLength` and `maxLength`.
  defp validate_resolved(%{resolved: resolved, source: source}, data) do
    with :ok <- ExJsonSchema.Validator.validate(resolved, data) do
      case validate_codepoint_lengths(source, source.schema, data, "#") do
        [] -> :ok
        errors -> {:error, errors}
      end
    end
  end

  defp validate_codepoint_lengths(root, %{"$ref" => ref}, data, path) do
    case ExJsonSchema.Schema.get_fragment(root, ref) do
      {:ok, fragment} -> validate_codepoint_lengths(root, fragment, data, path)
      _other -> []
    end
  end

  defp validate_codepoint_lengths(root, schema, data, path) when is_map(schema) do
    string_errors(schema, data, path) ++
      object_errors(root, schema, data, path) ++
      array_errors(root, schema, data, path) ++
      combinator_errors(root, schema, data, path)
  end

  defp validate_codepoint_lengths(_root, _schema, _data, _path), do: []

  defp string_errors(schema, data, path) when is_binary(data) do
    len = length(String.to_charlist(data))

    min_err =
      case schema["minLength"] do
        min when is_integer(min) and len < min ->
          [{"Expected the value to have a minimum length of #{min} code points, got #{len}.", path}]

        _other ->
          []
      end

    max_err =
      case schema["maxLength"] do
        max when is_integer(max) and len > max ->
          [{"Expected the value to have a maximum length of #{max} code points, got #{len}.", path}]

        _other ->
          []
      end

    min_err ++ max_err
  end

  defp string_errors(_schema, _data, _path), do: []

  defp object_errors(root, schema, data, path) when is_map(data) do
    properties = Map.get(schema, "properties", %{})

    Enum.flat_map(data, fn {k, v} ->
      case Map.fetch(properties, k) do
        {:ok, prop_schema} -> validate_codepoint_lengths(root, prop_schema, v, "#{path}.#{k}")
        :error -> []
      end
    end)
  end

  defp object_errors(_root, _schema, _data, _path), do: []

  defp array_errors(root, %{"items" => item_schema}, data, path) when is_map(item_schema) and is_list(data) do
    data
    |> Enum.with_index()
    |> Enum.flat_map(fn {item, idx} ->
      validate_codepoint_lengths(root, item_schema, item, "#{path}[#{idx}]")
    end)
  end

  defp array_errors(_root, _schema, _data, _path), do: []

  defp combinator_errors(root, schema, data, path) do
    all_of =
      case schema["allOf"] do
        list when is_list(list) ->
          Enum.flat_map(list, &validate_codepoint_lengths(root, &1, data, path))

        _other ->
          []
      end

    one_of =
      case schema["oneOf"] do
        list when is_list(list) ->
          matching = Enum.filter(list, &(ExJsonSchema.Validator.valid_fragment?(root, &1, data) == true))

          case matching do
            [single] -> validate_codepoint_lengths(root, single, data, path)
            _other -> []
          end

        _other ->
          []
      end

    any_of =
      case schema["anyOf"] do
        list when is_list(list) ->
          matching = Enum.filter(list, &(ExJsonSchema.Validator.valid_fragment?(root, &1, data) == true))

          if matching != [] and Enum.all?(matching, &(validate_codepoint_lengths(root, &1, data, path) != [])) do
            [{"String length failed all matching anyOf branches.", path}]
          else
            []
          end

        _other ->
          []
      end

    all_of ++ one_of ++ any_of
  end

  @spec schema_key(atom() | String.t()) :: String.t()
  def schema_key(name) when is_atom(name), do: name |> Atom.to_string() |> schema_key()
  def schema_key(name) when is_binary(name), do: String.replace(name, "_", "-")

  @spec schemas!(Path.t() | nil) :: %{String.t() => %{resolved: Root.t(), source: Root.t()}}
  def schemas!(contracts_dir \\ nil) do
    directory = Path.join(contracts_dir || default_contracts_dir(), "v2")
    cache_key = {__MODULE__, :resolved_schemas, directory}

    case :persistent_term.get(cache_key, nil) do
      nil ->
        resolved = resolve_directory!(directory)
        :persistent_term.put(cache_key, resolved)
        resolved

      resolved ->
        resolved
    end
  end

  defp resolve_directory!(directory) do
    directory
    |> load_schema_sources!()
    |> Map.new(fn {key, source} ->
      {key,
       %{
         resolved: ExJsonSchema.Schema.resolve(strip_length_keywords(source)),
         source: ExJsonSchema.Schema.resolve(source)
       }}
    end)
  end

  defp strip_length_keywords(map) when is_map(map) do
    map
    |> Map.drop(["minLength", "maxLength"])
    |> Map.new(fn {k, v} -> {k, strip_length_keywords(v)} end)
  end

  defp strip_length_keywords(list) when is_list(list), do: Enum.map(list, &strip_length_keywords/1)
  defp strip_length_keywords(other), do: other

  defp load_schema_sources!(directory) do
    case File.ls(directory) do
      {:ok, names} ->
        names
        |> Enum.filter(&String.ends_with?(&1, @schema_suffix))
        |> Map.new(fn name ->
          key = String.replace_suffix(name, @schema_suffix, "")
          {key, directory |> Path.join(name) |> File.read!() |> Jason.decode!()}
        end)

      {:error, reason} ->
        raise File.Error, reason: reason, action: "list contract schemas", path: directory
    end
  end

  @spec schema_count(Path.t() | nil) :: non_neg_integer()
  def schema_count(contracts_dir \\ nil), do: map_size(schemas!(contracts_dir))

  @spec verify_corpus(Path.t()) :: :ok | {:error, [String.t()]}
  def verify_corpus(contracts_dir) do
    resolved = schemas!(contracts_dir)

    problems =
      verify_raw_corpus!(Path.join([contracts_dir, "v2", "fixtures", "raw"])) ++
        verify_schema_corpus!(Path.join([contracts_dir, "v2", "fixtures", "schema"]), resolved)

    case problems do
      [] -> :ok
      problems -> {:error, problems}
    end
  end

  defp verify_raw_corpus!(directory) do
    for {bucket, valid?} <- [{"valid", true}, {"invalid", false}],
        file <- json_files(Path.join(directory, bucket)),
        problem <- check_raw(file, valid?) do
      problem
    end
  end

  defp check_raw(file, expected_valid?) do
    result =
      file
      |> File.read!()
      |> RawJson.scan()

    case {expected_valid?, result} do
      {true, :ok} ->
        []

      {true, {:error, {code, _message}}} ->
        ["#{relative(file)}: expected valid wire JSON, got #{code}"]

      {false, {:error, {code, _message}}} ->
        expected = expected_raw_code(Path.basename(file))

        if code == expected do
          []
        else
          ["#{relative(file)}: expected rejection class #{expected}, got #{code}"]
        end

      {false, :ok} ->
        ["#{relative(file)}: expected rejection, got acceptance"]
    end
  end

  defp expected_raw_code(name) do
    cond do
      String.starts_with?(name, "duplicate-key") -> :duplicate_key
      String.starts_with?(name, "invalid-utf8") -> :invalid_utf8
      String.starts_with?(name, "lone-") or String.starts_with?(name, "malformed-surrogate") -> :invalid_utf8
      String.starts_with?(name, "unsafe-") -> :unsafe_integer
      String.starts_with?(name, "trailing-garbage") -> :trailing_data
      String.starts_with?(name, "oversized") -> :payload_too_large
      true -> :invalid_json
    end
  end

  defp verify_schema_corpus!(directory, resolved) do
    for schema_dir <- directory |> File.ls!() |> Enum.sort(),
        schema_key = schema_dir,
        Map.has_key?(resolved, schema_key),
        {bucket, valid?} <- [{"valid", true}, {"invalid", false}],
        file <- json_files(Path.join([directory, schema_dir, bucket])),
        problem <- check_schema(file, valid?, Map.fetch!(resolved, schema_key)) do
      problem
    end
  end

  defp check_schema(file, expected_valid?, resolved) do
    body = File.read!(file)

    verdict =
      with :ok <- RawJson.scan(body),
           {:ok, data} <- Jason.decode(body) do
        validate_resolved(resolved, data)
      end

    case {expected_valid?, verdict} do
      {true, :ok} -> []
      {true, other} -> ["#{relative(file)}: expected valid contract, got #{inspect(other)}"]
      {false, :ok} -> ["#{relative(file)}: expected rejection, got acceptance"]
      {false, _other} -> []
    end
  end

  defp json_files(directory) do
    case File.ls(directory) do
      {:ok, names} ->
        names
        |> Enum.filter(&String.ends_with?(&1, ".json"))
        |> Enum.sort()
        |> Enum.map(&Path.join(directory, &1))

      {:error, :enoent} ->
        []
    end
  end

  defp relative(file), do: Path.relative_to_cwd(file)

  defp format_errors(errors) do
    errors
    |> Enum.take(5)
    |> Enum.map_join("; ", fn {message, path} -> "#{path_text(path)}: #{message}" end)
  end

  defp path_text(path) when is_list(path), do: Enum.join(path, ".")
  defp path_text(path), do: to_string(path)

  defp default_contracts_dir, do: SymmetryControl.Settings.contracts_dir()
end
