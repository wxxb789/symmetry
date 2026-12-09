defmodule SymmetryControl.Contracts do
  @moduledoc """
  Canonical Draft 7 wire contract boundary for every v2 client.

  The pipeline is always: strict raw-JSON scan, JSON decode, then Draft 7
  validation against `contracts/v2`. Callers must treat a scan failure as
  `400 malformed_wire_json` and never fall back to a lenient decoder.
  """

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
        case ExJsonSchema.Validator.validate(resolved, data) do
          :ok -> :ok
          {:error, errors} -> {:error, :schema_invalid, format_errors(errors)}
        end

      :error ->
        {:error, :schema_invalid, "unknown contract #{key}"}
    end
  end

  @spec schema_key(atom() | String.t()) :: String.t()
  def schema_key(name) when is_atom(name), do: name |> Atom.to_string() |> schema_key()
  def schema_key(name) when is_binary(name), do: String.replace(name, "_", "-")

  @spec schemas!(Path.t() | nil) :: %{String.t() => ExJsonSchema.Schema.Root.t()}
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
    |> Map.new(fn {key, source} -> {key, ExJsonSchema.Schema.resolve(source)} end)
  end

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

      {false, {:error, _}} ->
        []

      {false, :ok} ->
        ["#{relative(file)}: expected rejection, got acceptance"]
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
        ExJsonSchema.Validator.validate(resolved, data)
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
